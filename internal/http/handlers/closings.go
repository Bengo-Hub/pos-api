package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/cashdrawer"
	"github.com/bengobox/pos-service/internal/ent/cashdrawerevent"
	"github.com/bengobox/pos-service/internal/ent/dailyclosing"
	enthelditem "github.com/bengobox/pos-service/internal/ent/helditem"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posrefund"
	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
)

// DailyClosingHandler handles end-of-day reconciliation endpoints.
type DailyClosingHandler struct {
	log    *zap.Logger
	client *ent.Client
	// cashControl fetches the close-of-day deposit instruction (C10); nil closes as before.
	cashControl *cashcontrol.Client
}

// SetCashControl wires treasury's deposit instruction into the day close (C10).
func (h *DailyClosingHandler) SetCashControl(c *cashcontrol.Client) { h.cashControl = c }

func NewDailyClosingHandler(log *zap.Logger, client *ent.Client) *DailyClosingHandler {
	return &DailyClosingHandler{log: log, client: client}
}

type closeDayInput struct {
	OutletID   string  `json:"outlet_id"`
	CashActual float64 `json:"cash_actual"`
	Notes      string  `json:"notes"`
	// VarianceReasonCode is treasury's C6 reason for the day's cash difference (optional).
	VarianceReasonCode string `json:"variance_reason_code,omitempty"`
}

// CloseDayHandler handles POST /{tenantID}/pos/outlets/{outletID}/daily-close
func (h *DailyClosingHandler) CloseDay(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	outletIDStr := chi.URLParam(r, "outletID")
	outletID, err := uuid.Parse(outletIDStr)
	if err != nil {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}

	var input closeDayInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	// The day is the tenant's calendar day, midnight to midnight on its own clock. The closing keeps
	// that date as UTC midnight, the way the column is defined.
	now, loc := time.Now(), tenantLocation(ctx, h.client, tid)
	startOfDay := startOfDayIn(now, loc)
	endOfDay := startOfDay.AddDate(0, 0, 1)
	businessDate := calendarDateIn(now, loc)

	// Check if a closing already exists for today.
	existing, err := h.client.DailyClosing.Query().
		Where(
			dailyclosing.TenantID(tid),
			dailyclosing.OutletID(outletID),
			dailyclosing.BusinessDate(businessDate),
		).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		h.log.Error("daily closing query failed", zap.Error(err))
		jsonError(w, "failed to query daily closing", http.StatusInternalServerError)
		return
	}
	if existing != nil && existing.Status == "closed" {
		jsonError(w, "day is already closed", http.StatusConflict)
		return
	}

	// Aggregate today's drawers for this outlet.
	drawers, err := h.client.CashDrawer.Query().
		Where(
			cashdrawer.TenantID(tid),
			cashdrawer.OutletID(outletID),
		).
		All(ctx)
	if err != nil {
		h.log.Error("drawer query failed", zap.Error(err))
		jsonError(w, "failed to aggregate drawers", http.StatusInternalServerError)
		return
	}

	var drawerIDs []uuid.UUID
	var startingCash, cashSales float64
	for _, d := range drawers {
		if d.OpenedAt != nil && !d.OpenedAt.Before(startOfDay) && d.OpenedAt.Before(endOfDay) {
			drawerIDs = append(drawerIDs, d.ID)
			startingCash += d.StartingCash
		}
	}

	// Aggregate today's orders.
	orders, err := h.client.POSOrder.Query().
		Where(
			posorder.TenantID(tid),
			posorder.OutletID(outletID),
			posorder.StatusEQ("completed"),
			posorder.CreatedAtGTE(startOfDay),
			posorder.CreatedAtLT(endOfDay),
		).
		All(ctx)
	if err != nil {
		h.log.Error("orders query failed", zap.Error(err))
		jsonError(w, "failed to aggregate orders", http.StatusInternalServerError)
		return
	}

	var totalSales, totalDiscounts float64
	for _, o := range orders {
		totalSales += o.TotalAmount
		totalDiscounts += o.DiscountTotal
		cashSales += o.TotalAmount // simplified; ideally filter by cash tender
	}

	// Aggregate today's refunds.
	refunds, err := h.client.POSRefund.Query().
		Where(
			posrefund.OccurredAtGTE(startOfDay),
			posrefund.OccurredAtLT(endOfDay),
		).
		All(ctx)
	if err != nil {
		h.log.Error("refunds query failed", zap.Error(err))
		jsonError(w, "failed to aggregate refunds", http.StatusInternalServerError)
		return
	}
	// A refund row only names its sale, so the sale decides which outlet the money left.
	refundedOrders := make([]uuid.UUID, 0, len(refunds))
	for _, ref := range refunds {
		refundedOrders = append(refundedOrders, ref.OrderID)
	}
	ownOrders := map[uuid.UUID]bool{}
	if len(refundedOrders) > 0 {
		ids, idErr := h.client.POSOrder.Query().
			Where(posorder.IDIn(refundedOrders...), posorder.TenantID(tid), posorder.OutletID(outletID)).
			IDs(ctx)
		if idErr != nil {
			h.log.Error("refunded orders query failed", zap.Error(idErr))
			jsonError(w, "failed to aggregate refunds", http.StatusInternalServerError)
			return
		}
		for _, id := range ids {
			ownOrders[id] = true
		}
	}
	var totalRefunds float64
	for _, ref := range refunds {
		if ownOrders[ref.OrderID] {
			totalRefunds += ref.Amount
		}
	}

	// Aggregate logged cash-drawer movements for the day's drawers so an
	// unrecorded pay-out can't hide as "variance": pay-ins add to expected
	// cash; pay-outs and safe drops reduce it.
	var payIns, payOuts, cashDrops float64
	if len(drawerIDs) > 0 {
		events, evErr := h.client.CashDrawerEvent.Query().
			Where(cashdrawerevent.DrawerIDIn(drawerIDs...)).
			All(ctx)
		if evErr != nil {
			h.log.Warn("drawer events query failed", zap.Error(evErr))
		}
		for _, ev := range events {
			switch ev.EventType {
			case "pay_in":
				payIns += ev.Amount
			case "pay_out":
				payOuts += ev.Amount
			case "cash_drop":
				cashDrops += ev.Amount
			}
		}
	}

	cashExpected := startingCash + cashSales - totalRefunds + payIns - payOuts - cashDrops
	variance := input.CashActual - cashExpected

	// Get requesting user from claims.
	var closedBy *uuid.UUID
	if userIDStr := r.Header.Get("X-User-ID"); userIDStr != "" {
		if uid, err := uuid.Parse(userIDStr); err == nil {
			closedBy = &uid
		}
	}

	// Upsert the daily closing.
	create := h.client.DailyClosing.Create().
		SetTenantID(tid).
		SetOutletID(outletID).
		SetBusinessDate(businessDate).
		SetTotalSales(totalSales).
		SetTotalRefunds(totalRefunds).
		SetTotalDiscounts(totalDiscounts).
		SetTotalVoids(0).
		SetCashExpected(cashExpected).
		SetCashActual(input.CashActual).
		SetVariance(variance).
		SetTotalPayIns(payIns).
		SetTotalPayOuts(payOuts).
		SetTotalCashDrops(cashDrops).
		SetStatus("closed").
		SetDrawerIds(drawerIDs)

	notes := input.Notes
	reasonCode := cleanReasonCode(input.VarianceReasonCode)
	if reasonCode != "" {
		// The closing has no metadata column; the code is kept at the head of the notes.
		notes = strings.TrimSpace("[" + varianceReasonKey + ":" + reasonCode + "] " + notes)
	}
	if notes != "" {
		create = create.SetNotes(notes)
	}
	if closedBy != nil {
		create = create.SetClosedBy(*closedBy)
	}

	closing, err := create.Save(ctx)
	if err != nil {
		h.log.Error("daily closing create failed", zap.Error(err))
		jsonError(w, "failed to close day", http.StatusInternalServerError)
		return
	}

	// Non-blocking warning: set-aside (parked) items still unclaimed at day close. Shift close is
	// the hard gate (each waiter must claim or manager-void theirs); this count surfaces whatever
	// slipped through — e.g. a shift left open — so the manager resolves it, not silently loses it.
	outstandingHeld, hErr := h.client.HeldItem.Query().
		Where(
			enthelditem.TenantID(tid),
			enthelditem.OutletID(outletID),
			enthelditem.StatusEQ("held"),
		).
		Count(ctx)
	if hErr != nil {
		h.log.Warn("daily close: held items count failed", zap.Error(hErr))
	}

	// Per-KDS-station breakdown (bar vs kitchen orders/revenue) so the manager closing the day
	// can see each station's contribution alongside the cash reconciliation, not just a single
	// outlet-wide total.
	stationBreakdown, _, sbErr := computeKDSStationBreakdown(ctx, h.client, tid, &outletID, startOfDay, endOfDay)
	if sbErr != nil {
		h.log.Warn("daily close: kds station breakdown failed", zap.Error(sbErr))
	}

	// Close-of-day deposit instruction (C10). None when the feature is off or treasury cannot answer.
	instruction := closeDepositInstruction(r, h.client, h.cashControl, outletID, now)

	jsonOK(w, map[string]any{
		"closing":                closing,
		"deposit_instruction":    instruction,
		"variance_reason_code":   reasonCode,
		"outstanding_held_items": outstandingHeld,
		"station_breakdown":      stationBreakdown,
		"breakdown": map[string]float64{
			"starting_cash": startingCash,
			"cash_sales":    cashSales,
			"refunds":       totalRefunds,
			"pay_ins":       payIns,
			"pay_outs":      payOuts,
			"cash_drops":    cashDrops,
			"cash_expected": cashExpected,
			"cash_actual":   input.CashActual,
			"variance":      variance,
		},
	})
}

// ListDailyClosings handles GET /{tenantID}/pos/outlets/{outletID}/daily-closings
func (h *DailyClosingHandler) ListDailyClosings(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	outletIDStr := chi.URLParam(r, "outletID")
	outletID, err := uuid.Parse(outletIDStr)
	if err != nil {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}

	p := pagination.Parse(r)
	baseQ := h.client.DailyClosing.Query().Where(
		dailyclosing.TenantID(tid),
		dailyclosing.OutletID(outletID),
	)
	total, _ := baseQ.Clone().Count(r.Context())
	closings, err := baseQ.Order(ent.Desc(dailyclosing.FieldBusinessDate)).Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		h.log.Error("list daily closings failed", zap.Error(err))
		jsonError(w, "failed to list closings", http.StatusInternalServerError)
		return
	}

	jsonOK(w, pagination.NewResponse(closings, total, p))
}

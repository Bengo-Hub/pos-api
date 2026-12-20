package handlers

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/cashdrawer"
	"github.com/bengobox/pos-service/internal/ent/cashdrawerevent"
	"github.com/bengobox/pos-service/internal/ent/posdevicesession"
	"github.com/bengobox/pos-service/internal/modules/approvals"
	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
	"github.com/bengobox/pos-service/internal/platform/events"
)

// DrawerHandler handles cash drawer lifecycle endpoints.
type DrawerHandler struct {
	log       *zap.Logger
	client    *ent.Client
	publisher *events.Publisher
	auditSvc  *audit.Service
	// approvalSvc gates a no-sale drawer open on tills whose limits require approval (C32).
	approvalSvc *approvals.Service
	// cashControl fetches the close-of-day deposit instruction (C10); nil closes as before.
	cashControl *cashcontrol.Client
}

// SetCashControl wires treasury's deposit instruction into the drawer close (C10).
func (h *DrawerHandler) SetCashControl(c *cashcontrol.Client) { h.cashControl = c }

// SetApprovalService wires per-till cashier limits; nil keeps today's behaviour.
func (h *DrawerHandler) SetApprovalService(s *approvals.Service) { h.approvalSvc = s }

func NewDrawerHandler(log *zap.Logger, client *ent.Client, publisher *events.Publisher) *DrawerHandler {
	return &DrawerHandler{log: log, client: client, publisher: publisher}
}

// SetAuditService wires the centralized audit trail for cash-drawer movements.
func (h *DrawerHandler) SetAuditService(a *audit.Service) { h.auditSvc = a }

type openDrawerInput struct {
	OutletID     string  `json:"outletId"`
	DeviceID     string  `json:"deviceId"`
	StartingCash float64 `json:"startingCash"`
}

// OpenDrawer handles POST /{tenantID}/pos/drawers/open
func (h *DrawerHandler) OpenDrawer(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	var input openDrawerInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	outletID := parseOptionalUUID(input.OutletID, r)
	deviceID, _ := uuid.Parse(input.DeviceID)

	now := time.Now()
	drawer, err := h.client.CashDrawer.Create().
		SetTenantID(tid).
		SetOutletID(outletID).
		SetDeviceID(deviceID).
		SetStartingCash(input.StartingCash).
		SetStatus("open").
		SetOpenedAt(now).
		Save(r.Context())
	if err != nil {
		h.log.Error("open drawer failed", zap.Error(err))
		jsonError(w, "failed to open drawer", http.StatusInternalServerError)
		return
	}

	// Auto-create a POSDeviceSession (shift) for this device if none is open.
	// This keeps the drawer and shift in sync without requiring a separate API call.
	if deviceID != uuid.Nil {
		openExists, _ := h.client.POSDeviceSession.Query().
			Where(posdevicesession.TenantID(tid), posdevicesession.DeviceID(deviceID), posdevicesession.SessionStatus("open")).
			Exist(r.Context())
		if !openExists {
			userID := uuid.Nil
			if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
				userID, _ = uuid.Parse(claims.Subject)
			}
			_, _ = h.client.POSDeviceSession.Create().
				SetTenantID(tid).
				SetDeviceID(deviceID).
				SetUserID(userID).
				SetSessionStatus("open").
				SetFloatAmount(input.StartingCash).
				SetOpenedAt(now).
				Save(r.Context())
		}
	}

	w.WriteHeader(http.StatusCreated)
	jsonOK(w, drawer)
}

// GetCurrentDrawer handles GET /{tenantID}/pos/drawers/current
func (h *DrawerHandler) GetCurrentDrawer(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	drawer, err := h.client.CashDrawer.Query().
		Where(cashdrawer.TenantID(tid), cashdrawer.Status("open")).
		Order(ent.Desc(cashdrawer.FieldOpenedAt)).
		First(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			jsonOK(w, map[string]any{"drawer": nil, "isOpen": false})
			return
		}
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	jsonOK(w, map[string]any{"drawer": drawer, "isOpen": true})
}

type closeDrawerInput struct {
	EndingCash float64 `json:"endingCash"`
	// VarianceReasonCode is treasury's C6 reason for a counted-cash difference (optional).
	VarianceReasonCode string `json:"varianceReasonCode,omitempty"`
}

// CloseDrawer handles POST /{tenantID}/pos/drawers/{id}/close
func (h *DrawerHandler) CloseDrawer(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	drawerID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "invalid drawer id", http.StatusBadRequest)
		return
	}

	var input closeDrawerInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	drawer, err := h.client.CashDrawer.Query().
		Where(cashdrawer.ID(drawerID), cashdrawer.TenantID(tid)).
		Only(r.Context())
	if err != nil {
		jsonError(w, "drawer not found", http.StatusNotFound)
		return
	}

	// Fold this drawer's logged movements into the expected cash so the variance
	// reflects pay-ins/outs and safe drops (an unrecorded pay-out shows as a shortfall).
	var payIns, payOuts, cashDrops float64
	if events, evErr := h.client.CashDrawerEvent.Query().
		Where(cashdrawerevent.DrawerID(drawerID)).All(r.Context()); evErr == nil {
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
	expectedCash := drawer.StartingCash + payIns - payOuts - cashDrops
	variance := input.EndingCash - expectedCash

	now := time.Now()
	upd := drawer.Update().
		SetEndingCash(input.EndingCash).
		SetStatus("closed").
		SetClosedAt(now)
	if code := cleanReasonCode(input.VarianceReasonCode); code != "" {
		meta := map[string]any{}
		for k, v := range drawer.Metadata {
			meta[k] = v
		}
		meta[varianceReasonKey] = code
		upd = upd.SetMetadata(meta)
	}
	updated, err := upd.Save(r.Context())
	if err != nil {
		jsonError(w, "close failed", http.StatusInternalServerError)
		return
	}

	// Close-of-day deposit instruction (C10): kept on the drawer and returned to the till. Without
	// one (feature off, treasury down) the close is exactly as before.
	instruction := closeDepositInstruction(r, h.client, h.cashControl, updated.OutletID, now)
	if instruction != nil {
		meta := map[string]any{}
		for k, v := range updated.Metadata {
			meta[k] = v
		}
		meta[depositInstructionKey] = instruction
		if saved, serr := updated.Update().SetMetadata(meta).Save(r.Context()); serr == nil {
			updated = saved
		} else {
			h.log.Warn("drawer close: deposit instruction not stored", zap.Error(serr))
		}
	}

	if h.publisher != nil {
		go func() {
			data := map[string]any{
				"drawer_id":     updated.ID.String(),
				"tenant_id":     updated.TenantID.String(),
				"outlet_id":     updated.OutletID.String(),
				"starting_cash": updated.StartingCash,
				"ending_cash":   input.EndingCash,
				"expected_cash": expectedCash,
				"variance":      variance,
				"opened_at":     updated.OpenedAt.Format(time.RFC3339),
				"closed_at":     now.Format(time.RFC3339),
			}
			if err := h.publisher.PublishDrawerClosed(r.Context(), updated.TenantID, data); err != nil {
				h.log.Warn("failed to publish pos.drawer.closed", zap.String("drawer_id", updated.ID.String()), zap.Error(err))
			}
		}()
	}

	jsonOK(w, map[string]any{
		"drawer":              updated,
		"deposit_instruction": instruction,
		"breakdown": map[string]float64{
			"starting_cash": drawer.StartingCash,
			"pay_ins":       payIns,
			"pay_outs":      payOuts,
			"cash_drops":    cashDrops,
			"expected_cash": expectedCash,
			"ending_cash":   input.EndingCash,
			"variance":      variance,
		},
	})
}

// ListDrawerHistory handles GET /{tenantID}/pos/drawers
func (h *DrawerHandler) ListDrawerHistory(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	p := pagination.Parse(r)
	baseQ := h.client.CashDrawer.Query().Where(cashdrawer.TenantID(tid))
	total, _ := baseQ.Clone().Count(r.Context())
	drawers, err := baseQ.Order(ent.Desc(cashdrawer.FieldOpenedAt)).Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	jsonOK(w, pagination.NewResponse(drawers, total, p))
}

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	enthelditem "github.com/bengobox/pos-service/internal/ent/helditem"
	"github.com/bengobox/pos-service/internal/ent/posdevice"
	"github.com/bengobox/pos-service/internal/ent/posdevicesession"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
	"github.com/bengobox/pos-service/internal/modules/shifts"
	"github.com/bengobox/pos-service/internal/platform/subscriptions"
)

// errLimitWritten signals that a 402 limit-reached response was already written to the
// ResponseWriter, so the caller must return without writing again.
var errLimitWritten = errors.New("subscription limit response written")

// devicePublisher announces shifts and new devices (events.Publisher).
type devicePublisher interface {
	PublishShift(ctx context.Context, tenantID uuid.UUID, ended bool, data map[string]any) error
	PublishDeviceRegistered(ctx context.Context, tenantID uuid.UUID, data map[string]any) error
}

// DeviceHandler handles device session (shift) endpoints.
type DeviceHandler struct {
	log    *zap.Logger
	client *ent.Client
	pub    devicePublisher
	tills  tillChecker    // what a shift means for attendance (shift_clock.go); nil: not asked
	audit  *audit.Service // nil: not recorded
	// cashControl fetches the close-of-day deposit instruction (C10); nil closes as before.
	cashControl *cashcontrol.Client
}

// SetCashControl wires treasury's deposit instruction into the shift close (C10).
func (h *DeviceHandler) SetCashControl(c *cashcontrol.Client) { h.cashControl = c }

func NewDeviceHandler(log *zap.Logger, client *ent.Client) *DeviceHandler {
	return &DeviceHandler{log: log, client: client}
}

// SetPublisher injects the event publisher for usage tracking events.
func (h *DeviceHandler) SetPublisher(pub devicePublisher) {
	h.pub = pub
}

// ListDevices handles GET /{tenantID}/pos/devices
// Returns all registered terminals for the tenant with outlet info.
func (h *DeviceHandler) ListDevices(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	p := pagination.Parse(r)
	baseQ := h.client.POSDevice.Query().Where(posdevice.TenantID(tid))
	total, _ := baseQ.Clone().Count(r.Context())
	devices, err := baseQ.WithOutlet().Order(ent.Desc(posdevice.FieldRegisteredAt)).Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		h.log.Error("list devices failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type deviceResp struct {
		ID           string  `json:"id"`
		DeviceCode   string  `json:"device_code"`
		DeviceType   string  `json:"device_type"`
		Status       string  `json:"status"`
		OutletName   string  `json:"outlet_name,omitempty"`
		LastSeenAt   *string `json:"last_seen_at,omitempty"`
		RegisteredAt string  `json:"registered_at"`
		// Clients are the browsers/phones/PCs that signed in on this device row, most recent
		// first (see touchOutletDeviceClient).
		Clients []map[string]any `json:"clients"`
	}

	result := make([]deviceResp, 0, len(devices))
	for _, d := range devices {
		dr := deviceResp{
			ID:           d.ID.String(),
			DeviceCode:   d.DeviceCode,
			DeviceType:   d.DeviceType,
			Status:       d.Status,
			RegisteredAt: d.RegisteredAt.Format(time.RFC3339),
			Clients:      deviceClientList(d.Metadata),
		}
		if d.LastSeenAt != nil {
			s := d.LastSeenAt.Format(time.RFC3339)
			dr.LastSeenAt = &s
		}
		if d.Edges.Outlet != nil {
			dr.OutletName = d.Edges.Outlet.Name
		}
		result = append(result, dr)
	}

	jsonOK(w, pagination.NewResponse(result, total, p))
}

// GetCurrentSession handles GET /{tenantID}/pos/devices/current/sessions/current
// Returns the open session for the currently authenticated user, or 404.
func (h *DeviceHandler) GetCurrentSession(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	userID := currentUserID(r)

	session, err := h.client.POSDeviceSession.Query().
		Where(
			posdevicesession.TenantID(tid),
			posdevicesession.UserID(userID),
			posdevicesession.SessionStatus("open"),
		).
		Order(ent.Desc(posdevicesession.FieldOpenedAt)).
		First(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		jsonOK(w, nil)
		return
	}

	jsonOK(w, session)
}

type openSessionInput struct {
	OpeningFloat float64        `json:"opening_float"`
	DeviceID     *uuid.UUID     `json:"device_id,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	// Location goes to the ERP with the shift event (shift_clock.go).
	Location *shiftLocation `json:"location,omitempty"`
}

// OpenSession handles POST /{tenantID}/pos/devices/current/sessions/open
func (h *DeviceHandler) OpenSession(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	userID := currentUserID(r)

	var input openSessionInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Resolve the device_id — must be a real POSDevice FK or session creation fails.
	deviceID, err := h.resolveOrCreateDevice(w, r, tid, input.DeviceID)
	if err != nil {
		if errors.Is(err, errLimitWritten) {
			return // 402 device_limit_reached already written
		}
		h.log.Error("could not resolve device", zap.Error(err))
		jsonError(w, "failed to resolve device", http.StatusInternalServerError)
		return
	}

	meta := input.Metadata
	if meta == nil {
		meta = map[string]any{}
	}

	session, err := h.client.POSDeviceSession.Create().
		SetTenantID(tid).
		SetDeviceID(deviceID).
		SetUserID(userID).
		SetSessionStatus("open").
		SetFloatAmount(input.OpeningFloat).
		SetOpenedAt(time.Now()).
		SetMetadata(meta).
		Save(r.Context())
	if err != nil {
		h.log.Error("open session failed", zap.Error(err))
		jsonError(w, "failed to open session", http.StatusInternalServerError)
		return
	}
	h.publishShift(r.Context(), session, false, input.Location)

	w.WriteHeader(http.StatusCreated)
	jsonOK(w, session)
}

// publishShift announces a shift that was started or ended. The shift itself is already saved, so a
// failure is only logged.
func (h *DeviceHandler) publishShift(ctx context.Context, session *ent.POSDeviceSession, ended bool, loc *shiftLocation) {
	if h.pub == nil || session.UserID == uuid.Nil {
		return
	}
	dev, err := h.client.POSDevice.Query().Where(posdevice.ID(session.DeviceID)).WithOutlet().Only(ctx)
	if err != nil {
		h.log.Warn("shift event: device not loaded", zap.String("session_id", session.ID.String()), zap.Error(err))
		dev = nil
	}
	if err := h.pub.PublishShift(ctx, session.TenantID, ended, shiftEvent(ctx, session, dev, ended, loc)); err != nil {
		h.log.Warn("shift event not published", zap.String("session_id", session.ID.String()), zap.Bool("ended", ended), zap.Error(err))
	}
}

// resolveOrCreateDevice finds an existing POSDevice for the outlet (from JWT claims or
// input.DeviceID), or creates a web_terminal device on first use.
// The POSDeviceSession schema requires a valid device_id FK.
func (h *DeviceHandler) resolveOrCreateDevice(w http.ResponseWriter, r *http.Request, tid uuid.UUID, inputDeviceID *uuid.UUID) (uuid.UUID, error) {
	ctx := r.Context()

	// Caller-supplied device_id takes precedence when it's a real FK.
	if inputDeviceID != nil {
		exists, _ := h.client.POSDevice.Query().
			Where(posdevice.ID(*inputDeviceID), posdevice.TenantID(tid)).
			Exist(ctx)
		if exists {
			return *inputDeviceID, nil
		}
	}

	// Resolve outlet from JWT claims (terminal sessions have OutletID in claims).
	var outletID uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok && claims.OutletID != "" {
		if id, err := uuid.Parse(claims.OutletID); err == nil {
			outletID = id
		}
	}
	if outletID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("outlet_id not available in claims")
	}

	// Look for an existing web_terminal device for this outlet.
	existingID, err := h.client.POSDevice.Query().
		Where(posdevice.TenantID(tid), posdevice.OutletID(outletID), posdevice.DeviceType("web_terminal")).
		FirstID(ctx)
	if err == nil {
		return existingID, nil
	}
	if !ent.IsNotFound(err) {
		return uuid.Nil, err
	}

	// Create a web_terminal device for this outlet on first use.
	// Enforce the plan's max_devices structural cap before provisioning a NEW device
	// (existing-device reuse above is never blocked). Hard-block, no overage.
	if count, cerr := h.client.POSDevice.Query().Where(posdevice.TenantID(tid)).Count(ctx); cerr == nil {
		if !subscriptions.CheckDeviceLimit(w, r, count) {
			return uuid.Nil, errLimitWritten
		}
	}

	device, err := h.client.POSDevice.Create().
		SetTenantID(tid).
		SetOutletID(outletID).
		SetDeviceCode(fmt.Sprintf("WEB-%s", outletID.String()[:8])).
		SetDeviceType("web_terminal").
		SetStatus("active").
		Save(ctx)
	if err != nil {
		return uuid.Nil, err
	}

	if h.pub != nil {
		_ = h.pub.PublishDeviceRegistered(ctx, tid, map[string]any{
			"device_id":   device.ID.String(),
			"outlet_id":   outletID.String(),
			"device_type": device.DeviceType,
		})
	}
	return device.ID, nil
}

// resolveCurrentDeviceID resolves the CURRENT terminal's device_id from JWT claims WITHOUT
// creating one (unlike resolveOrCreateDevice). Returns (id, true) when a web_terminal device
// exists for the caller's outlet; (uuid.Nil, false) otherwise. Used to close a device-scoped
// shift regardless of which user opened it.
func (h *DeviceHandler) resolveCurrentDeviceID(r *http.Request, tid uuid.UUID) (uuid.UUID, bool) {
	ctx := r.Context()
	var outletID uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok && claims.OutletID != "" {
		if id, err := uuid.Parse(claims.OutletID); err == nil {
			outletID = id
		}
	}
	return outletWebTerminalID(ctx, h.client, tid, outletID)
}

// outletWebTerminalID is the outlet's shared web_terminal device, without creating one. Every
// browser at the outlet uses this row; which browser it actually was lives in the client trail
// (audit.TrailHook) and the device's metadata.clients.
func outletWebTerminalID(ctx context.Context, client *ent.Client, tid, outletID uuid.UUID) (uuid.UUID, bool) {
	if outletID == uuid.Nil {
		return uuid.Nil, false
	}
	id, err := client.POSDevice.Query().
		Where(posdevice.TenantID(tid), posdevice.OutletID(outletID), posdevice.DeviceType("web_terminal")).
		FirstID(ctx)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

type closeSessionInput struct {
	ClosingFloat float64        `json:"closing_float"`
	Notes        string         `json:"notes,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	// Location goes to the ERP with the shift event (shift_clock.go).
	Location *shiftLocation `json:"location,omitempty"`
}

// CloseSession handles POST /{tenantID}/pos/devices/current/sessions/close
// Saves the closing float, calculates expected cash, and records variance.
func (h *DeviceHandler) CloseSession(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	userID := currentUserID(r)

	var input closeSessionInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Find the open session to close. Prefer the caller's own open session, but fall back to
	// the CURRENT terminal's open session (any user) so a manager can end the shift on their
	// device even when a cashier opened it — the "/devices/current/sessions/close" contract is
	// device-scoped. Without this fallback a manager closing another user's shift got a spurious
	// 404 "no open session found".
	session, err := h.client.POSDeviceSession.Query().
		Where(
			posdevicesession.TenantID(tid),
			posdevicesession.UserID(userID),
			posdevicesession.SessionStatus("open"),
		).
		Order(ent.Desc(posdevicesession.FieldOpenedAt)).
		First(r.Context())
	if ent.IsNotFound(err) {
		if deviceID, ok := h.resolveCurrentDeviceID(r, tid); ok {
			session, err = h.client.POSDeviceSession.Query().
				Where(
					posdevicesession.TenantID(tid),
					posdevicesession.DeviceID(deviceID),
					posdevicesession.SessionStatus("open"),
				).
				Order(ent.Desc(posdevicesession.FieldOpenedAt)).
				First(r.Context())
		}
	}
	if err != nil {
		jsonError(w, "no open session found", http.StatusNotFound)
		return
	}

	// Shift-close guard: a waiter must resolve (claim or void) every item they SET ASIDE this
	// shift before closing — otherwise a made-but-unpaid item silently disappears. Block the
	// close and return the outstanding held items so the UI can prompt.
	heldOpen, _ := h.client.HeldItem.Query().
		Where(
			enthelditem.TenantID(tid),
			enthelditem.StatusEQ("held"),
			enthelditem.Or(
				enthelditem.ShiftSessionID(session.ID),
				enthelditem.HeldByUserID(session.UserID),
			),
		).
		All(r.Context())
	if len(heldOpen) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":      "you have set-aside items that must be claimed or voided before closing your shift",
			"code":       "held_items_outstanding",
			"held_items": heldOpen,
			"held_count": len(heldOpen),
		})
		return
	}

	// The variance reason (treasury's C6 code) rides in metadata; keep it to a code's shape.
	if raw, ok := input.Metadata[varianceReasonKey].(string); ok {
		if code := cleanReasonCode(raw); code != "" {
			input.Metadata[varianceReasonKey] = code
		} else {
			delete(input.Metadata, varianceReasonKey)
		}
	}

	// Close via the SINGLE shared close path (same code the auto-end worker uses).
	// The conditional update inside shifts.CloseSession is HA race-safe.
	closingFloat := input.ClosingFloat
	updated, expectedCash, err := shifts.CloseSession(r.Context(), h.client, session, shifts.CloseOptions{
		ClosingFloat: &closingFloat,
		Notes:        input.Notes,
		Metadata:     input.Metadata,
		Auto:         false,
	})
	if err != nil {
		if errors.Is(err, shifts.ErrSessionAlreadyClosed) {
			jsonError(w, "no open session found", http.StatusNotFound)
			return
		}
		h.log.Error("close session failed", zap.Error(err))
		jsonError(w, "failed to close session", http.StatusInternalServerError)
		return
	}

	// Only a shift somebody ended themselves counts as going home. The auto-end worker and a manager
	// who ends a colleague's shift say nothing: they may do it hours after the person left.
	if updated.UserID == userID {
		h.publishShift(r.Context(), updated, true, input.Location)
	}

	variance := closingFloat - expectedCash

	// Close-of-day deposit instruction (C10) for the till's outlet: kept on the shift (the printed
	// shift report shows it) and returned to the close screen. None when the feature is off or
	// treasury cannot answer; the close itself is already done.
	var instruction map[string]any
	if dev, derr := h.client.POSDevice.Get(r.Context(), session.DeviceID); derr == nil {
		at := time.Now()
		if updated.ClosedAt != nil {
			at = *updated.ClosedAt
		}
		instruction = closeDepositInstruction(r, h.client, h.cashControl, dev.OutletID, at)
	}
	if instruction != nil {
		meta := map[string]any{}
		for k, v := range updated.Metadata {
			meta[k] = v
		}
		meta[depositInstructionKey] = instruction
		if saved, serr := updated.Update().SetMetadata(meta).Save(r.Context()); serr == nil {
			updated = saved
		} else {
			h.log.Warn("shift close: deposit instruction not stored", zap.Error(serr))
		}
	}

	jsonOK(w, map[string]any{
		"session":             updated,
		"expected_cash":       expectedCash,
		"variance":            variance,
		"deposit_instruction": instruction,
	})
}

// SessionSummaryResponse is the full live summary for an open shift.
type SessionSummaryResponse struct {
	SessionID       string            `json:"session_id"`
	OpenedAt        time.Time         `json:"opened_at"`
	OpeningFloat    float64           `json:"opening_float"`
	OrderCount      int               `json:"order_count"`
	TotalRevenue    float64           `json:"total_revenue"`
	ExpectedCash    float64           `json:"expected_cash"`
	RefundCount     int               `json:"refund_count"`
	TotalRefunds    float64           `json:"total_refunds"`
	VoidCount       int               `json:"void_count"`
	TenderBreakdown []TenderBreakdown `json:"tender_breakdown"`
	// Flattened convenience fields for frontend components.
	CashInTotal float64 `json:"cash_in_total"`
	CardTotal   float64 `json:"card_total"`
	MpesaTotal  float64 `json:"mpesa_total"`
	// CashRefunds is cash handed back for returns during the shift (already netted out of
	// ExpectedCash).
	CashRefunds float64 `json:"cash_refunds"`
}

// TenderBreakdown is the revenue split by payment method.
type TenderBreakdown struct {
	TenderName string  `json:"tender_name"`
	TenderType string  `json:"tender_type"`
	Amount     float64 `json:"amount"`
	Count      int     `json:"count"`
}

// GetSessionSummary handles GET /{tenantID}/pos/devices/current/sessions/current/summary
// Returns aggregated sales stats for the active shift with payment method breakdown.
func (h *DeviceHandler) GetSessionSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	userID := currentUserID(r)

	session, err := h.client.POSDeviceSession.Query().
		Where(
			posdevicesession.TenantID(tid),
			posdevicesession.UserID(userID),
			posdevicesession.SessionStatus("open"),
		).
		Order(ent.Desc(posdevicesession.FieldOpenedAt)).
		First(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		jsonOK(w, nil)
		return
	}

	// One shared scope for every shift figure (the shift user's sales and takings inside the
	// shift window), the same numbers the close variance is computed from.
	sum, err := shifts.Summarize(r.Context(), h.client, session)
	if err != nil {
		h.log.Error("session summary failed", zap.Error(err))
		jsonError(w, "failed to compute session summary", http.StatusInternalServerError)
		return
	}

	jsonOK(w, SessionSummaryResponse{
		SessionID:       session.ID.String(),
		OpenedAt:        session.OpenedAt,
		OpeningFloat:    session.FloatAmount,
		OrderCount:      sum.OrderCount,
		TotalRevenue:    sum.Revenue,
		ExpectedCash:    sum.ExpectedCash,
		RefundCount:     sum.RefundCount,
		TotalRefunds:    sum.Refunds,
		VoidCount:       sum.VoidCount,
		TenderBreakdown: methodBreakdown(sum.Methods),
		CashInTotal:     sum.CashTaken,
		CardTotal:       sum.CardTotal,
		MpesaTotal:      sum.MobileMoney,
		CashRefunds:     sum.CashRefunds,
	})
}

// methodBreakdown renders the shift takings per payment method with the All-Sales labels.
func methodBreakdown(methods []shifts.MethodTotal) []TenderBreakdown {
	out := make([]TenderBreakdown, 0, len(methods))
	for _, m := range methods {
		out = append(out, TenderBreakdown{
			TenderName: exportMethodLabel(m.Method),
			TenderType: m.Group,
			Amount:     m.Amount,
			Count:      m.Count,
		})
	}
	return out
}

// GetSessionHistory handles GET /{tenantID}/pos/devices/current/sessions/history
// Returns the last N closed sessions for the currently authenticated user.
func (h *DeviceHandler) GetSessionHistory(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	userID := currentUserID(r)

	// Filters: date range on opened_at (YYYY-MM-DD interpreted in the tenant timezone, so a
	// day matches the till's wall clock) + session status (open|closed).
	preds := []predicate.POSDeviceSession{
		posdevicesession.TenantID(tid),
		posdevicesession.UserID(userID),
	}
	loc := tenantLocation(r.Context(), h.client, tid)
	if from := parseDateParam(r.URL.Query().Get("from"), false, loc); from != nil {
		preds = append(preds, posdevicesession.OpenedAtGTE(*from))
	}
	if to := parseDateParam(r.URL.Query().Get("to"), true, loc); to != nil {
		preds = append(preds, posdevicesession.OpenedAtLTE(*to))
	}
	if st := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status"))); st == "open" || st == "closed" {
		preds = append(preds, posdevicesession.SessionStatusEQ(st))
	}

	p := pagination.Parse(r)
	baseQ := h.client.POSDeviceSession.Query().Where(preds...)
	total, _ := baseQ.Clone().Count(r.Context())
	sessions, err := baseQ.
		Order(ent.Desc(posdevicesession.FieldOpenedAt)).
		Limit(p.Limit).
		Offset(p.Offset).
		All(r.Context())
	if err != nil {
		h.log.Error("session history query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	// For each closed session, attach quick stats from orders.
	type sessionRow struct {
		ID           string   `json:"id"`
		Status       string   `json:"status"`
		OpenedAt     string   `json:"opened_at"`
		ClosedAt     *string  `json:"closed_at,omitempty"`
		OpeningFloat float64  `json:"opening_float"`
		ClosingFloat *float64 `json:"closing_float,omitempty"`
		Variance     *float64 `json:"variance,omitempty"`
		Notes        string   `json:"notes,omitempty"`
		AutoClosed   bool     `json:"auto_closed"`
		OrderCount   int      `json:"order_count"`
		TotalRevenue float64  `json:"total_revenue"`
	}

	// Every row is this user's shift, so one query over the span of the page buckets all of them
	// (the same user + window scope as the shift summary), instead of a query per row.
	totals, terr := shifts.OrderTotalsForSessions(r.Context(), h.client, tid, userID, sessions)
	if terr != nil {
		h.log.Warn("session history: order totals failed", zap.Error(terr))
	}

	rows := make([]sessionRow, 0, len(sessions))
	for _, s := range sessions {
		tot := totals[s.ID]
		autoClosed := false
		if v, ok := s.Metadata["auto_closed"].(bool); ok {
			autoClosed = v
		}

		row := sessionRow{
			ID:           s.ID.String(),
			Status:       s.SessionStatus,
			OpenedAt:     s.OpenedAt.Format(time.RFC3339),
			OpeningFloat: s.FloatAmount,
			Notes:        s.Notes,
			AutoClosed:   autoClosed,
			OrderCount:   tot.OrderCount,
			TotalRevenue: tot.Revenue,
		}
		if s.ClosedAt != nil {
			ts := s.ClosedAt.Format(time.RFC3339)
			row.ClosedAt = &ts
		}
		if s.ClosingFloat != nil {
			row.ClosingFloat = s.ClosingFloat
		}
		if s.Variance != nil {
			row.Variance = s.Variance
		}
		rows = append(rows, row)
	}

	jsonOK(w, pagination.NewResponse(rows, total, p))
}

// currentUserID extracts the user UUID from JWT claims; falls back to nil UUID.
func currentUserID(r *http.Request) uuid.UUID {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims.Subject == "" {
		return uuid.Nil
	}
	id, err := uuid.Parse(claims.Subject)
	if err != nil {
		return uuid.Nil
	}
	return id
}

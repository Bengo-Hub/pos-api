package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/approvals"
)

// approvalRequestAction is the step-up and one-time-code action that approves a ladder request.
// Any active staff member may step up for it; the ladder then checks the approver's role.
const approvalRequestAction = "approval.request"

// ApprovalRequestHandler serves the approvals inbox and the per-till cashier limits (C32).
type ApprovalRequestHandler struct {
	log    *zap.Logger
	client *ent.Client
	svc    *approvals.Service
	secret []byte
}

// NewApprovalRequestHandler builds the handler. secret is the terminal secret that signs step-up
// approval tokens (PIN and staff card).
func NewApprovalRequestHandler(log *zap.Logger, client *ent.Client, svc *approvals.Service, secret []byte) *ApprovalRequestHandler {
	return &ApprovalRequestHandler{log: log, client: client, svc: svc, secret: secret}
}

// RegisterRoutes mounts the routes on the tenant's /pos group.
func (h *ApprovalRequestHandler) RegisterRoutes(pos chi.Router) {
	pos.Post("/approval-requests", h.Create)
	pos.Get("/approval-requests", h.List)
	pos.Get("/approval-requests/{id}", h.Get)
	pos.Post("/approval-requests/{id}/approve", h.Approve)
	pos.Post("/approval-requests/{id}/decline", h.Decline)
	pos.Post("/approval-requests/{id}/cancel", h.Cancel)
	pos.Get("/cashier-limits/check", h.CheckLimit)
}

func callerID(r *http.Request) (uuid.UUID, string) {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil {
		return uuid.Nil, ""
	}
	id, _ := uuid.Parse(claims.Subject)
	return id, claims.Email
}

// callerRoles are the caller's roles for the ladder: token roles, the canonical POS role, and
// "owner" for a platform owner or superuser.
func callerRoles(r *http.Request) []string {
	roles := []string{}
	if role := requesterRole(r); role != "" {
		roles = append(roles, role)
	}
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil {
		roles = append(roles, claims.Roles...)
		if claims.IsPlatformOwner || claims.IsSuperuser() {
			roles = append(roles, "owner")
		}
	}
	return roles
}

type createApprovalInput struct {
	Action     string         `json:"action"`
	Amount     float64        `json:"amount"`
	Currency   string         `json:"currency"`
	OutletID   string         `json:"outlet_id"`
	DeviceID   string         `json:"device_id"`
	Reason     string         `json:"reason"`
	EntityType string         `json:"entity_type"`
	EntityID   string         `json:"entity_id"`
	Context    map[string]any `json:"context"`
}

// Create handles POST /{tenant}/pos/approval-requests: the till raises a request for an action
// beyond its limits.
func (h *ApprovalRequestHandler) Create(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	userID, name := callerID(r)
	if userID == uuid.Nil {
		jsonError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	var in createApprovalInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	var outletID *uuid.UUID
	if id, perr := uuid.Parse(firstNonEmpty(in.OutletID, r.Header.Get("X-Outlet-ID"))); perr == nil {
		outletID = &id
	}
	req, err := h.svc.Create(r.Context(), approvals.CreateInput{
		TenantID: tid, OutletID: outletID, DeviceID: in.DeviceID, Action: in.Action, Amount: in.Amount,
		Currency: in.Currency, RequestedBy: userID, Name: name, Reason: in.Reason,
		EntityType: in.EntityType, EntityID: in.EntityID, Context: in.Context,
	})
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	respondJSON(w, http.StatusCreated, h.view(r, req))
}

// List handles GET /{tenant}/pos/approval-requests. By default it is the caller's inbox: pending
// requests the caller can decide now. ?mine=1 lists the caller's own requests; ?status filters.
func (h *ApprovalRequestHandler) List(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	userID, _ := callerID(r)
	f := approvals.ListFilter{Status: r.URL.Query().Get("status")}
	if r.URL.Query().Get("mine") == "1" {
		f.RequestedBy = &userID
	} else {
		if f.Status == "" {
			f.Status = "pending"
		}
		f.ActorRoles = callerRoles(r)
	}
	rows, err := h.svc.List(r.Context(), tid, f)
	if err != nil {
		h.log.Error("list approval requests", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, h.view(r, row))
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": out})
}

// Get handles GET /{tenant}/pos/approval-requests/{id}; the till polls it while it waits.
func (h *ApprovalRequestHandler) Get(w http.ResponseWriter, r *http.Request) {
	tid, id, ok := h.ids(w, r)
	if !ok {
		return
	}
	rows, err := h.svc.List(r.Context(), tid, approvals.ListFilter{Limit: 200})
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	for _, row := range rows {
		if row.ID == id {
			respondJSON(w, http.StatusOK, h.view(r, row))
			return
		}
	}
	row, err := h.client.ApprovalRequest.Get(r.Context(), id)
	if err != nil || row.TenantID != tid {
		jsonError(w, "approval request not found", http.StatusNotFound)
		return
	}
	respondJSON(w, http.StatusOK, h.view(r, row))
}

type decideApprovalInput struct {
	// Method: session (the signed-in approver), pin or card (a step-up approval_token for
	// "approval.request"), or code (a one-time code a manager generated for "approval.request").
	Method        string `json:"method"`
	ApprovalToken string `json:"approval_token"`
	ApprovalCode  string `json:"approval_code"`
	OutletID      string `json:"outlet_id"`
	Reason        string `json:"reason"`
}

// approver works out who is deciding from the chosen method.
func (h *ApprovalRequestHandler) approver(r *http.Request, tid uuid.UUID, in decideApprovalInput) (approvals.Approver, bool) {
	switch in.Method {
	case "pin", "card":
		id, ok := verifyApprovalToken(in.ApprovalToken, approvalRequestAction, h.secret)
		if !ok {
			return approvals.Approver{}, false
		}
		a := approvals.Approver{UserID: id, Method: in.Method}
		h.svc.ResolveStaffRole(r.Context(), tid, &a)
		return a, true
	case "code":
		outletID, _ := uuid.Parse(firstNonEmpty(in.OutletID, r.Header.Get("X-Outlet-ID")))
		id, ok := redeemActionApprovalCode(r.Context(), h.client, h.log, tid, outletID, approvalRequestAction, in.ApprovalCode)
		if !ok {
			return approvals.Approver{}, false
		}
		a := approvals.Approver{UserID: id, Method: "code"}
		h.svc.ResolveStaffRole(r.Context(), tid, &a)
		return a, true
	default:
		id, name := callerID(r)
		if id == uuid.Nil {
			return approvals.Approver{}, false
		}
		a := approvals.Approver{UserID: id, Name: name, Roles: callerRoles(r), Method: "session"}
		h.svc.ResolveStaffRole(r.Context(), tid, &a)
		return a, true
	}
}

// Approve handles POST /{tenant}/pos/approval-requests/{id}/approve.
func (h *ApprovalRequestHandler) Approve(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, true)
}

// Decline handles POST /{tenant}/pos/approval-requests/{id}/decline (reason required).
func (h *ApprovalRequestHandler) Decline(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, false)
}

func (h *ApprovalRequestHandler) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	tid, id, ok := h.ids(w, r)
	if !ok {
		return
	}
	var in decideApprovalInput
	_ = json.NewDecoder(r.Body).Decode(&in)
	a, ok := h.approver(r, tid, in)
	if !ok {
		// 403, never 401: a wrong approver PIN must not sign the cashier out (see StepUp).
		jsonError(w, "approval credentials are not valid", http.StatusForbidden)
		return
	}
	var row *ent.ApprovalRequest
	var err error
	if approve {
		row, err = h.svc.Approve(r.Context(), tid, id, a)
	} else {
		row, err = h.svc.Decline(r.Context(), tid, id, a, in.Reason)
	}
	if err != nil {
		h.writeErr(w, err)
		return
	}
	respondJSON(w, http.StatusOK, h.view(r, row))
}

// Cancel handles POST /{tenant}/pos/approval-requests/{id}/cancel (the requester withdraws it).
func (h *ApprovalRequestHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	tid, id, ok := h.ids(w, r)
	if !ok {
		return
	}
	userID, _ := callerID(r)
	row, err := h.svc.Cancel(r.Context(), tid, id, userID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	respondJSON(w, http.StatusOK, h.view(r, row))
}

// CheckLimit handles GET /{tenant}/pos/cashier-limits/check?action=&amount=&percent=&device_id=
// so the till can raise a request before it tries the action.
func (h *ApprovalRequestHandler) CheckLimit(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	amount := parseFloatParam(q.Get("amount"))
	percent := parseFloatParam(q.Get("percent"))
	limits := h.svc.Limits(r.Context(), tid)
	over, why := limits.Exceeds(firstNonEmpty(q.Get("outlet_id"), r.Header.Get("X-Outlet-ID")), q.Get("device_id"), q.Get("action"), amount, percent)
	resp := map[string]any{"enabled": limits.Enabled, "approval_required": over, "limit": why}
	if over {
		levels, perLevel, critical := h.svc.Ladder(r.Context(), tid).Route(q.Get("action"), amount)
		resp["levels"], resp["approvals_per_level"], resp["critical"] = levels, perLevel, critical
	}
	respondJSON(w, http.StatusOK, resp)
}

func (h *ApprovalRequestHandler) ids(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return uuid.Nil, uuid.Nil, false
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return uuid.Nil, uuid.Nil, false
	}
	return tid, id, true
}

func (h *ApprovalRequestHandler) writeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, approvals.ErrNotFound):
		jsonError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, approvals.ErrNotAllowed), errors.Is(err, approvals.ErrOwnRequest):
		jsonError(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, approvals.ErrNotPending), errors.Is(err, approvals.ErrAlreadyVoted):
		jsonError(w, err.Error(), http.StatusConflict)
	default:
		jsonError(w, err.Error(), http.StatusBadRequest)
	}
}

// view adds level labels and whether the caller can decide the request now.
func (h *ApprovalRequestHandler) view(r *http.Request, row *ent.ApprovalRequest) map[string]any {
	ladder := h.svc.Ladder(r.Context(), row.TenantID)
	labels := make([]string, 0, len(row.Levels))
	for _, l := range row.Levels {
		labels = append(labels, ladder.LevelLabel(l))
	}
	current := ""
	if row.CurrentLevel < len(row.Levels) {
		current = ladder.LevelLabel(row.Levels[row.CurrentLevel])
	}
	userID, _ := callerID(r)
	return map[string]any{
		"id": row.ID, "action": row.Action, "amount": row.Amount, "currency": row.Currency,
		"outlet_id": row.OutletID, "device_id": row.DeviceID, "reason": row.Reason,
		"entity_type": row.EntityType, "entity_id": row.EntityID, "context": row.Context,
		"requested_by": row.RequestedBy, "requested_by_name": row.RequestedByName,
		"levels": row.Levels, "level_labels": labels, "current_level": row.CurrentLevel,
		"current_level_label": current, "approvals_per_level": row.ApprovalsPerLevel,
		"approvals": row.Approvals, "status": row.Status, "critical": row.Critical,
		"decline_reason": row.DeclineReason, "expires_at": row.ExpiresAt, "created_at": row.CreatedAt,
		"can_decide": row.Status == "pending" && row.RequestedBy != userID && approvals.CanAct(ladder, row, callerRoles(r)),
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// consumeLimitApproval checks a cashier limit for an action and, when it is exceeded, consumes the
// approved request the till sent. It returns ok=false with the response already written (422
// approval_required with the ladder route) when no valid approved request covers the action.
// Tenants without limits enabled always pass, so existing behaviour is unchanged.
func consumeLimitApproval(w http.ResponseWriter, r *http.Request, svc *approvals.Service, tid uuid.UUID,
	outletID, deviceID, action string, amount, percent float64, requestID string) (approver uuid.UUID, gated bool, ok bool) {
	if svc == nil {
		return uuid.Nil, false, true
	}
	limits := svc.Limits(r.Context(), tid)
	over, why := limits.Exceeds(outletID, deviceID, action, amount, percent)
	if !over {
		return uuid.Nil, false, true
	}
	// The till may send the approved request in the body field or, from its shared request layer,
	// in the X-Approval-Request-ID header. Consume checks the action and amount either way.
	if strings.TrimSpace(requestID) == "" {
		requestID = r.Header.Get("X-Approval-Request-ID")
	}
	if id, err := uuid.Parse(strings.TrimSpace(requestID)); err == nil {
		by, _ := callerID(r)
		if who, consumed := svc.Consume(r.Context(), tid, id, by, action, amount); consumed {
			return who, true, true
		}
	}
	levels, perLevel, critical := svc.Ladder(r.Context(), tid).Route(action, amount)
	respondJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":                  "approval required: " + why,
		"approval_required":      true,
		"action":                 action,
		"limit_approval":         true,
		"limit":                  why,
		"amount":                 amount,
		"percent":                percent,
		"outlet_id":              outletID,
		"device_id":              deviceID,
		"levels":                 levels,
		"approvals_per_level":    perLevel,
		"critical":               critical,
		"approval_request_field": "approval_request_id",
	})
	return uuid.Nil, true, false
}

func parseFloatParam(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

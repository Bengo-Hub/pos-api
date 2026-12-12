package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	entstaff "github.com/bengobox/pos-service/internal/ent/staffmember"
	entstaffoutlet "github.com/bengobox/pos-service/internal/ent/staffoutlet"
)

// overrideRoles are the POS roles permitted to approve sensitive actions
// (voids, discounts, price overrides, large refunds, post-send line removals).
var overrideRoles = map[string]bool{
	"admin": true, "manager": true, "pos_admin": true, "store_manager": true,
	"owner": true, "super_admin": true, "superuser": true,
}

// witnessEligibleActions maps an action to the additional (non-manager) roles allowed to
// issue a step-up token for it. Kept separate from overrideRoles so letting a staff role
// witness one action doesn't also hand it manager-level void/discount/price-override powers
// across the rest of the POS. No action has an extra witness role today.
var witnessEligibleActions = map[string]map[string]bool{}

// canApproveAction reports whether role may complete a step-up for action — the general
// overrideRoles set, plus any action-specific witness role.
func canApproveAction(role, action string) bool {
	// An approval-ladder request (C32) is open to any active staff member's PIN or card; the
	// ladder then checks that their role approves at the request's current level.
	if action == approvalRequestAction {
		return true
	}
	if overrideRoles[role] {
		return true
	}
	return witnessEligibleActions[action][role]
}

// approvalClaims is the short-lived, single-action token issued after a manager
// PIN step-up and consumed by the sensitive-action handler.
type approvalClaims struct {
	Action        string `json:"action"`
	ApproverUser  string `json:"approver_user_id"`
	ApproverStaff string `json:"approver_staff_id"`
	OutletID      string `json:"outlet_id"`
	jwt.RegisteredClaims
}

// issueApprovalToken signs a ~2-minute HS256 token authorizing a single action.
func issueApprovalToken(action string, approverUserID, approverStaffID, outletID uuid.UUID, secret []byte) (string, error) {
	now := time.Now()
	claims := approvalClaims{
		Action:        action,
		ApproverUser:  approverUserID.String(),
		ApproverStaff: approverStaffID.String(),
		OutletID:      outletID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "pos-stepup",
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(2 * time.Minute)),
			ID:        uuid.New().String(),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

// verifyApprovalToken validates an approval token for the given action and
// returns the approver's user id. ok is false when the token is missing,
// invalid, expired, or issued for a different action.
func verifyApprovalToken(tokenStr, action string, secret []byte) (approverUserID uuid.UUID, ok bool) {
	if tokenStr == "" {
		return uuid.Nil, false
	}
	claims := &approvalClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return secret, nil
	})
	if err != nil || !token.Valid || claims.Action != action {
		return uuid.Nil, false
	}
	id, parseErr := uuid.Parse(claims.ApproverUser)
	if parseErr != nil {
		return uuid.Nil, false
	}
	return id, true
}

type stepUpInput struct {
	Action   string `json:"action"`
	PIN      string `json:"pin"`
	OutletID string `json:"outlet_id"`
}

// StepUp handles POST /{tenantID}/pos/auth/pin/step-up.
// A manager re-enters their PIN to authorize a single sensitive action; the
// response carries a short-lived approval_token the action handler consumes.
func (h *PINAuthHandler) StepUp(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var input stepUpInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.PIN == "" || input.OutletID == "" || input.Action == "" {
		jsonError(w, "action, pin and outlet_id are required", http.StatusBadRequest)
		return
	}
	outletID, err := uuid.Parse(input.OutletID)
	if err != nil {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}

	// Outlet-scoped staff can only approve at their own outlet(s), but admin/manager-tier staff
	// (adminLevelStaffRoles, staff.go) can step up at ANY outlet in the tenant — mirroring
	// IdentifyByPIN's login rule below. Without this OR, an admin/manager whose only StaffOutlet
	// row is HQ (a common setup: they're never explicitly assigned to every branch) is invisible
	// to this scan at any non-HQ outlet, so their PIN — which logs them in everywhere — is
	// rejected as "invalid credentials" on every step-up approval except at HQ.
	candidates, scanErr := h.client.StaffMember.Query().
		Where(
			entstaff.TenantID(tid),
			entstaff.IsActive(true),
			entstaff.PinHashNotNil(),
			entstaff.Or(
				entstaff.HasOutletsWith(entstaffoutlet.OutletID(outletID)),
				entstaff.RoleIn(adminLevelStaffRoles...),
			),
		).
		All(r.Context())
	if scanErr != nil {
		h.log.Error("step-up: db error", zap.Error(scanErr))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	var member *ent.StaffMember
	for _, c := range candidates {
		if c.PinHash != nil && bcrypt.CompareHashAndPassword([]byte(*c.PinHash), []byte(input.PIN)) == nil {
			member = c
			break
		}
	}
	if member == nil {
		// 403, not 401: this PIN belongs to the step-up APPROVAL attempt, not the calling
		// cashier's own session. A 401 here gets caught by the frontend's global axios
		// interceptor as "the session's bearer token is invalid" — triggering a silent token
		// refresh and, if that refresh fails (e.g. a rotating refresh token already consumed by
		// a concurrent request), a full forced logout of the cashier mid-sale. A wrong manager
		// PIN on an out-of-stock/void/discount override is an everyday business rejection, not
		// a session-auth failure, and must never be able to nuke the terminal session.
		jsonError(w, "invalid credentials", http.StatusForbidden)
		return
	}
	if !canApproveAction(member.Role, input.Action) {
		jsonError(w, "this PIN is not authorized to approve", http.StatusForbidden)
		return
	}

	token, err := issueApprovalToken(input.Action, member.UserID, member.ID, outletID, h.jwtSecret)
	if err != nil {
		h.log.Error("step-up: token issue failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	if h.auditSvc != nil {
		oid := outletID
		staffID := member.ID
		h.auditSvc.Record(r.Context(), audit.Entry{
			TenantID:     tid,
			OutletID:     &oid,
			ActorUserID:  member.UserID,
			ActorStaffID: &staffID,
			ApproverID:   &member.UserID,
			Action:       "auth.step_up",
			EntityType:   "approval",
			EntityID:     input.Action,
			Reason:       "manager approval for " + input.Action,
		})
	}

	jsonOK(w, map[string]any{
		"approval_token": token,
		"approver_name":  member.Name,
		"expires_in":     120,
	})
}

// cardClaims is embedded in a long-lived signed "manager card" token. The token
// is encoded into a QR on a printed staff card; scanning it authorizes a
// step-up without typing the PIN (anti-shoulder-surfing). The PIN is never
// placed on the card — only this signed staff reference.
type cardClaims struct {
	StaffUser string `json:"staff_user_id"`
	Purpose   string `json:"purpose"`
	jwt.RegisteredClaims
}

func issueCardToken(staffUserID, tenantID uuid.UUID, secret []byte) (string, error) {
	now := time.Now()
	claims := cardClaims{
		StaffUser: staffUserID.String(),
		Purpose:   "manager-card",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "pos-card",
			Subject:   tenantID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(365 * 24 * time.Hour)),
			ID:        uuid.New().String(),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

// verifyCardToken accepts a card only for the tenant it was minted on (Subject) and only from the
// card issuer. Without the tenant check a card minted in a tenant someone administers, for a
// person who is also a manager elsewhere, approved voids and refunds in that other tenant.
func verifyCardToken(tokenStr string, tenantID uuid.UUID, secret []byte) (staffUserID uuid.UUID, ok bool) {
	if tokenStr == "" || tenantID == uuid.Nil {
		return uuid.Nil, false
	}
	claims := &cardClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return secret, nil
	})
	if err != nil || !token.Valid || claims.Purpose != "manager-card" ||
		claims.Issuer != "pos-card" || claims.Subject != tenantID.String() {
		return uuid.Nil, false
	}
	id, parseErr := uuid.Parse(claims.StaffUser)
	if parseErr != nil {
		return uuid.Nil, false
	}
	return id, true
}

// IssueStaffCardToken handles POST /{tenantID}/pos/staff/{userID}/card-token.
// Admin/manager only — mints the signed token embedded in a staff member's
// printable QR card.
func (h *PINAuthHandler) IssueStaffCardToken(w http.ResponseWriter, r *http.Request) {
	if !adminOverrideRoles[requesterRole(r)] {
		if claims, ok := authclient.ClaimsFromContext(r.Context()); !ok || claims == nil || (!claims.IsPlatformOwner && !hasOverrideRole(claims.Roles)) {
			jsonError(w, "insufficient permissions", http.StatusForbidden)
			return
		}
	}
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	staffUserID, err := uuid.Parse(chi.URLParam(r, "userID"))
	if err != nil {
		jsonError(w, "invalid user id", http.StatusBadRequest)
		return
	}
	member, err := h.client.StaffMember.Query().
		Where(entstaff.TenantID(tid), entstaff.UserID(staffUserID)).
		Only(r.Context())
	if err != nil {
		jsonError(w, "staff member not found", http.StatusNotFound)
		return
	}
	token, err := issueCardToken(staffUserID, tid, h.jwtSecret)
	if err != nil {
		h.log.Error("issue card token failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{
		"card_token":  token,
		"staff_name":  member.Name,
		"staff_role":  member.Role,
		"can_approve": overrideRoles[member.Role],
	})
}

type stepUpCardInput struct {
	Action    string `json:"action"`
	CardToken string `json:"card_token"`
	OutletID  string `json:"outlet_id"`
}

// StepUpByCard handles POST /{tenantID}/pos/auth/pin/step-up-card.
// Authorizes a single sensitive action by scanning a manager's QR staff card
// instead of typing a PIN.
func (h *PINAuthHandler) StepUpByCard(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var input stepUpCardInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Action == "" || input.CardToken == "" || input.OutletID == "" {
		jsonError(w, "action, card_token and outlet_id are required", http.StatusBadRequest)
		return
	}
	outletID, err := uuid.Parse(input.OutletID)
	if err != nil {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}
	staffUserID, ok := verifyCardToken(input.CardToken, tid, h.jwtSecret)
	if !ok {
		// 403, not 401 — same reasoning as StepUp above: this is a rejection of the SCANNED
		// CARD, not of the calling cashier's own session, and must not risk a forced logout.
		jsonError(w, "invalid or expired card", http.StatusForbidden)
		return
	}
	// Same outlet-scoped-OR-admin-level-role rule as StepUp above — an admin/manager's card must
	// work at any outlet in the tenant, not just the outlet(s) their StaffOutlet rows list.
	member, err := h.client.StaffMember.Query().
		Where(
			entstaff.TenantID(tid),
			entstaff.UserID(staffUserID),
			entstaff.IsActive(true),
			entstaff.Or(
				entstaff.HasOutletsWith(entstaffoutlet.OutletID(outletID)),
				entstaff.RoleIn(adminLevelStaffRoles...),
			),
		).
		Only(r.Context())
	if err != nil {
		jsonError(w, "card not authorized for this outlet", http.StatusForbidden)
		return
	}
	if !canApproveAction(member.Role, input.Action) {
		jsonError(w, "this card is not authorized to approve", http.StatusForbidden)
		return
	}
	token, err := issueApprovalToken(input.Action, member.UserID, member.ID, outletID, h.jwtSecret)
	if err != nil {
		h.log.Error("step-up-card: token issue failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.auditSvc != nil {
		oid := outletID
		staffID := member.ID
		h.auditSvc.Record(r.Context(), audit.Entry{
			TenantID:     tid,
			OutletID:     &oid,
			ActorUserID:  member.UserID,
			ActorStaffID: &staffID,
			ApproverID:   &member.UserID,
			Action:       "auth.step_up_card",
			EntityType:   "approval",
			EntityID:     input.Action,
			Reason:       "manager card approval for " + input.Action,
		})
	}
	jsonOK(w, map[string]any{"approval_token": token, "approver_name": member.Name, "expires_in": 120})
}

// hasOverrideRole reports whether any of the roles is an admin/manager override role.
func hasOverrideRole(roles []string) bool {
	for _, role := range roles {
		if adminOverrideRoles[role] {
			return true
		}
	}
	return false
}

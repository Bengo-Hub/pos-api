package handlers

import (
	"net/http"

	"github.com/google/uuid"

	authclient "github.com/Bengo-Hub/shared-auth-client"

	"github.com/bengobox/pos-service/internal/ent"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
)

// lineApproval is a manager's proof for taking an item off a sent order. Any one of the three will
// do; a manager signed in at the till needs none.
type lineApproval struct {
	ApprovalToken string `json:"approval_token"`
	// VoidCode is the one-time, order-scoped code a manager generated and shared with the cashier
	// (the "manager not around" flow) — an alternative to a live PIN/card step-up, same as VoidOrder.
	VoidCode string `json:"void_code"`
	// ApprovalCode is the generic outlet-scoped manager approval code (same primitive the
	// discount/price-override gates use), tried as a third fallback alongside VoidCode.
	ApprovalCode string `json:"approval_code"`
}

// approveLineRemoval says who takes an item off a sent order and who approved it. A manager, an
// admin or a platform owner needs nobody else; a cashier needs a manager's proof. It writes the
// refusal itself and then returns ok=false. Shared by a line void at the till and an item change on
// an online order, and mirrors VoidOrder's gate.
func (h *POSOrderHandler) approveLineRemoval(w http.ResponseWriter, r *http.Request, order *ent.POSOrder, proof lineApproval) (caller uuid.UUID, approver *uuid.UUID, ok bool) {
	claims, found := authclient.ClaimsFromContext(r.Context())
	if !found || claims.Subject == "" {
		jsonError(w, "unauthenticated", http.StatusUnauthorized)
		return uuid.Nil, nil, false
	}
	caller, _ = uuid.Parse(claims.Subject)

	callerIsManager := outletmw.HasServicePermission(r, h.rbac, "pos.orders.void_self") ||
		overrideRoles[requesterRole(r)] || claims.IsPlatformOwner || hasOverrideRole(claims.Roles)

	accept := func(id uuid.UUID, valid bool, refusal string) bool {
		if !valid {
			jsonError(w, refusal, http.StatusForbidden)
			return false
		}
		approver = &id
		return true
	}
	switch {
	case proof.ApprovalToken != "" && len(h.terminalSecret) > 0:
		id, valid := verifyApprovalToken(proof.ApprovalToken, "order.line_remove", h.terminalSecret)
		if !accept(id, valid, "invalid or expired approval") {
			return caller, nil, false
		}
	case proof.VoidCode != "":
		// A void code covers the whole bill, so it also covers one line of it.
		id, valid := h.redeemVoidCode(r.Context(), order.TenantID, order.ID, proof.VoidCode)
		if !accept(id, valid, "invalid or expired void code") {
			return caller, nil, false
		}
	case proof.ApprovalCode != "":
		id, valid := redeemActionApprovalCode(r.Context(), h.client, h.log, order.TenantID, order.OutletID, "order.line_remove", proof.ApprovalCode)
		if !accept(id, valid, "invalid or expired approval code") {
			return caller, nil, false
		}
	}
	if voidNeedsApproval(callerIsManager, approver) {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":             "manager approval required to remove this line",
			"approval_required": true, "action": "order.line_remove",
		})
		return caller, nil, false
	}
	return caller, approver, true
}

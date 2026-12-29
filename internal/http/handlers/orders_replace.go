package handlers

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
)

// When a payment fails and the cashier changes the cart, the till creates a new order and names
// the unpaid one it made before (replaces_client_reference). Without this the first order stayed
// behind as a second copy of the sale that staff could complete by mistake (22 such drafts on
// alpha-china-market, December 2026).

// replaceRights is what the caller may already do to the earlier order. Replacing grants nothing
// new: a cashier can only replace a draft they could delete, and a bill already sent to the kitchen
// needs the same manager right as VoidOrder.
type replaceRights struct {
	void      bool // may void any order without approval (callerMayVoid)
	deleteAny bool // pos.orders.manage
	deleteOwn bool // pos.orders.delete_own, not hidden by the outlet
}

// callerMayVoid reports whether the caller voids without a manager approval. Shared with VoidOrder.
func (h *POSOrderHandler) callerMayVoid(r *http.Request) bool {
	// pos.orders.void_self is checked first (superuser/JWT/DB-fallback resolution) so a tenant that
	// grants it to a custom role gets the bypass too; the fixed role names stay as a fallback so an
	// existing manager/admin role never regresses.
	if outletmw.HasServicePermission(r, h.rbac, "pos.orders.void_self") || overrideRoles[requesterRole(r)] {
		return true
	}
	claims, ok := authclient.ClaimsFromContext(r.Context())
	return ok && claims != nil && (claims.IsPlatformOwner || hasOverrideRole(claims.Roles))
}

// draftDeleteRights resolves the two draft-delete grants for an outlet: pos.orders.manage deletes
// any draft; otherwise pos.orders.delete_own, unless the outlet hides Delete for cashiers.
func (h *POSOrderHandler) draftDeleteRights(r *http.Request, outletID uuid.UUID) (canDeleteAny, canDeleteOwn bool) {
	canDeleteAny = outletmw.HasServicePermission(r, h.rbac, "pos.orders.manage")
	canDeleteOwn = canDeleteAny || outletmw.HasServicePermission(r, h.rbac, "pos.orders.delete_own")
	if canDeleteOwn && !canDeleteAny && outletHidesDraftButtonForCashier(r.Context(), h.client, outletID, metaKeyHideDraftDeleteForCashier) {
		canDeleteOwn = false
	}
	return canDeleteAny, canDeleteOwn
}

// replaceSkipReason returns why the earlier order must stay as it is, or "" when it can be voided.
func replaceSkipReason(earlier, replacement *ent.POSOrder, hasPayment bool, callerID uuid.UUID, rights replaceRights) string {
	switch {
	case earlier.ID == replacement.ID:
		return "same_order"
	case earlier.OutletID != replacement.OutletID:
		return "other_outlet"
	case earlier.Status != orders.StatusDraft && earlier.Status != orders.StatusOpen && earlier.Status != orders.StatusPendingPayment:
		return "not_open"
	}
	if reason := voidSkipReason(earlier); reason != "" {
		return reason
	}
	if hasPayment {
		return "has_payment"
	}
	if rights.void {
		return ""
	}
	return draftDeleteSkipReason(earlier.Status, earlier.UserID, callerID, rights.deleteAny, rights.deleteOwn)
}

// voidReplacedOrder voids the earlier attempt named by its client_reference as a duplicate of the
// replacement. It returns the reason when the earlier order is left alone. An order with a completed
// payment, or an online payment the customer may still approve, is never voided: that money would
// land on a voided bill.
func (h *POSOrderHandler) voidReplacedOrder(ctx context.Context, tid uuid.UUID, clientRef string, replacement *ent.POSOrder, callerID uuid.UUID, rights replaceRights) (string, error) {
	earlier, err := h.client.POSOrder.Query().
		Where(posorder.TenantID(tid), posorder.ClientReference(clientRef)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return "not_found", nil
	}
	if err != nil {
		return "", fmt.Errorf("load replaced order: %w", err)
	}
	hasPayment, err := h.client.POSPayment.Query().
		Where(pospayment.OrderID(earlier.ID), pospayment.StatusIn(payments.StatusPending, payments.StatusCompleted)).
		Exist(ctx)
	if err != nil {
		return "", fmt.Errorf("check replaced order payments: %w", err)
	}
	if reason := replaceSkipReason(earlier, replacement, hasPayment, callerID, rights); reason != "" {
		return reason, nil
	}
	if _, err := h.applyVoid(ctx, tid, earlier, callerID, nil,
		"Cart changed before payment, replaced by "+replacement.OrderNumber,
		voidOptions{ReasonCode: "duplicate", DuplicateOf: replacement.OrderNumber}); err != nil {
		return "", fmt.Errorf("void replaced order: %w", err)
	}
	return "", nil
}

// replaceEarlierAttempt runs voidReplacedOrder for a create request. The new sale stands whatever
// happens here, so a failure is only logged.
func (h *POSOrderHandler) replaceEarlierAttempt(r *http.Request, tid uuid.UUID, clientRef string, replacement *ent.POSOrder, callerID uuid.UUID) {
	rights := replaceRights{void: h.callerMayVoid(r)}
	rights.deleteAny, rights.deleteOwn = h.draftDeleteRights(r, replacement.OutletID)
	skip, err := h.voidReplacedOrder(r.Context(), tid, clientRef, replacement, callerID, rights)
	if err != nil {
		h.log.Warn("replace earlier attempt failed", zap.Stringer("order_id", replacement.ID), zap.Error(err))
		return
	}
	if skip != "" {
		h.log.Info("earlier attempt kept", zap.Stringer("order_id", replacement.ID),
			zap.String("client_reference", clientRef), zap.String("reason", skip))
	}
}

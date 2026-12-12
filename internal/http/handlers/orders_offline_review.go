package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
)

// offlineReviewMetaKey holds the review block on an order accepted with a failed late check.
const offlineReviewMetaKey = "offline_review"

// offlineReviewFlag is one late check an offline replay failed (C13 item 4).
type offlineReviewFlag struct {
	Check  string `json:"check"`
	Reason string `json:"reason"`
}

// isOfflineReplay reports whether a create-order request is the sync queue replaying a sale
// that was rung up offline (it carries its device time and its idempotency anchor).
func isOfflineReplay(in createOrderInput) bool {
	return in.OfflineCreatedAt != nil && strings.TrimSpace(in.ClientReference) != ""
}

// rejectOrFlag handles a failed approval gate. Online it writes the usual approval_required 422
// and returns false (stop). For an offline replay it records a review flag and returns true, so
// the sale is kept as rung up and a manager resolves it from the review queue.
func rejectOrFlag(w http.ResponseWriter, offline bool, flags *[]offlineReviewFlag, action, msg string) bool {
	if offline {
		*flags = append(*flags, offlineReviewFlag{Check: action, Reason: msg})
		return true
	}
	respondJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error": msg, "approval_required": true, "action": action,
	})
	return false
}

// withOfflineReview returns a copy of meta carrying a pending review block for flags.
func withOfflineReview(meta map[string]any, flags []offlineReviewFlag) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	list := make([]any, 0, len(flags))
	for _, f := range flags {
		list = append(list, map[string]any{"check": f.Check, "reason": f.Reason})
	}
	out[offlineReviewMetaKey] = map[string]any{
		"status":     "pending",
		"flags":      list,
		"flagged_at": time.Now().UTC().Format(time.RFC3339),
	}
	return out
}

// flagExistingOrder adds a review flag to an order that already exists, keeping any flags it
// carries. Used for checks that run after the order synced, such as a credit sale sold offline
// against the customer's cached limit (C13 item 8). A resolved review is reopened.
func flagExistingOrder(r *http.Request, client *ent.Client, tid, orderID uuid.UUID, flag offlineReviewFlag) error {
	o, err := client.POSOrder.Query().Where(posorder.ID(orderID), posorder.TenantID(tid)).Only(r.Context())
	if err != nil {
		return err
	}
	flags := []offlineReviewFlag{}
	if rv, ok := o.Metadata[offlineReviewMetaKey].(map[string]any); ok && rv["status"] == "pending" {
		if list, ok := rv["flags"].([]any); ok {
			for _, it := range list {
				if m, ok := it.(map[string]any); ok {
					c, _ := m["check"].(string)
					why, _ := m["reason"].(string)
					if c == flag.Check {
						continue
					}
					flags = append(flags, offlineReviewFlag{Check: c, Reason: why})
				}
			}
		}
	}
	flags = append(flags, flag)
	return client.POSOrder.UpdateOneID(o.ID).SetMetadata(withOfflineReview(o.Metadata, flags)).Exec(r.Context())
}

// ListOfflineReview handles GET /{tenant}/pos/orders/offline-review: offline sales still waiting
// for a manager's review, newest first.
func (h *POSOrderHandler) ListOfflineReview(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(httpware.GetTenantID(r.Context()))
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	rows, err := h.client.POSOrder.Query().
		Where(posorder.TenantID(tid), func(s *entsql.Selector) {
			s.Where(sqljson.ValueEQ(posorder.FieldMetadata, "pending", sqljson.Path(offlineReviewMetaKey, "status")))
		}).
		Order(ent.Desc(posorder.FieldCreatedAt)).
		Limit(200).
		All(r.Context())
	if err != nil {
		h.log.Error("list offline review failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, o := range rows {
		out = append(out, map[string]any{
			"id":                 o.ID,
			"order_number":       o.OrderNumber,
			"outlet_id":          o.OutletID,
			"total_amount":       o.TotalAmount,
			"currency":           o.Currency,
			"created_at":         o.CreatedAt,
			"offline_created_at": o.OfflineCreatedAt,
			"review":             o.Metadata[offlineReviewMetaKey],
			"offline":            o.Metadata[offlineMetaKey],
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": out})
}

type resolveOfflineReviewInput struct {
	// accepted: the sale stands as rung up. voided: the manager voided it through the normal
	// void flow and is closing the review.
	Resolution string `json:"resolution"`
	Note       string `json:"note"`
}

// ResolveOfflineReview handles POST /{tenant}/pos/orders/{orderID}/offline-review/resolve. The
// manager's decision is written onto the order and to the audit log with before and after.
func (h *POSOrderHandler) ResolveOfflineReview(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(httpware.GetTenantID(r.Context()))
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}
	var in resolveOfflineReviewInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if in.Resolution != "accepted" && in.Resolution != "voided" {
		jsonError(w, "resolution must be accepted or voided", http.StatusBadRequest)
		return
	}
	if in.Note == "" {
		jsonError(w, "a note is required", http.StatusBadRequest)
		return
	}
	order, err := h.client.POSOrder.Query().Where(posorder.ID(orderID), posorder.TenantID(tid)).Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			jsonError(w, "order not found", http.StatusNotFound)
			return
		}
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	review, _ := order.Metadata[offlineReviewMetaKey].(map[string]any)
	if review == nil || review["status"] != "pending" {
		jsonError(w, "this sale has no pending offline review", http.StatusConflict)
		return
	}
	var actor uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil {
		actor, _ = uuid.Parse(claims.Subject)
	}
	before := map[string]any{}
	for k, v := range review {
		before[k] = v
	}
	after := map[string]any{}
	for k, v := range review {
		after[k] = v
	}
	after["status"] = in.Resolution
	after["note"] = in.Note
	after["resolved_by"] = actor.String()
	after["resolved_at"] = time.Now().UTC().Format(time.RFC3339)

	meta := make(map[string]any, len(order.Metadata))
	for k, v := range order.Metadata {
		meta[k] = v
	}
	meta[offlineReviewMetaKey] = after
	if _, err := h.client.POSOrder.UpdateOneID(order.ID).SetMetadata(meta).Save(r.Context()); err != nil {
		h.log.Error("resolve offline review failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.auditSvc != nil {
		oid := order.OutletID
		h.auditSvc.Record(r.Context(), audit.Entry{
			TenantID: tid, OutletID: &oid, ActorUserID: actor,
			Action: "order.offline_review_resolved", EntityType: "pos_order", EntityID: order.ID.String(),
			Reason: in.Note, Before: before, After: after,
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"id": order.ID, "review": after})
}

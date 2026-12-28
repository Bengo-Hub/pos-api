package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/modules/orderchannel"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/platform/ordering"
)

// SetOrderingClient wires the ordering S2S client used to change the items of online orders.
func (h *POSOrderHandler) SetOrderingClient(c *ordering.Client) { h.orderingClient = c }

// changeOnlineItemsInput is the body of an item change on an online order.
type changeOnlineItemsInput struct {
	Remove []struct {
		LineID   uuid.UUID `json:"line_id"`  // the bill line
		Quantity float64   `json:"quantity"` // 0 takes the whole line off
	} `json:"remove"`
	Add []struct {
		SKU       string          `json:"sku"`
		Name      string          `json:"name"`
		Quantity  int             `json:"quantity"`
		Notes     string          `json:"notes"`
		Modifiers json.RawMessage `json:"modifiers"`
	} `json:"add"`
	Settlement    string   `json:"settlement"` // refund or store_credit, when a paid order gets cheaper
	Reason        string   `json:"reason"`
	ExpectedTotal *float64 `json:"expected_total"` // the total shown in the preview
	Preview       bool     `json:"preview"`
	lineApproval
}

// ChangeOnlineItems handles POST /{tenantID}/pos/online-orders/{orderID}/items/change.
// The customer called to swap, drop or add an item after ordering. ordering owns the order and makes
// the change: it reprices, moves the stock hold and refunds the difference, grants store credit or
// opens a balance to collect. The bill and the kitchen here follow at once. Taking an item off
// needs the same manager approval as voiding a line; adding one does not. With preview nothing is
// saved and no approval is asked for.
func (h *POSOrderHandler) ChangeOnlineItems(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order id", http.StatusBadRequest)
		return
	}
	var input changeOnlineItemsInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	input.Reason = strings.TrimSpace(input.Reason)
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if !input.Preview && (input.Reason == "" || key == "") {
		jsonError(w, "a reason and an Idempotency-Key are required", http.StatusBadRequest)
		return
	}
	order, err := h.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tid)).
		WithLines().
		Only(r.Context())
	if err != nil {
		jsonError(w, "order not found", http.StatusNotFound)
		return
	}
	onlineID := orderchannel.OnlineOrderID(order.Metadata)
	if onlineID == "" {
		jsonError(w, "not an online order; change it on the bill instead", http.StatusBadRequest)
		return
	}
	switch order.Status {
	case orders.StatusCompleted, orders.StatusCancelled, orders.StatusVoided, orders.StatusRefunded:
		jsonError(w, "the order is already "+order.Status+"; use a return instead", http.StatusConflict)
		return
	}
	if order.PaidTotal > 0 {
		// The till took money on this bill; ordering does not know about it and could not refund it.
		jsonError(w, "part of this bill was paid at the till; void that payment first, then change the items", http.StatusConflict)
		return
	}
	slug := tenantSlugFromRequest(r)
	if !h.orderingClient.Enabled() || slug == "" {
		jsonError(w, "ordering service not configured", http.StatusServiceUnavailable)
		return
	}
	change, err := input.forOrdering(order.Edges.Lines)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	caller, _ := callerID(r)
	var approver *uuid.UUID
	if !input.Preview {
		if len(change.Remove) > 0 {
			var ok bool
			if caller, approver, ok = h.approveLineRemoval(w, r, order, input.lineApproval); !ok {
				return
			}
		}
		change.ActorName = staffNames(r.Context(), h.client, tid, []uuid.UUID{caller})[caller]
	}

	result, err := h.orderingClient.ChangeItems(r.Context(), slug, onlineID, key, change)
	if err != nil {
		var refused *ordering.Error
		if errors.As(err, &refused) && refused.Status < 500 && refused.Message != "" {
			jsonError(w, refused.Message, refused.Status)
			return
		}
		h.log.Error("online item change failed", zap.String("order_number", order.OrderNumber), zap.Error(err))
		jsonError(w, "the change could not be confirmed; reload the order before trying again", http.StatusBadGateway)
		return
	}
	answer := map[string]any{
		"preview": result.Preview, "change": result.Change, "grand_total": result.GrandTotal, "amount_due": result.AmountDue,
	}
	if input.Preview {
		jsonOK(w, answer)
		return
	}

	// Best effort: the same change also arrives as ordering.order.items_changed.
	if copied, err := orders.ParseOnlineItemsChange(result.Outlet); err != nil {
		h.log.Warn("online item change answer not readable; the event will bring it", zap.Error(err))
	} else if updated, err := h.orderSvc.ApplyOnlineItemsChange(r.Context(), tid, copied); err != nil {
		h.log.Warn("online item change not on the bill yet; the event will bring it", zap.String("order_number", order.OrderNumber), zap.Error(err))
	} else {
		answer["order"] = updated
	}
	if h.auditSvc != nil {
		delta := result.GrandTotal - order.TotalAmount
		h.auditSvc.Record(r.Context(), audit.Entry{
			TenantID:    tid,
			OutletID:    &order.OutletID,
			ActorUserID: caller,
			ApproverID:  approver,
			Action:      "online_order.items_change",
			EntityType:  "pos_order",
			EntityID:    orderID.String(),
			Reason:      input.Reason,
			Amount:      &delta,
			Before:      map[string]any{"total": order.TotalAmount},
			After:       map[string]any{"total": result.GrandTotal, "amount_due": result.AmountDue, "change": result.Change},
		})
	}
	jsonOK(w, answer)
}

// forOrdering names the bill's lines the way ordering knows them.
func (in changeOnlineItemsInput) forOrdering(lines []*ent.POSOrderLine) (ordering.ItemsChange, error) {
	out := ordering.ItemsChange{Settlement: in.Settlement, Reason: in.Reason, ExpectedTotal: in.ExpectedTotal, Preview: in.Preview}
	byID := make(map[uuid.UUID]*ent.POSOrderLine, len(lines))
	for _, l := range lines {
		byID[l.ID] = l
	}
	for _, rm := range in.Remove {
		line := byID[rm.LineID]
		if line == nil {
			return out, errors.New("that item is not on this order")
		}
		active := line.Quantity
		if line.VoidedQty != nil {
			active -= *line.VoidedQty
		}
		qty := rm.Quantity
		if qty == 0 {
			qty = active
		}
		if qty <= 0 || qty > active || qty != math.Trunc(qty) {
			return out, fmt.Errorf("%s: only %g can be taken off", line.Name, active)
		}
		removal := ordering.ItemRemoval{LineID: orders.OnlineLineID(line), Quantity: int(qty)}
		if removal.LineID == "" {
			removal.SKU = line.Sku
		}
		out.Remove = append(out.Remove, removal)
	}
	for _, a := range in.Add {
		if strings.TrimSpace(a.SKU) == "" || a.Quantity <= 0 {
			return out, errors.New("each added item needs its SKU and a quantity")
		}
		item := ordering.ItemAddition{SKU: strings.TrimSpace(a.SKU), Name: a.Name, Quantity: a.Quantity, Modifiers: a.Modifiers}
		if notes := strings.TrimSpace(a.Notes); notes != "" {
			item.Metadata = map[string]any{"notes": notes}
		}
		out.Add = append(out.Add, item)
	}
	if len(out.Remove) == 0 && len(out.Add) == 0 {
		return out, errors.New("choose what to take off or add")
	}
	return out, nil
}

package orders

import (
	"context"
	"maps"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/kdsticket"
	kdsmod "github.com/bengobox/pos-service/internal/modules/kds"
	"github.com/bengobox/pos-service/internal/modules/orderchannel"
)

// TakeLinesOffKDS takes voided units (by order line) off the order's open kitchen tickets, so the
// stations stop preparing them. A ticket with nothing left on it is voided and keeps its last dishes,
// like the tickets of a voided order, so the day view can show and count what was called off. Best
// effort: the bill is already right when this runs.
func (s *Service) TakeLinesOffKDS(ctx context.Context, order *ent.POSOrder, off map[uuid.UUID]float64) {
	tickets, err := s.client.KDSTicket.Query().
		Where(
			kdsticket.TenantID(order.TenantID),
			kdsticket.OrderID(order.ID),
			kdsticket.StatusIn(kdsticket.StatusPending, kdsticket.StatusInProgress, kdsticket.StatusReady),
		).
		All(ctx)
	if err != nil {
		s.log.Warn("kds: tickets of a changed order not loaded", zap.String("order_number", order.OrderNumber), zap.Error(err))
		return
	}
	for _, t := range tickets {
		left, changed := takeOffTicket(t.Items, off)
		if !changed {
			continue
		}
		status := t.Status
		upd := s.client.KDSTicket.UpdateOneID(t.ID)
		if len(left) == 0 {
			status, left = kdsticket.StatusVoided, t.Items
			upd = upd.SetStatus(status).SetCompletedAt(time.Now())
		} else {
			upd = upd.SetItems(left)
		}
		if err := upd.Exec(ctx); err != nil {
			s.log.Warn("kds: ticket of a changed order not updated", zap.String("ticket_id", t.ID.String()), zap.Error(err))
			continue
		}
		if s.kdsHub != nil {
			s.kdsHub.BroadcastToOutlet(order.TenantID, order.OutletID, kdsmod.Message{
				Type: "ticket_updated",
				Payload: map[string]any{
					"ticket_id":    t.ID,
					"order_id":     order.ID,
					"order_number": order.OrderNumber,
					"station_id":   t.StationID,
					"status":       string(status),
					"items":        left,
				},
			})
		}
	}
}

// takeOffTicket returns a ticket's items without the units taken off, and whether anything changed.
func takeOffTicket(items []map[string]any, off map[uuid.UUID]float64) ([]map[string]any, bool) {
	left := make([]map[string]any, 0, len(items))
	changed := false
	for _, item := range items {
		id, err := uuid.Parse(stringField(item, "line_id"))
		qty := off[id]
		if err != nil || qty <= 0 {
			left = append(left, item)
			continue
		}
		changed = true
		rest := numberField(item, "quantity") - qty
		if rest <= 0 {
			continue
		}
		kept := maps.Clone(item)
		kept["quantity"], kept["qty"] = rest, rest
		left = append(left, kept)
	}
	return left, changed
}

// readyIfKitchenDone marks an online order ready when the units just taken off were the last ones
// the kitchen still had to make. Nobody will bump a ticket for them any more.
func (s *Service) readyIfKitchenDone(ctx context.Context, order *ent.POSOrder) {
	if order.Status != StatusOpen {
		return
	}
	tickets, err := s.client.KDSTicket.Query().
		Where(kdsticket.OrderID(order.ID), kdsticket.StatusNEQ(kdsticket.StatusVoided)).
		All(ctx)
	if err != nil || len(tickets) == 0 {
		return // no kitchen display: staff mark the order ready themselves
	}
	served := true
	for _, t := range tickets {
		switch t.Status {
		case kdsticket.StatusPending, kdsticket.StatusInProgress:
			return
		case kdsticket.StatusReady:
			served = false
		}
	}
	if served {
		if err := s.client.POSOrder.UpdateOneID(order.ID).SetStatus(StatusReadyForPickup).Exec(ctx); err != nil {
			s.log.Warn("changed online order not marked ready", zap.String("order_number", order.OrderNumber), zap.Error(err))
			return
		}
		order.Status = StatusReadyForPickup
	}
	if s.publisher != nil {
		_ = s.publisher.PublishKDSOrderReady(ctx, order.TenantID, map[string]any{
			"order_id":          order.ID,
			"order_number":      order.OrderNumber,
			"external_order_id": orderchannel.OnlineOrderID(order.Metadata),
		})
	}
}

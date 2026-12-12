package payments

import (
	"context"
	"encoding/json"

	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// subscribeC2BPaymentRouted settles a credit sale when its paybill account reference arrives
// (C12). Treasury publishes treasury.c2b.payment_routed for a confirmation that matched a
// pos_credit_sale route; the payment stays unreconciled in treasury's inbox until this claims it,
// so a failure here leaves it for a cashier to place by hand, never lost or booked twice.
func (s *TreasurySubscriber) subscribeC2BPaymentRouted(js nats.JetStreamContext) error {
	sharedevents.SubscribeQueueWithRebind(s.log, js, "treasury", "treasury.c2b.payment_routed", "pos-treasury-c2b-payment-routed", func(msg *nats.Msg) {
		defer func() { _ = msg.Ack() }()
		var evt treasuryPaymentEvent
		if err := json.Unmarshal(msg.Data, &evt); err != nil {
			s.log.Error("treasury.c2b.payment_routed: unmarshal", zap.Error(err))
			return
		}
		p, ok := routedPaymentFromEvent(evt)
		if !ok {
			return
		}
		ctx := context.Background()
		if t, err := s.client.Tenant.Get(ctx, p.TenantID); err == nil {
			p.TenantSlug = t.Slug
		}
		if p.TenantSlug == "" {
			p.TenantSlug = p.TenantID.String()
		}
		if s.paymentSvc == nil || s.paymentSvc.treasuryClient == nil {
			return
		}
		if err := s.paymentSvc.SettleRoutedC2BPayment(ctx, p, s.paymentSvc.treasuryClient.ClaimC2BPayment); err != nil {
			s.log.Warn("treasury.c2b.payment_routed: not settled; left in the C2B inbox",
				zap.String("trans_id", p.TransID), zap.Error(err))
		}
	}, nats.Durable("pos-treasury-c2b-payment-routed"), nats.ManualAck())
	return nil
}

// routedPaymentFromEvent reads the event; only pos-api's own pos_credit_sale routes are taken.
func routedPaymentFromEvent(evt treasuryPaymentEvent) (RoutedC2BPayment, bool) {
	str := func(k string) string { v, _ := evt.Payload[k].(string); return v }
	if str("source_service") != C2BRouteSource || str("reference_type") != C2BRouteReferenceType {
		return RoutedC2BPayment{}, false
	}
	tid, err := uuid.Parse(evt.TenantID)
	if err != nil {
		return RoutedC2BPayment{}, false
	}
	orderID, err := uuid.Parse(str("reference_id"))
	if err != nil || str("trans_id") == "" {
		return RoutedC2BPayment{}, false
	}
	return RoutedC2BPayment{
		TenantID: tid, OrderID: orderID, TransID: str("trans_id"),
		Amount: parseEventAmount(evt.Payload["amount"]), TransTime: str("trans_time"),
	}, true
}

package payments

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/orders"
)

// A confirmed online payment must reach the sale. The event used to be acknowledged whatever
// happened, so one that arrived while the database was away left a paid sale unpaid on the till.
func TestConfirmPaymentEvent(t *testing.T) {
	svc, client := newTestPaymentsService(t)
	sub := NewTreasurySubscriber(client, svc, zap.NewNop())
	ctx := context.Background()
	tid := uuid.New()

	sale := func(intent, payStatus string) uuid.UUID {
		o := client.POSOrder.Create().SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
			SetOrderNumber("ORD-" + uuid.NewString()[:8]).SetStatus(orders.StatusDraft).
			SetSubtotal(500).SetTaxTotal(0).SetTotalAmount(500).SaveX(ctx)
		client.POSPayment.Create().SetOrderID(o.ID).SetTenderID(uuid.New()).SetAmount(500).SetCurrency("KES").
			SetStatus(payStatus).SetExternalReference(intent).SetPaymentData(map[string]any{"method": "payhero"}).SaveX(ctx)
		return o.ID
	}
	event := func(intent, source string) []byte {
		b, _ := json.Marshal(map[string]any{"tenant_id": tid.String(), "payload": map[string]any{
			"intent_id": intent, "source_service": source, "amount": "500",
		}})
		return b
	}
	status := func(id uuid.UUID) string { return client.POSOrder.GetX(ctx, id).Status }

	pending := sale("intent-pending", StatusPending)
	if err := sub.confirmPayment(event("intent-pending", "pos")); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if got := status(pending); got != orders.StatusCompleted {
		t.Errorf("paid sale = %s, want completed", got)
	}

	// The first delivery recorded the money and stopped before closing the sale.
	half := sale("intent-half", StatusCompleted)
	if err := sub.confirmPayment(event("intent-half", "pos")); err != nil {
		t.Fatalf("second delivery: %v", err)
	}
	if got := status(half); got != orders.StatusCompleted {
		t.Errorf("sale after the second delivery = %s, want completed", got)
	}

	if err := sub.confirmPayment(event("intent-unknown", "pos")); err == nil {
		t.Error("a till payment that is not recorded yet was dropped, want a retry")
	}
	if err := sub.confirmPayment(event("intent-other", "subscriptions")); err != nil {
		t.Errorf("another service's payment = %v, want it ignored", err)
	}
	if err := sub.confirmPayment([]byte("{")); err != nil {
		t.Errorf("a broken event = %v, want it dropped", err)
	}

	_ = client.Close()
	if err := sub.confirmPayment(event("intent-pending", "pos")); err == nil {
		t.Error("the database is away, want a retry")
	}
}

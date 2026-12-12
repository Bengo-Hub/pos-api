package payments

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

func seedCreditSale(t *testing.T, client *ent.Client, tid uuid.UUID, total float64) *ent.POSOrder {
	t.Helper()
	o, err := client.POSOrder.Create().
		SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber(uuid.NewString()[:8]).SetStatus("completed").SetCurrency("KES").
		SetSubtotal(total).SetTaxTotal(0).SetTotalAmount(total).SetPaidTotal(0).
		SetMetadata(map[string]any{"on_account": true}).Save(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// C12: a paybill payment carrying the sale's reference claims the inbox row and settles the
// credit sale for the amount M-Pesa received.
func TestSettleRoutedC2BPayment_ClaimsThenSettles(t *testing.T) {
	svc, client := newTestPaymentsService(t)
	ctx := context.Background()
	tid := uuid.New()
	order := seedCreditSale(t, client, tid, 1500)

	claims := 0
	claim := func(_ context.Context, _, transID, posOrderID string) (json.RawMessage, error) {
		claims++
		if transID != "TX123" || posOrderID != order.ID.String() {
			t.Fatalf("claimed %s for %s", transID, posOrderID)
		}
		return json.RawMessage(`{"amount":"1000.00"}`), nil
	}
	// SQLite has no SELECT ... FOR UPDATE, so the settle-credit step is captured here; its own
	// behaviour is covered where it is defined.
	var settled []SettleCreditRequest
	svc.settleRoutedOverride = func(_ context.Context, req SettleCreditRequest) (*SettleCreditResult, error) {
		settled = append(settled, req)
		return &SettleCreditResult{}, nil
	}
	err := svc.SettleRoutedC2BPayment(ctx, RoutedC2BPayment{
		TenantID: tid, TenantSlug: "demo", OrderID: order.ID, TransID: "TX123", Amount: 9999, TransTime: "20261208101500",
	}, claim)
	if err != nil {
		t.Fatal(err)
	}
	if claims != 1 || len(settled) != 1 {
		t.Fatalf("claim calls %d, settle calls %d", claims, len(settled))
	}
	got := settled[0]
	if got.Amount != 1000 || got.TenderMethod != "mpesa" || got.ExternalRef != "TX123" || got.OrderID != order.ID || got.OccurredAt == nil {
		t.Fatalf("settle request: %+v (want the claimed 1000 by mpesa, TX123, with the M-Pesa time)", got)
	}

	// Fully paid sale: nothing is claimed.
	paid := seedCreditSale(t, client, tid, 500)
	_, _ = client.POSPayment.Create().SetOrderID(paid.ID).SetTenderID(uuid.New()).SetAmount(500).
		SetCurrency("KES").SetStatus(StatusCompleted).SetPaymentData(map[string]any{"method": "cash"}).Save(ctx)
	if err := svc.SettleRoutedC2BPayment(ctx, RoutedC2BPayment{TenantID: tid, OrderID: paid.ID, TransID: "TX9"}, claim); err != nil {
		t.Fatal(err)
	}
	if claims != 1 {
		t.Fatal("a settled sale must not claim the payment")
	}
}

func TestRoutedPaymentFromEvent_OnlyOwnRoutes(t *testing.T) {
	tid, oid := uuid.New(), uuid.New()
	evt := treasuryPaymentEvent{TenantID: tid.String(), Payload: map[string]any{
		"source_service": "pos-api", "reference_type": "pos_credit_sale",
		"reference_id": oid.String(), "trans_id": "TX1", "amount": "250.00",
	}}
	p, ok := routedPaymentFromEvent(evt)
	if !ok || p.OrderID != oid || p.Amount != 250 {
		t.Fatalf("parse: %+v %v", p, ok)
	}
	evt.Payload["source_service"] = "maskani-api"
	if _, ok := routedPaymentFromEvent(evt); ok {
		t.Fatal("another service's route must be ignored")
	}
}

func TestPaybillAccountRef_OffByDefault(t *testing.T) {
	svc, client := newTestPaymentsService(t)
	ctx := context.Background()
	tid := uuid.New()
	order := seedCreditSale(t, client, tid, 100)
	if _, _, on := svc.paybillAccountRef(ctx, order); on {
		t.Fatal("must be off until the tenant enables it")
	}
	_ = tenantconfig.Customise(ctx, client, tid, tenantconfig.KeyC2BAccountRef, json.RawMessage(`{"enabled":true,"format":"INV{order_number}"}`))
	ref, _, on := svc.paybillAccountRef(ctx, order)
	if !on || ref != "INV"+strings.ToUpper(order.OrderNumber) {
		t.Fatalf("got %q %v", ref, on)
	}
}

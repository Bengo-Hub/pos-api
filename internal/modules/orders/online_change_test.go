package orders

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/kdsstation"
	"github.com/bengobox/pos-service/internal/ent/kdsticket"
	"github.com/bengobox/pos-service/internal/ent/posorderline"
	"github.com/bengobox/pos-service/internal/modules/orderchannel"
	"github.com/bengobox/pos-service/internal/platform/ordering"
)

const (
	pizzaLine = "11111111-1111-1111-1111-111111111111"
	juiceLine = "22222222-2222-2222-2222-222222222222"
	pastaLine = "33333333-3333-3333-3333-333333333333"
)

// onlineChangeRig is a hospitality outlet with a kitchen and a bar, holding one prepaid pickup order
// for 1 pizza (800) and 3 juices (200 each): 1,400 paid.
type onlineChangeRig struct {
	client   *ent.Client
	svc      *Service
	tenant   uuid.UUID
	onlineID string
	kitchen  uuid.UUID
	bar      uuid.UUID
}

func newOnlineChangeRig(t *testing.T) onlineChangeRig {
	t.Helper()
	ctx := context.Background()
	client := newFiscalizationTestClient(t)
	rig := onlineChangeRig{client: client, tenant: uuid.New(), onlineID: uuid.NewString(),
		svc: NewService(client, Config{DefaultCurrency: "KES"}, zap.NewNop())}
	if _, err := client.Tenant.Create().SetID(rig.tenant).SetName("Demo").SetSlug("demo").Save(ctx); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	outlet, err := client.Outlet.Create().SetTenantID(rig.tenant).SetTenantSlug("demo").SetCode("CAFE").SetName("Demo Cafe").SetUseCase("hospitality").Save(ctx)
	if err != nil {
		t.Fatalf("seed outlet: %v", err)
	}
	if _, err := client.OutletSetting.Create().SetOutletID(outlet.ID).SetEnableKds(true).Save(ctx); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	station := func(name, kind, category string) uuid.UUID {
		st, err := client.KDSStation.Create().SetTenantID(rig.tenant).SetOutletID(outlet.ID).SetName(name).
			SetStationType(kdsstation.StationType(kind)).SetCategoryFilter([]string{category}).Save(ctx)
		if err != nil {
			t.Fatalf("seed station %s: %v", name, err)
		}
		return st.ID
	}
	rig.kitchen, rig.bar = station("Kitchen", "kitchen", "Mains"), station("Bar", "bar", "Drinks")

	consumer := NewConfirmedOrderConsumer(client, rig.svc, zap.NewNop())
	err = consumer.handleOrderConfirmed(ctx, &ConfirmedOrderEvent{TenantID: rig.tenant.String(), Data: map[string]interface{}{
		"order_id": rig.onlineID, "order_number": "000042", "tenant_id": rig.tenant.String(), "outlet_id": outlet.ID.String(),
		"fulfillment_type": "pickup", "payment_status": "paid", "payment_method": "mpesa", "currency": "KES", "grand_total": 1400.0,
		"items": []map[string]any{
			{"line_id": pizzaLine, "sku": "PIZZA", "name": "Pizza", "category": "Mains", "quantity": 1, "unit_price": 800, "total_price": 800},
			{"line_id": juiceLine, "sku": "JUICE", "name": "Juice", "category": "Drinks", "quantity": 3, "unit_price": 200, "total_price": 600},
		},
	}})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	return rig
}

func (rig onlineChangeRig) order(t *testing.T) *ent.POSOrder {
	t.Helper()
	o, err := rig.client.POSOrder.Query().WithLines().Only(context.Background())
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	return o
}

// open returns the quantity of each item on a station's open tickets.
func (rig onlineChangeRig) open(t *testing.T, station uuid.UUID) map[string]float64 {
	t.Helper()
	tickets, err := rig.client.KDSTicket.Query().
		Where(kdsticket.StationID(station), kdsticket.StatusIn(kdsticket.StatusPending, kdsticket.StatusInProgress, kdsticket.StatusReady)).
		All(context.Background())
	if err != nil {
		t.Fatalf("load tickets: %v", err)
	}
	out := map[string]float64{}
	for _, tk := range tickets {
		for _, item := range tk.Items {
			out[stringField(item, "sku")] += numberField(item, "quantity")
		}
	}
	return out
}

// swapPizzaForPasta: pizza off, pasta (1,000) on, one juice less. 1,400 paid, now 1,400.
func swapPizzaForPasta(onlineID string) OnlineItemsChange {
	return OnlineItemsChange{
		OrderID: onlineID, ItemsRevision: 1, Reason: "customer called", PaymentStatus: "paid",
		Items: []confirmedItemData{
			{LineID: juiceLine, SKU: "JUICE", Name: "Juice", Category: "Drinks", Quantity: 2, UnitPrice: 200, TotalPrice: 400},
			{LineID: pastaLine, SKU: "PASTA", Name: "Pasta", Category: "Mains", Quantity: 1, UnitPrice: 1000, TotalPrice: 1000},
		},
		GrandTotal: 1400, AmountPaid: 1400, AsOf: time.Now(),
	}
}

// receivedEvents records what the till announces; fail makes the first announcement fail.
type receivedEvents struct {
	fail bool
	sent []map[string]any
}

func (r *receivedEvents) PublishOnlineOrderReceived(_ context.Context, _ uuid.UUID, data map[string]any) error {
	if r.fail {
		r.fail = false
		return errors.New("outbox away")
	}
	r.sent = append(r.sent, data)
	return nil
}

// ordering-backend deducts the stock itself unless it knows the till has the order, so the
// announcement is repeated until it is out, and never opens a second bill.
func TestOnlineOrderIsAnnouncedAsReceived(t *testing.T) {
	rig := newOnlineChangeRig(t) // ingested without a publisher, as orders from before this event
	ctx := context.Background()
	order := rig.order(t)
	events := &receivedEvents{fail: true}
	consumer := NewConfirmedOrderConsumer(rig.client, rig.svc, zap.NewNop())
	consumer.publisher = events

	confirm := func(onlineID string) error {
		return consumer.handleOrderConfirmed(ctx, &ConfirmedOrderEvent{TenantID: rig.tenant.String(), Data: map[string]interface{}{
			"order_id": onlineID, "order_number": "000043", "tenant_id": rig.tenant.String(), "outlet_id": order.OutletID.String(),
			"fulfillment_type": "pickup", "payment_status": "paid", "payment_method": "mpesa", "currency": "KES", "grand_total": 800.0,
			"items": []map[string]any{{"line_id": pizzaLine, "sku": "PIZZA", "name": "Pizza", "category": "Mains", "quantity": 1, "unit_price": 800, "total_price": 800}},
		}})
	}

	if err := confirm(rig.onlineID); err == nil {
		t.Fatal("a failed announcement must go back to the queue")
	}
	if err := confirm(rig.onlineID); err != nil {
		t.Fatalf("second delivery: %v", err)
	}
	if len(events.sent) != 1 || events.sent[0]["order_id"] != order.ID.String() || events.sent[0]["external_order_id"] != rig.onlineID {
		t.Fatalf("announced %v", events.sent)
	}
	if n := rig.client.POSOrder.Query().CountX(ctx); n != 1 {
		t.Fatalf("%d bills for one online order", n)
	}

	next := uuid.NewString()
	if err := confirm(next); err != nil {
		t.Fatalf("new order: %v", err)
	}
	if len(events.sent) != 2 || events.sent[1]["external_order_id"] != next {
		t.Fatalf("announced %v", events.sent)
	}
}

// orderingAnswer stands in for ordering-backend.
type orderingAnswer struct {
	status string
	err    error
	asked  int
}

func (o *orderingAnswer) Balance(_ context.Context, tenantSlug, _ string) (*ordering.OrderBalance, error) {
	o.asked++
	if tenantSlug != "demo" {
		return nil, errors.New("unknown tenant")
	}
	return &ordering.OrderBalance{Status: o.status}, o.err
}

// A cancellation finds nothing to close while the order itself is still being retried, so a late
// order is checked before the kitchen gets it.
func TestLateOnlineOrderIsCheckedBeforeTheKitchenGetsIt(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	outlet := rig.order(t).OutletID
	bills := 1
	for _, tc := range []struct {
		name   string
		answer orderingAnswer
		age    time.Duration
		asked  int
		opened bool
	}{
		{"cancelled meanwhile", orderingAnswer{status: "cancelled"}, time.Minute, 1, false},
		{"handed over without the till", orderingAnswer{status: "completed"}, time.Hour, 1, false},
		{"still wanted", orderingAnswer{status: "confirmed"}, time.Minute, 1, true},
		{"ordering does not answer", orderingAnswer{err: errors.New("away")}, time.Minute, 1, true},
		{"an ordering-backend that does not send the status yet", orderingAnswer{}, time.Minute, 1, true},
		{"on time", orderingAnswer{status: "cancelled"}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := NewConfirmedOrderConsumer(rig.client, rig.svc, zap.NewNop())
			consumer.ordering = &tc.answer
			err := consumer.handleOrderConfirmed(ctx, &ConfirmedOrderEvent{TenantID: rig.tenant.String(), Timestamp: time.Now().Add(-tc.age), Data: map[string]interface{}{
				"order_id": uuid.NewString(), "order_number": uuid.NewString()[:6], "tenant_id": rig.tenant.String(), "outlet_id": outlet.String(),
				"fulfillment_type": "pickup", "payment_status": "paid", "payment_method": "mpesa", "currency": "KES", "grand_total": 800.0,
				"items": []map[string]any{{"line_id": pizzaLine, "sku": "PIZZA", "name": "Pizza", "category": "Mains", "quantity": 1, "unit_price": 800, "total_price": 800}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.opened {
				bills++
			}
			if n := rig.client.POSOrder.Query().CountX(ctx); n != bills {
				t.Errorf("%d bills, want %d", n, bills)
			}
			if tc.answer.asked != tc.asked {
				t.Errorf("ordering asked %d times, want %d", tc.answer.asked, tc.asked)
			}
		})
	}
}

// "Out for delivery" that only gets through after the rider delivered must not reopen the delivery.
func TestLateOutForDeliveryKeepsTheOrderDelivered(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	sub := NewKDSOrderingSubscriber(rig.client, zap.NewNop())
	evt := &orderingStatusChangedEvent{TenantID: rig.tenant.String(), Data: map[string]interface{}{"order_id": rig.onlineID}}
	for _, status := range []string{"out_for_delivery", "delivered", "out_for_delivery"} {
		if err := sub.applyOnlineLifecycle(ctx, evt, status); err != nil {
			t.Fatalf("%s: %v", status, err)
		}
	}
	if o := rig.order(t); o.Status != StatusCompleted || o.Metadata["dispatch_status"] != DispatchDelivered {
		t.Errorf("order is %s, dispatch %v", o.Status, o.Metadata["dispatch_status"])
	}
}

func TestOnlineItemsChangeReachesBillAndKitchen(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	ch := swapPizzaForPasta(rig.onlineID)

	updated, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, ch)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if updated.TotalAmount != 1400 {
		t.Errorf("total = %v, want 1400", updated.TotalAmount)
	}
	left := map[string]float64{}
	for _, l := range rig.order(t).Edges.Lines {
		left[l.Sku] = activeQuantity(l)
	}
	if left["PIZZA"] != 0 || left["JUICE"] != 2 || left["PASTA"] != 1 {
		t.Errorf("lines on the bill = %v", left)
	}
	if got := rig.open(t, rig.kitchen); len(got) != 1 || got["PASTA"] != 1 {
		t.Errorf("kitchen still has %v, want only the pasta", got)
	}
	if got := rig.open(t, rig.bar); got["JUICE"] != 2 {
		t.Errorf("bar has %v, want 2 juices", got)
	}

	// The same change arrives a second time, as the event after the till's own answer.
	if _, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, ch); err != nil {
		t.Fatalf("apply again: %v", err)
	}
	if n, _ := rig.client.POSOrderLine.Query().Count(ctx); n != 3 {
		t.Errorf("%d lines after a repeat, want 3", n)
	}
	if got := rig.open(t, rig.kitchen); got["PASTA"] != 1 {
		t.Errorf("kitchen after a repeat = %v", got)
	}
}

// A dearer swap leaves a balance; it goes away when the customer pays it, and an older event that
// arrives late does not bring it back.
func TestOnlineItemsChangeMoney(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	ch := swapPizzaForPasta(rig.onlineID)
	ch.Items[0].Quantity, ch.Items[0].TotalPrice = 3, 600
	ch.GrandTotal, ch.AmountDue = 1600, 200
	if _, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, ch); err != nil {
		t.Fatal(err)
	}
	o := rig.order(t)
	if due, paid := orderchannel.AmountDue(o.Metadata), orderchannel.PaidOnline(o.Metadata, o.TotalAmount); due != 200 || paid != 1400 || o.TotalAmount != 1600 {
		t.Errorf("due %v, paid %v, total %v; want 200, 1400, 1600", due, paid, o.TotalAmount)
	}

	settled := ch
	settled.AmountPaid, settled.AmountDue, settled.AsOf = 1600, 0, ch.AsOf.Add(time.Minute)
	if _, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, settled); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, ch); err != nil {
		t.Fatal(err)
	}
	o = rig.order(t)
	if due, paid := orderchannel.AmountDue(o.Metadata), orderchannel.PaidOnline(o.Metadata, o.TotalAmount); due != 0 || paid != 1600 {
		t.Errorf("after the balance was paid: due %v, paid %v", due, paid)
	}
}

// An order that was ready goes back to being prepared when an item joins it, and an order whose
// last unfinished item was dropped becomes ready.
func TestOnlineItemsChangeMovesTheOrderStatus(t *testing.T) {
	ctx := context.Background()

	rig := newOnlineChangeRig(t)
	rig.client.POSOrder.Update().SetStatus(StatusReadyForPickup).ExecX(ctx)
	if o, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, swapPizzaForPasta(rig.onlineID)); err != nil || o.Status != StatusOpen {
		t.Errorf("item added to a ready order: status %v, err %v", o.Status, err)
	}

	rig = newOnlineChangeRig(t)
	rig.client.KDSTicket.Update().Where(kdsticket.StationID(rig.bar)).SetStatus(kdsticket.StatusServed).ExecX(ctx)
	noPizza := OnlineItemsChange{
		OrderID: rig.onlineID, ItemsRevision: 1, PaymentStatus: "paid", GrandTotal: 600, AmountPaid: 600, AsOf: time.Now(),
		Items: []confirmedItemData{{LineID: juiceLine, SKU: "JUICE", Name: "Juice", Quantity: 3, UnitPrice: 200, TotalPrice: 600}},
	}
	if o, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, noPizza); err != nil || o.Status != StatusReadyForPickup {
		t.Errorf("nothing left to prepare: status %v, err %v", o.Status, err)
	}
	// The kitchen's ticket is voided and still says what was called off.
	voided := rig.client.KDSTicket.Query().Where(kdsticket.StatusEQ(kdsticket.StatusVoided)).OnlyX(ctx)
	if len(voided.Items) != 1 || stringField(voided.Items[0], "sku") != "PIZZA" {
		t.Errorf("dishes of the voided ticket: %v", voided.Items)
	}
}

// Orders received before lines carried ordering's id are matched by SKU and get the id.
func TestOnlineItemsChangeOnAnOrderWithoutLineIDs(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	for _, l := range rig.order(t).Edges.Lines {
		rig.client.POSOrderLine.UpdateOneID(l.ID).SetMetadata(map[string]any{}).ExecX(ctx)
	}
	if _, err := rig.svc.ApplyOnlineItemsChange(ctx, rig.tenant, swapPizzaForPasta(rig.onlineID)); err != nil {
		t.Fatal(err)
	}
	juice := rig.client.POSOrderLine.Query().Where(posorderline.Sku("JUICE")).OnlyX(ctx)
	if OnlineLineID(juice) != juiceLine || activeQuantity(juice) != 2 {
		t.Errorf("juice line id %q, quantity %v", OnlineLineID(juice), activeQuantity(juice))
	}
}

func TestOnlineOrderBillIsNotEditedDirectly(t *testing.T) {
	rig := newOnlineChangeRig(t)
	ctx := context.Background()
	o := rig.order(t)
	price := 1.0
	if _, err := rig.svc.AddOrderLines(ctx, rig.tenant, "demo", o.ID, []OrderLineInput{{SKU: "X", Name: "X", Quantity: 1, UnitPrice: 5}}); err != ErrOnlineOrderBill {
		t.Errorf("add lines: %v", err)
	}
	if _, err := rig.svc.EditOrderLine(ctx, rig.tenant, o.ID, o.Edges.Lines[0].ID, EditOrderLineInput{UnitPrice: &price}); err != ErrOnlineOrderBill {
		t.Errorf("edit line: %v", err)
	}
	if _, err := rig.svc.SetOrderDiscount(ctx, rig.tenant, o.ID, 5); err != ErrOnlineOrderBill {
		t.Errorf("discount: %v", err)
	}
}

func TestTakeOffTicket(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	items := []map[string]any{
		{"line_id": a.String(), "name": "Pizza", "quantity": 2.0, "qty": 2.0},
		{"line_id": b.String(), "name": "Juice", "quantity": 1.0},
		{"name": "Old ticket item without a line", "quantity": 1.0},
	}
	left, changed := takeOffTicket(items, map[uuid.UUID]float64{a: 1, b: 1})
	if !changed || len(left) != 2 || left[0]["quantity"] != 1.0 || left[0]["qty"] != 1.0 {
		t.Errorf("left = %v, changed = %v", left, changed)
	}
	if items[0]["quantity"] != 2.0 {
		t.Error("the loaded ticket must not be edited in place")
	}
	if _, changed := takeOffTicket(items, map[uuid.UUID]float64{uuid.New(): 1}); changed {
		t.Error("another order's line must not touch this ticket")
	}
}

package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
)

// A cashier whose payment failed changes the cart and charges again. The till names the unpaid
// order it made for the first version of the cart, and the new order takes its place.

type replaceFixture struct {
	h       *POSOrderHandler
	client  *ent.Client
	tid     uuid.UUID
	outlet  uuid.UUID
	cashier uuid.UUID
}

func newReplaceFixture(t *testing.T) replaceFixture {
	t.Helper()
	client := openSQLiteTestClient(t, "replace")
	svc := orders.NewService(client, orders.Config{DefaultCurrency: "KES"}, zap.NewNop())
	return replaceFixture{
		h:      NewPOSOrderHandler(zap.NewNop(), client, svc, nil),
		client: client, tid: uuid.New(), outlet: uuid.New(), cashier: uuid.New(),
	}
}

func (f replaceFixture) order(t *testing.T, status, clientRef string) *ent.POSOrder {
	t.Helper()
	o, err := f.client.POSOrder.Create().
		SetTenantID(f.tid).SetOutletID(f.outlet).SetDeviceID(uuid.New()).SetUserID(f.cashier).
		SetOrderNumber("ORD-" + uuid.NewString()[:8]).SetClientReference(clientRef).SetStatus(status).
		SetSubtotal(1800).SetTaxTotal(0).SetTotalAmount(1800).
		Save(context.Background())
	if err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return o
}

func (f replaceFixture) payment(t *testing.T, order *ent.POSOrder, status string) {
	t.Helper()
	if _, err := f.client.POSPayment.Create().
		SetOrderID(order.ID).SetTenderID(uuid.New()).SetAmount(1600).SetCurrency("KES").SetStatus(status).
		SetPaymentData(map[string]any{"method": "payhero"}).
		Save(context.Background()); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
}

func (f replaceFixture) status(t *testing.T, id uuid.UUID) string {
	t.Helper()
	o, err := f.client.POSOrder.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	return o.Status
}

func TestReplaceEarlierAttempt_VoidsOwnUnpaidDraft(t *testing.T) {
	f := newReplaceFixture(t)
	old := f.order(t, "draft", "attempt-1")
	next := f.order(t, "draft", "attempt-2")

	skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-1", next, f.cashier, replaceRights{deleteOwn: true})
	if err != nil || skip != "" {
		t.Fatalf("skip=%q err=%v, want the earlier draft voided", skip, err)
	}
	got, err := f.client.POSOrder.Get(context.Background(), old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "voided" {
		t.Fatalf("status = %q, want voided", got.Status)
	}
	if got.Metadata["void_duplicate_of"] != next.OrderNumber {
		t.Fatalf("void_duplicate_of = %v, want %s", got.Metadata["void_duplicate_of"], next.OrderNumber)
	}
	if s := f.status(t, next.ID); s != "draft" {
		t.Fatalf("the replacement changed to %q", s)
	}

	// The same request replayed finds nothing left to do.
	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-1", next, f.cashier, replaceRights{deleteOwn: true}); err != nil || skip != "not_open" {
		t.Fatalf("replay: skip=%q err=%v, want not_open", skip, err)
	}
}

func TestReplaceEarlierAttempt_KeepsAnOrderWithMoneyOnIt(t *testing.T) {
	for _, status := range []string{payments.StatusCompleted, payments.StatusPending} {
		t.Run(status, func(t *testing.T) {
			f := newReplaceFixture(t)
			old := f.order(t, "draft", "attempt-1")
			f.payment(t, old, status)
			next := f.order(t, "draft", "attempt-2")

			// Even a manager: an online payment may still arrive for the earlier order.
			skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-1", next, f.cashier, replaceRights{void: true, deleteAny: true, deleteOwn: true})
			if err != nil || skip != "has_payment" {
				t.Fatalf("skip=%q err=%v, want has_payment", skip, err)
			}
			if s := f.status(t, old.ID); s != "draft" {
				t.Fatalf("status = %q, want it left as draft", s)
			}
		})
	}
}

func TestReplaceEarlierAttempt_AFailedPaymentDoesNotKeepIt(t *testing.T) {
	f := newReplaceFixture(t)
	old := f.order(t, "draft", "attempt-1")
	f.payment(t, old, payments.StatusFailed)
	next := f.order(t, "draft", "attempt-2")
	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-1", next, f.cashier, replaceRights{deleteOwn: true}); err != nil || skip != "" {
		t.Fatalf("skip=%q err=%v, want it voided", skip, err)
	}
	if s := f.status(t, old.ID); s != "voided" {
		t.Fatalf("status = %q, want voided", s)
	}
}

// Replacing must not become a way to void a bill without the manager approval VoidOrder asks for.
func TestReplaceEarlierAttempt_KeepsTheVoidControls(t *testing.T) {
	other := uuid.New()
	tests := []struct {
		name   string
		status string
		caller func(f replaceFixture) uuid.UUID
		rights replaceRights
		want   string
	}{
		{"cashier, bill already sent to the kitchen", "open", func(f replaceFixture) uuid.UUID { return f.cashier }, replaceRights{deleteOwn: true}, "not_draft"},
		{"cashier, someone else's draft", "draft", func(replaceFixture) uuid.UUID { return other }, replaceRights{deleteOwn: true}, "not_owner"},
		{"cashier who may not delete drafts", "draft", func(f replaceFixture) uuid.UUID { return f.cashier }, replaceRights{}, "forbidden"},
		{"manager, open bill", "open", func(replaceFixture) uuid.UUID { return other }, replaceRights{void: true}, ""},
		{"manager, completed sale", "completed", func(replaceFixture) uuid.UUID { return other }, replaceRights{void: true, deleteAny: true}, "not_open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newReplaceFixture(t)
			old := f.order(t, tt.status, "attempt-1")
			next := f.order(t, "draft", "attempt-2")
			skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-1", next, tt.caller(f), tt.rights)
			if err != nil || skip != tt.want {
				t.Fatalf("skip=%q err=%v, want %q", skip, err, tt.want)
			}
			want := tt.status
			if tt.want == "" {
				want = "voided"
			}
			if s := f.status(t, old.ID); s != want {
				t.Fatalf("status = %q, want %q", s, want)
			}
		})
	}
}

func TestReplaceEarlierAttempt_OtherTenantOutletOrSelf(t *testing.T) {
	f := newReplaceFixture(t)
	rights := replaceRights{void: true, deleteAny: true, deleteOwn: true}
	next := f.order(t, "draft", "attempt-2")

	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-2", next, f.cashier, rights); err != nil || skip != "same_order" {
		t.Fatalf("self: skip=%q err=%v, want same_order", skip, err)
	}
	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "never-synced", next, f.cashier, rights); err != nil || skip != "not_found" {
		t.Fatalf("unknown: skip=%q err=%v, want not_found", skip, err)
	}

	elsewhere := f
	elsewhere.outlet = uuid.New()
	old := elsewhere.order(t, "draft", "attempt-other-outlet")
	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-other-outlet", next, f.cashier, rights); err != nil || skip != "other_outlet" {
		t.Fatalf("outlet: skip=%q err=%v, want other_outlet", skip, err)
	}
	if s := f.status(t, old.ID); s != "draft" {
		t.Fatalf("status = %q, want draft", s)
	}

	foreign := f
	foreign.tid = uuid.New()
	old = foreign.order(t, "draft", "attempt-other-tenant")
	if skip, err := f.h.voidReplacedOrder(context.Background(), f.tid, "attempt-other-tenant", next, f.cashier, rights); err != nil || skip != "not_found" {
		t.Fatalf("tenant: skip=%q err=%v, want not_found", skip, err)
	}
	if s := f.status(t, old.ID); s != "draft" {
		t.Fatalf("status = %q, want draft", s)
	}
}

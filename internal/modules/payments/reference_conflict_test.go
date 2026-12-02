package payments

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent/syncfailure"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// A sale recorded while treasury could not be asked can carry a code treasury already holds. Its
// intent create then answers 409 DUPLICATE_PAYMENT_REFERENCE, which no retry can fix: the
// reconciler flags the sale once and never asks again.
func TestReconcilerGivesUpOnDuplicateReference(t *testing.T) {
	ctx := context.Background()
	svc, client := newTestPaymentsService(t)
	var creates int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/payments/intents") {
			atomic.AddInt32(&creates, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"payment reference already used: UL2404MCL8 was already recorded on 2 Dec 2026 on invoice X","code":"DUPLICATE_PAYMENT_REFERENCE"}`))
	}))
	defer srv.Close()
	svc.SetTreasuryClient(treasury.NewClient(srv.URL, "k", 0))

	tid := uuid.New()
	client.Tenant.Create().SetID(tid).SetName("Test Tenant").SetSlug("test-tenant-" + tid.String()[:8]).SaveX(ctx)
	outlet := client.Outlet.Create().SetTenantID(tid).SetName("Main").SetCode("MAIN").SetTenantSlug("test-tenant").SaveX(ctx)
	order := client.POSOrder.Create().
		SetTenantID(tid).SetOutletID(outlet.ID).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("ORD-" + uuid.NewString()[:8]).SetStatus("completed").
		SetSubtotal(100).SetTaxTotal(0).SetTotalAmount(100).SetPaidTotal(100).SaveX(ctx)
	payment := client.POSPayment.Create().SetOrderID(order.ID).SetTenderID(uuid.New()).SetAmount(100).SetCurrency("KES").
		SetStatus(StatusCompleted).SetExternalReference("UL2404MCL8").
		SetPaymentData(map[string]any{"method": "mpesa_manual", intentPendingKey: true}).
		SetOccurredAt(time.Now().Add(-10 * time.Minute)).SaveX(ctx)

	rec := NewTreasuryIntentReconciler(svc, zap.NewNop())
	for i := 0; i < 3; i++ {
		if err := rec.runOnce(ctx); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	if n := atomic.LoadInt32(&creates); n != 1 {
		t.Fatalf("treasury asked %d times, want exactly 1", n)
	}

	got := client.POSPayment.GetX(ctx, payment.ID)
	if _, pending := got.PaymentData[intentPendingKey]; pending {
		t.Error("pending mark still set, the reconciler would pick it up again")
	}
	conflict, ok := got.PaymentData[referenceConflictKey].(map[string]any)
	if !ok || !strings.Contains(conflict["message"].(string), "already recorded") || conflict["at"] == "" {
		t.Errorf("payment reference_conflict = %v", got.PaymentData[referenceConflictKey])
	}
	if _, ok := client.POSOrder.GetX(ctx, order.ID).Metadata[referenceConflictKey]; !ok {
		t.Error("sale not flagged")
	}
	if n := client.SyncFailure.Query().Where(syncfailure.TenantID(tid), syncfailure.EntityType(referenceConflictEntityType)).CountX(ctx); n != 1 {
		t.Errorf("%d review items, want 1", n)
	}
}

// Only treasury's 409 with the duplicate code is terminal; other failures stay retryable.
func TestDuplicateReferenceMessage(t *testing.T) {
	dup := &treasury.HTTPError{StatusCode: 409, Body: `{"error":"used","code":"DUPLICATE_PAYMENT_REFERENCE"}`}
	if msg, ok := duplicateReferenceMessage(dup); !ok || msg != "used" {
		t.Errorf("duplicate: %q %v", msg, ok)
	}
	for _, err := range []error{
		nil,
		errors.New("treasury: request failed: timeout"),
		&treasury.HTTPError{StatusCode: 409, Body: `{"error":"a payment for this reference already exists with different details"}`},
		&treasury.HTTPError{StatusCode: 500, Body: `{"code":"DUPLICATE_PAYMENT_REFERENCE"}`},
	} {
		if _, ok := duplicateReferenceMessage(err); ok {
			t.Errorf("%v must stay retryable", err)
		}
	}
}

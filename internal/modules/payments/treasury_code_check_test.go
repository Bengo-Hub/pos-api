package payments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent/pospayment"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// fakeTreasury answers the reference check with check, and accepts every intent.
func fakeTreasury(t *testing.T, check http.HandlerFunc) (*treasury.Client, *int32) {
	t.Helper()
	var checks int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/payments/reference-check") {
			atomic.AddInt32(&checks, 1)
			check(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"intent_id": uuid.NewString(), "status": "succeeded"})
	}))
	t.Cleanup(srv.Close)
	return treasury.NewClient(srv.URL, "test-key", 0), &checks
}

func answerUsed(used bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"used": used, "message": "already recorded on an invoice"})
	}
}

func payWithCode(svc *Service, tid uuid.UUID, orderID uuid.UUID, code string) (*CreateIntentResult, error) {
	return svc.CreatePaymentIntent(context.Background(), RecordPaymentRequest{
		TenantID: tid, TenantSlug: "shop", OrderID: orderID, TenderID: uuid.New(),
		TenderMethod: "mpesa_manual", Amount: 100, ExternalRef: code, Currency: "KES",
	})
}

// One M-PESA code once paid a POS sale, an ordering order and an invoice. The till now refuses a
// code treasury already holds, with the same refusal as its own check, and records nothing.
func TestTillRefusesCodeTreasuryHolds(t *testing.T) {
	svc, client := newTestPaymentsService(t)
	tc, checks := fakeTreasury(t, answerUsed(true))
	svc.SetTreasuryClient(tc)
	tid := uuid.New()
	order := seedOpenOrder(t, client, tid, 100)

	_, err := payWithCode(svc, tid, order.ID, "UL2404MCL8")
	if !errors.Is(err, ErrManualCodeUsed) {
		t.Fatalf("err = %v, want ErrManualCodeUsed", err)
	}
	if !strings.Contains(err.Error(), "has already been used to settle another sale") {
		t.Errorf("refusal wording changed: %q", err.Error())
	}
	if atomic.LoadInt32(checks) != 1 {
		t.Errorf("treasury asked %d times, want 1", *checks)
	}
	if n := client.POSPayment.Query().Where(pospayment.OrderID(order.ID)).CountX(context.Background()); n != 0 {
		t.Errorf("%d payments recorded for a refused code", n)
	}
}

// The local check refuses with the same sentinel, so the handler answers both with 409.
func TestTillRefusesCodeUsedLocally(t *testing.T) {
	svc, client := newTestPaymentsService(t)
	tc, _ := fakeTreasury(t, answerUsed(false))
	svc.SetTreasuryClient(tc)
	tid := uuid.New()
	earlier := seedOpenOrder(t, client, tid, 100)
	client.POSPayment.Create().SetOrderID(earlier.ID).SetTenderID(uuid.New()).SetAmount(100).SetCurrency("KES").
		SetStatus(StatusCompleted).SetExternalReference("UL2404MCL8").
		SetPaymentData(map[string]any{"method": "mpesa_manual"}).SaveX(context.Background())
	order := seedOpenOrder(t, client, tid, 100)

	if _, err := payWithCode(svc, tid, order.ID, "ul2404mcl8"); !errors.Is(err, ErrManualCodeUsed) {
		t.Fatalf("err = %v, want ErrManualCodeUsed", err)
	}
}

// A treasury outage, error or slow answer never stalls a sale: the check fails open and the local
// check still runs.
func TestTreasuryCodeCheckFailsOpen(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestPaymentsService(t)

	if svc.treasuryCodeUsed(ctx, "shop", "mpesa_manual", "UL2404MCL8") {
		t.Error("no treasury client must fail open")
	}

	tc, _ := fakeTreasury(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	svc.SetTreasuryClient(tc)
	if svc.treasuryCodeUsed(ctx, "shop", "mpesa_manual", "UL2404MCL8") {
		t.Error("a treasury 500 must fail open")
	}
	if svc.treasuryCodeUsed(ctx, "", "mpesa_manual", "UL2404MCL8") {
		t.Error("no tenant slug must fail open")
	}

	slow, _ := fakeTreasury(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
		answerUsed(true)(w, r)
	})
	svc.SetTreasuryClient(slow)
	start := time.Now()
	if svc.treasuryCodeUsed(ctx, "shop", "mpesa_manual", "UL2404MCL8") {
		t.Error("a slow treasury must fail open")
	}
	if took := time.Since(start); took > treasuryRefCheckTimeout+time.Second {
		t.Errorf("check took %s, want about %s", took, treasuryRefCheckTimeout)
	}

	used, _ := fakeTreasury(t, answerUsed(true))
	svc.SetTreasuryClient(used)
	if !svc.treasuryCodeUsed(ctx, "shop", "mpesa_manual", "UL2404MCL8") {
		t.Error("a used answer must refuse")
	}
}

// The treasury client sends the code and method as query parameters on the S2S route.
func TestCheckPaymentReferenceRequest(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_ = json.NewEncoder(w).Encode(map[string]any{"used": false})
	}))
	defer srv.Close()
	res, err := treasury.NewClient(srv.URL, "test-key", 0).CheckPaymentReference(context.Background(), "shop", "UL2404 MCL8", "mpesa_manual")
	if err != nil || res.Used {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if got.URL.Path != "/api/v1/s2s/shop/payments/reference-check" || got.URL.Query().Get("ref") != "UL2404 MCL8" ||
		got.URL.Query().Get("method") != "mpesa_manual" || got.Header.Get("X-API-Key") != "test-key" {
		t.Errorf("request = %s %s key=%q", got.URL.Path, got.URL.RawQuery, got.Header.Get("X-API-Key"))
	}
}

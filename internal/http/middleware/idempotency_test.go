package middleware

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent/enttest"
)

// C13 item 3: a replayed Idempotency-Key must carry the same body. A key reused with a different
// body (a client bug, or two split payments sharing one key) is refused with 422 instead of
// silently replaying the first request's response.
func TestIdempotency_BodyHashMismatchIs422(t *testing.T) {
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:idem_%s?mode=memory&cache=shared", uuid.NewString()))
	defer client.Close()

	var runs int32
	h := Idempotency(client)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&runs, 1)
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"echo":` + string(b) + `}`))
	}))
	tenant := uuid.NewString()
	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/pos/orders/1/payments/intent", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", "pay-abc")
		req = req.WithContext(httpware.WithTenantID(req.Context(), tenant))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first := send(`{"amount":100}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("first: got %d", first.Code)
	}
	// Same body: replayed, handler not run again.
	same := send(`{"amount":100}`)
	if same.Code != http.StatusCreated || same.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: got %d replayed=%q", same.Code, same.Header().Get("Idempotent-Replayed"))
	}
	// Different body under the same key: 422, handler not run.
	diff := send(`{"amount":250}`)
	if diff.Code != http.StatusUnprocessableEntity {
		t.Fatalf("mismatch: want 422, got %d body=%s", diff.Code, diff.Body.String())
	}
	if got := atomic.LoadInt32(&runs); got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}
	// The handler still sees the full body after hashing.
	if !strings.Contains(first.Body.String(), `"amount":100`) {
		t.Fatalf("handler did not receive the body: %s", first.Body.String())
	}
}

// An offline sale whose first send landed but whose answer was lost is replayed by the sync queue
// with extra fields (offline_created_at, who rang it up). It is the same sale, so it must get the
// stored order back. Answering 422 made the till give up on the bill and keep its table "occupied"
// for good (sofain-limited, December 2026).
func TestIdempotency_OfflineReplayOfALandedSaleGetsTheStoredOrder(t *testing.T) {
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:idem_%s?mode=memory&cache=shared", uuid.NewString()))
	defer client.Close()

	var runs int32
	h := Idempotency(client)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&runs, 1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"order-1","order_number":"012225"}`))
	}))
	tenant := uuid.NewString()
	send := func(path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		req = req.WithContext(httpware.WithTenantID(req.Context(), tenant))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	const orders = "/api/v1/t/pos/orders"
	if rec := send(orders, "sale-1", `{"client_reference":"sale-1","lines":[{"sku":"A","course_number":0}]}`); rec.Code != http.StatusCreated {
		t.Fatalf("first send: got %d", rec.Code)
	}

	replay := send(orders, "sale-1", `{"client_reference":"sale-1","offline_created_at":"2026-12-29T07:57:31Z","lines":[{"sku":"A"}]}`)
	if replay.Code != http.StatusCreated || replay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("offline replay: want the stored 201, got %d body=%s", replay.Code, replay.Body.String())
	}
	if !strings.Contains(replay.Body.String(), `"order_number":"012225"`) {
		t.Fatalf("offline replay: want the stored order, got %s", replay.Body.String())
	}

	// Everything else under a used key with another body is still refused.
	for name, c := range map[string]struct{ path, body string }{
		"online resend of an edited cart": {orders, `{"client_reference":"sale-1","lines":[{"sku":"A"},{"sku":"B"}]}`},
		"another sale's reference":        {orders, `{"client_reference":"sale-2","offline_created_at":"2026-12-29T07:57:31Z"}`},
		"blank offline time":              {orders, `{"client_reference":"sale-1","offline_created_at":""}`},
		"body that is not JSON":           {orders, `nope`},
	} {
		if rec := send(c.path, "sale-1", c.body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: want 422, got %d", name, rec.Code)
		}
	}

	// The exception is for creating a sale only, never for a payment.
	const pay = "/api/v1/t/pos/orders/1/payments/intent"
	send(pay, "pay-1", `{"amount":100}`)
	if rec := send(pay, "pay-1", `{"client_reference":"pay-1","offline_created_at":"2026-12-29T07:57:31Z","amount":250}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("payment with another body: want 422, got %d", rec.Code)
	}
	if got := atomic.LoadInt32(&runs); got != 2 {
		t.Fatalf("handler ran %d times, want 2 (one sale, one payment)", got)
	}
}

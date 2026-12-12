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

package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

// The public initiate proxy pushes a payment prompt per call, so it is bounded per intent and IP,
// and the handler still reads the full body. Without Redis the per-pod fallback allows
// Limit/2 back to back (here 2 of 4), which is what this test exercises.
func TestInitiateRateLimitPerIntentAndIP(t *testing.T) {
	var lastBody string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		w.WriteHeader(http.StatusOK)
	})
	h := InitiateRateLimit(nil, zap.NewNop(), RateLimitConfig{Requests: 4, Window: time.Minute})(next)
	call := func(intent, ip string) int {
		body := `{"intent_id":"` + intent + `","payment_method":"mpesa"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/shop/pos/payments/initiate", strings.NewReader(body))
		req.RemoteAddr = ip + ":1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && lastBody != body {
			t.Fatalf("handler saw body %q, want %q", lastBody, body)
		}
		return rec.Code
	}

	if call("intent-a", "10.0.0.1") != http.StatusOK || call("intent-a", "10.0.0.1") != http.StatusOK {
		t.Fatal("first prompts for an intent must pass")
	}
	if got := call("intent-a", "10.0.0.1"); got != http.StatusTooManyRequests {
		t.Fatalf("third prompt = %d, want 429", got)
	}
	// Another intent from the same IP, and the same intent from another IP, count separately.
	if got := call("intent-b", "10.0.0.1"); got != http.StatusOK {
		t.Errorf("other intent = %d, want 200", got)
	}
	if got := call("intent-a", "10.0.0.2"); got != http.StatusOK {
		t.Errorf("other IP = %d, want 200", got)
	}
}

func TestIntentIDFromBodyRestoresBody(t *testing.T) {
	body := `{"intent_id":" abc ","phone":"254700000000"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if got := intentIDFromBody(req); got != "abc" {
		t.Errorf("intent id = %q", got)
	}
	rest, _ := io.ReadAll(req.Body)
	if string(rest) != body {
		t.Errorf("body after peek = %q", rest)
	}
	if got := intentIDFromBody(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not json"))); got != "" {
		t.Errorf("bad json intent id = %q", got)
	}
}

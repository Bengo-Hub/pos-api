package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// The initiate proxy is public: an upstream failure must not hand treasury's URL, status or body
// to an anonymous caller.
func TestProxyInitiateHidesUpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"pq: relation payment_intents does not exist"}`))
	}))
	defer upstream.Close()
	h := &PaymentHandler{log: zap.NewNop(), treasuryClient: treasury.NewClient(upstream.URL, "k", 0)}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/shop/pos/payments/initiate",
		strings.NewReader(`{"intent_id":"abc","payment_method":"mpesa","phone":"254700000000"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("tenantID", "shop")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	h.ProxyInitiate(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["error"] != proxyInitiateFailedMessage {
		t.Errorf("error = %q, want the generic message", body["error"])
	}
	for _, leak := range []string{upstream.URL, "pq:", "payment_intents", "500"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("response leaks %q: %s", leak, rec.Body.String())
		}
	}
}

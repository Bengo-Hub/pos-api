package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/platform/subscriptions"
)

// The limit is asked in the background but still refuses the sale with the plans service's own body.
func TestSaleLimitIsReadFromTheBackground(t *testing.T) {
	status := http.StatusPaymentRequired
	plans := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"code":"usage_limit_exceeded"}`))
	}))
	defer plans.Close()
	h := &POSOrderHandler{subsClient: subscriptions.NewClient(subscriptions.Config{ServiceURL: plans.URL, APIKey: "k"}, zap.NewNop())}
	req := httptest.NewRequest(http.MethodPost, "/", nil)

	dec := <-h.askSaleLimit(req, uuid.New(), "")
	if dec.Allowed {
		t.Fatal("a tenant at its limit must be refused")
	}
	w := httptest.NewRecorder()
	writeSaleLimitReached(w, dec)
	if w.Code != http.StatusPaymentRequired || !strings.Contains(w.Body.String(), `"code":"usage_limit_exceeded"`) {
		t.Errorf("refusal: %d %s", w.Code, w.Body)
	}

	status = http.StatusOK
	if dec := <-h.askSaleLimit(req, uuid.New(), ""); !dec.Allowed {
		t.Error("a tenant below its limit must be allowed")
	}
	if dec := <-(&POSOrderHandler{}).askSaleLimit(req, uuid.New(), ""); !dec.Allowed {
		t.Error("without a plans service every sale is allowed")
	}
}

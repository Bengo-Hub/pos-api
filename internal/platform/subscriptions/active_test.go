package subscriptions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

// A yes is reused for a minute; a no is asked again, so a company that pays sells again at once.
func TestIsSubscriptionActiveKeepsAYes(t *testing.T) {
	status, asked := "EXPIRED", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
	}))
	defer srv.Close()
	c := NewClient(Config{ServiceURL: srv.URL, APIKey: "k"}, zap.NewNop())
	active := func(tenant string) bool { return c.IsSubscriptionActive(context.Background(), tenant, "", "") }

	if active("a") || active("a") || asked != 2 {
		t.Fatalf("an expired plan must be asked every time, asked %d times", asked)
	}
	status = "ACTIVE"
	if !active("a") || !active("a") || !active("a") || asked != 3 {
		t.Fatalf("an active plan must be asked once a minute, asked %d times", asked)
	}
	if !active("b") || asked != 4 {
		t.Fatalf("each company has its own answer, asked %d times", asked)
	}
	c.active.Store("a", time.Now().Add(-time.Second))
	status = "EXPIRED"
	if active("a") {
		t.Fatal("after the minute the plan is asked again")
	}
}

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// The tills of a shop share one internet address, so signed-in calls count per user. Calls without a
// verified sign-in still count per address.
func TestRateLimit(t *testing.T) {
	const shop, other = "203.0.113.7", "203.0.113.8"
	// The verified user of a request. A forged token has none, as in handlers.TokenOwner.
	users := map[string]string{"Bearer till-1": "u1", "Bearer till-2": "u2", "Bearer till-3": "u3"}

	setup := func(t *testing.T) func(ip, auth, path string) *httptest.ResponseRecorder {
		rc := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
		t.Cleanup(func() { _ = rc.Close() })
		h := RateLimit(rc, zap.NewNop(), func(r *http.Request) string { return users[r.Header.Get("Authorization")] },
			RateLimitConfig{Requests: 10, Window: time.Hour}, RateLimitConfig{Requests: 30, Window: time.Hour},
		)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		return func(ip, auth, path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("X-Real-IP", ip)
			if auth != "" {
				r.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
	}
	const items = "/api/v1/t/pos/catalog/items"
	// send makes n calls and returns how many were served.
	send := func(call func(ip, auth, path string) *httptest.ResponseRecorder, n int, ip, auth, path string) int {
		served := 0
		for range n {
			if call(ip, auth, path).Code == http.StatusOK {
				served++
			}
		}
		return served
	}

	t.Run("three tills on one address each get their own limit", func(t *testing.T) {
		call := setup(t)
		for till := range users {
			if got := send(call, 25, shop, till, items); got != 25 {
				t.Errorf("%s: %d of 25 calls served", till, got)
			}
		}
	})

	t.Run("one user has a limit too and is told when to come back", func(t *testing.T) {
		call := setup(t)
		if got := send(call, 40, shop, "Bearer till-1", items); got != 30 {
			t.Errorf("%d calls served, want 30", got)
		}
		// Another address does not give the same user more.
		w := call(other, "Bearer till-1", items)
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
			t.Errorf("status %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
		}
		if got := send(call, 1, shop, "Bearer till-2", items); got != 1 {
			t.Error("another user on the address was refused")
		}
	})

	t.Run("calls without a verified sign-in share the address limit", func(t *testing.T) {
		call := setup(t)
		served := send(call, 8, shop, "", items) + send(call, 8, shop, "Bearer forged", items)
		if served != 10 {
			t.Errorf("%d calls served, want 10", served)
		}
		// They do not use up what the signed-in tills on the address have, nor another address.
		if got := send(call, 1, shop, "Bearer till-1", items) + send(call, 1, other, "", items); got != 2 {
			t.Errorf("%d of 2 unrelated calls served", got)
		}
	})

	t.Run("the small polls are not counted", func(t *testing.T) {
		call := setup(t)
		for _, path := range []string{"/api/v1/t/pos/catalog/version", "/api/v1/t/pos/orders/1/payment-status", "/healthz"} {
			if got := send(call, 20, shop, "", path); got != 20 {
				t.Errorf("%s: %d of 20 calls served", path, got)
			}
		}
	})
}

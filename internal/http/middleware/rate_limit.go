package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	sharedratelimit "github.com/Bengo-Hub/shared-ratelimit"
)

// RateLimitConfig holds defaults for the sliding-window rate limiter.
type RateLimitConfig struct {
	// Requests allowed per Window per unique IP.
	Requests int
	Window   time.Duration
}

// DefaultRateLimitConfig returns sensible production defaults (100 req / 60s per IP).
func DefaultRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{Requests: 100, Window: 60 * time.Second}
}

// IPRateLimit limits requests per client IP on shared-ratelimit's Limiter: GCRA in Redis, exact
// across every pos-api replica, with a per-pod fallback while Redis is down. Returns 429 with
// Retry-After and X-RateLimit-* headers. WebSocket/SSE and health probes are exempt inside the
// shared limiter; the poll endpoints below are exempt here.
func IPRateLimit(rc *redis.Client, log *zap.Logger, cfg RateLimitConfig) func(http.Handler) http.Handler {
	if rc == nil {
		// No Redis — pass through (allow all). Warn via no-op so callers can detect this.
		return func(next http.Handler) http.Handler { return next }
	}
	if cfg.Requests <= 0 {
		cfg = DefaultRateLimitConfig()
	}

	limiter := sharedratelimit.NewLimiter(rc, log, "pos")
	return limiter.MiddlewareWith(sharedratelimit.IPKey, sharedratelimit.Options{
		Limit:  cfg.Requests,
		Window: cfg.Window,
		Skip: func(r *http.Request) bool {
			// Exempt long-lived SSE streams and the lightweight payment-status poll from the per-IP
			// counter: a stream holds one connection but the browser reconnects on the 30s request
			// timeout, and a bounded payment poll fires a handful of times — counting either against
			// the shared 100/60s budget starves normal POS traffic and 429-storms the very endpoint
			// the cashier is waiting on. Confirmation correctness is owned by the treasury NATS
			// subscriber, not these endpoints.
			// /catalog/version is the terminal's tiny catalog-freshness poll (two aggregates on an
			// indexed column, fired every ~45s per terminal) — same starvation math as payment-status.
			p := r.URL.Path
			return strings.HasSuffix(p, "/stream") || strings.HasSuffix(p, "/payment-status") || strings.HasSuffix(p, "/catalog/version")
		},
	})
}

// DefaultInitiateRateLimitConfig bounds payment prompts on the public initiate proxy: 3 prompts per
// intent per client IP per minute. A payer who mistypes a phone number retries once or twice; more
// than that is someone pushing prompts at a stranger's phone through a leaked intent id.
func DefaultInitiateRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{Requests: 3, Window: 60 * time.Second}
}

// initiateBodyPeekLimit caps how much of the initiate body is read to find intent_id; the real body
// is a few hundred bytes.
const initiateBodyPeekLimit = 8 << 10

// intentIDFromBody reads intent_id from a JSON body and puts the body back for the handler.
func intentIDFromBody(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	peek, err := io.ReadAll(io.LimitReader(r.Body, initiateBodyPeekLimit))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), r.Body), r.Body}
	if err != nil {
		return ""
	}
	var body struct {
		IntentID string `json:"intent_id"`
	}
	_ = json.Unmarshal(peek, &body)
	return strings.TrimSpace(body.IntentID)
}

// InitiateRateLimit limits the public payment initiate proxy per intent and client IP on
// shared-ratelimit (exact across replicas, per-pod fallback while Redis is down). A request with no
// intent_id is counted under one shared "none" bucket per IP rather than skipped.
func InitiateRateLimit(rc *redis.Client, log *zap.Logger, cfg RateLimitConfig) func(http.Handler) http.Handler {
	if cfg.Requests <= 0 {
		cfg = DefaultInitiateRateLimitConfig()
	}
	// A nil Redis client still limits through the in-process fallback.
	var rdb redis.UniversalClient
	if rc != nil {
		rdb = rc
	}
	limiter := sharedratelimit.NewLimiter(rdb, log, "pos-initiate")
	intentKey := func(r *http.Request) string {
		if id := intentIDFromBody(r); id != "" {
			return "intent:" + id
		}
		return "intent:none"
	}
	return limiter.MiddlewareWith(sharedratelimit.CompositeKey(intentKey, sharedratelimit.IPKey), sharedratelimit.Options{
		Limit:  cfg.Requests,
		Window: cfg.Window,
		Name:   "initiate",
	})
}

// DefaultPINRateLimitConfig throttles PIN identify/login attempts much harder than ordinary
// traffic (see PINRateLimit) — 8 requests/minute per IP. Generous enough for a cashier fumbling
// their own PIN a few times, far too tight to scan a common/guessed PIN across many tenant IDs.
func DefaultPINRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{Requests: 8, Window: 60 * time.Second}
}

// PINRateLimit is a per-IP limiter (shared-ratelimit GCRA, exact across replicas) dedicated to PIN
// authentication routes (identify/login/step-up), built on shared-ratelimit's Limiter. It uses
// its own Redis key namespace ("rl:pos-pin:" vs IPRateLimit's "rl:pos:") so it counts
// independently of — and stacks with — the general per-IP limiter rather than sharing/racing its
// counter.
//
// Why this exists: PIN uniqueness is enforced per-tenant, not globally, so the SAME weak/common
// PIN (e.g. "1111") can independently be valid for two entirely unrelated tenants' admin
// accounts — confirmed live in production. Without a much stricter limit specifically on these
// routes, the generous general-purpose budget (100 req/60s) lets an attacker who knows or
// guesses one tenant's PIN cheaply try it against hundreds of other tenant IDs per minute,
// looking for a collision. This does not fix any single request's tenant isolation (each lookup
// was already correctly scoped to its own tenant) — it makes that scanning pattern impractical.
func PINRateLimit(rc *redis.Client, log *zap.Logger, cfg RateLimitConfig) func(http.Handler) http.Handler {
	if rc == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	if cfg.Requests <= 0 {
		cfg = DefaultPINRateLimitConfig()
	}

	limiter := sharedratelimit.NewLimiter(rc, log, "pos-pin")
	return limiter.Middleware(sharedratelimit.IPKey, cfg.Requests, cfg.Window)
}

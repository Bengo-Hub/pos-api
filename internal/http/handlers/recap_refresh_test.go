package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/recap"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/yearrecap"
)

// recapRefreshEnv is the refresh route over a real cache (miniredis) and no database: a
// refresh only reads the cached recap's ComputedAt and drops the entry.
type recapRefreshEnv struct {
	t   *testing.T
	mr  *miniredis.Miniredis
	h   *RecapHandler
	tid uuid.UUID
}

func newRecapRefreshEnv(t *testing.T) *recapRefreshEnv {
	t.Helper()
	t.Setenv("RECAP_DEFAULTS", "")
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	svc := yearrecap.NewService(yearrecap.NewStore(nil), nil, nil, sharedcache.New(rdb, nil), nil, yearrecap.Options{})
	return &recapRefreshEnv{t: t, mr: mr, h: NewRecapHandler(zap.NewNop(), svc, nil), tid: uuid.New()}
}

// key mirrors yearrecap's cache key (pos:recap:{scope}:{tenant}:{subject}:{year}).
func (e *recapRefreshEnv) key(scope recap.Scope, subject uuid.UUID, year int) string {
	return sharedcache.Key("pos", "recap", string(scope), e.tid.String(), subject.String(), strconv.Itoa(year))
}

// cache stores a recap computed age ago under the key.
func (e *recapRefreshEnv) cache(key string, age time.Duration) {
	e.t.Helper()
	raw, _ := json.Marshal(recap.Recap{Year: 2025, ComputedAt: time.Now().Add(-age)})
	if err := e.mr.Set(key, string(raw)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *recapRefreshEnv) post(claims *authclient.Claims, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/recap/refresh", bytes.NewReader(raw))
	ctx := httpware.WithTenantID(req.Context(), e.tid.String())
	ctx = authclient.ContextWithClaims(ctx, claims)
	rec := httptest.NewRecorder()
	e.h.Refresh(rec, req.WithContext(ctx))
	return rec
}

func recapClaims(tid uuid.UUID, hq bool, permissions ...string) *authclient.Claims {
	c := &authclient.Claims{TenantID: tid.String(), IsHQUser: hq, Permissions: permissions}
	c.Subject = uuid.NewString()
	return c
}

// A cashier refreshes their own year without the reports permission, but never the business.
func TestRecapRefresh_StaffRefreshesOnlyTheirOwnYear(t *testing.T) {
	e := newRecapRefreshEnv(t)
	cashier := recapClaims(e.tid, false)
	mine := e.key(recap.ScopeStaff, uuid.MustParse(cashier.Subject), 2025)
	business := e.key(recap.ScopeBusiness, uuid.Nil, 2025)
	e.cache(mine, time.Hour)
	e.cache(business, time.Hour)

	if rec := e.post(cashier, map[string]any{"year": 2025, "scope": "staff"}); rec.Code != http.StatusAccepted {
		t.Fatalf("own year refresh: status %d (%s), want 202", rec.Code, rec.Body.String())
	}
	if e.mr.Exists(mine) {
		t.Fatalf("the cashier's own recap was not dropped")
	}
	if rec := e.post(cashier, map[string]any{"year": 2025, "scope": "business"}); rec.Code != http.StatusForbidden {
		t.Fatalf("business refresh by a cashier: status %d, want 403", rec.Code)
	}
	if !e.mr.Exists(business) {
		t.Fatalf("a refused refresh dropped the business recap")
	}
}

// Inside the cooldown the refresh answers 429 with Retry-After and keeps the cached recap.
func TestRecapRefresh_CooldownAnswers429(t *testing.T) {
	e := newRecapRefreshEnv(t)
	manager := recapClaims(e.tid, true, "pos.reports.view")
	business := e.key(recap.ScopeBusiness, uuid.Nil, 2025)
	e.cache(business, time.Minute)

	rec := e.post(manager, map[string]any{"year": 2025, "scope": "business"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d (%s), want 429 inside the 15 minute cooldown", rec.Code, rec.Body.String())
	}
	if secs, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || secs < 13*60 || secs > 14*60 {
		t.Fatalf("Retry-After %q, want about 14 minutes", rec.Header().Get("Retry-After"))
	}
	if !e.mr.Exists(business) {
		t.Fatalf("a refresh inside the cooldown dropped the cached recap")
	}

	e.cache(business, 20*time.Minute)
	if rec := e.post(manager, map[string]any{"year": 2025, "scope": "business"}); rec.Code != http.StatusAccepted {
		t.Fatalf("after the cooldown: status %d, want 202", rec.Code)
	}
	if e.mr.Exists(business) {
		t.Fatalf("an allowed refresh kept the cached recap")
	}
}

// The year and scope may come from the query string when the body leaves them out.
func TestRecapRefresh_QueryFallback(t *testing.T) {
	e := newRecapRefreshEnv(t)
	cashier := recapClaims(e.tid, false)
	mine := e.key(recap.ScopeStaff, uuid.MustParse(cashier.Subject), 2025)
	e.cache(mine, time.Hour)

	req := httptest.NewRequest(http.MethodPost, "/recap/refresh?year=2025&scope=staff", nil)
	ctx := authclient.ContextWithClaims(httpware.WithTenantID(req.Context(), e.tid.String()), cashier)
	rec := httptest.NewRecorder()
	e.h.Refresh(rec, req.WithContext(ctx))
	if rec.Code != http.StatusAccepted || e.mr.Exists(mine) {
		t.Fatalf("query refresh: status %d, cached still %v", rec.Code, e.mr.Exists(mine))
	}
	if rec := e.post(cashier, map[string]any{"year": 1999, "scope": "staff"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("a year out of range: status %d, want 400", rec.Code)
	}
}

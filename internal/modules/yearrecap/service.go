// Package yearrecap is pos-api's Year in Review: the business's year, one outlet's year, one
// cashier's own year, and one customer's own year for MarketFlow, in the shared httpware/recap
// shape.
//
// The numbers come from this service's own completed orders, loyalty transactions and till
// sessions, through SQL aggregates (queries.go) that follow the sales reports' rules. They are
// computed when asked and kept in Redis, a running year for the refresh cooldown and a finished
// year for a day, so there is no snapshot table and no job. A customer recap is not cached:
// MarketFlow asks once per contact and stores what it composes.
//
// A request never waits long: it waits WaitBudget for the computation and otherwise answers
// ErrBusy (the handler says 202 computing); the computation itself carries on under its own
// ComputeBudget and lands in the cache for the next read. At most MaxConcurrent computations
// run at once in one process, so a burst of cold years cannot flood the database.
package yearrecap

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Source names pos-api's cards in a combined recap.
const Source = "pos"

// finalCacheTTL keeps a finished year's recap. It only changes when an old sale is corrected,
// and the owner can refresh it after the cooldown.
const finalCacheTTL = 24 * time.Hour

// Units of the non-money cards.
const (
	unitOrders    = "orders"
	unitItems     = "items"
	unitCustomers = "customers"
	unitPoints    = "points"
	unitShifts    = "shifts"
	unitOutlets   = "outlets"
	unitVisits    = "visits"
	unitTimes     = "times"
)

// ErrBusy means the recap is still being computed (or this process is at its limit); the
// caller answers 202 and asks again shortly.
var ErrBusy = errors.New("yearrecap: the recap is still being computed")

// ErrRefreshTooSoon is returned inside the refresh cooldown.
var ErrRefreshTooSoon = errors.New("yearrecap: refreshed too recently")

// Options bound the work one request can start.
type Options struct {
	WaitBudget    time.Duration // how long a request waits for a computation
	ComputeBudget time.Duration // the longest one computation may run
	MaxConcurrent int           // computations running at once in this process
}

func (o Options) withDefaults() Options {
	if o.WaitBudget <= 0 {
		o.WaitBudget = 15 * time.Second
	}
	if o.ComputeBudget <= 0 {
		o.ComputeBudget = 45 * time.Second
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = 4
	}
	return o
}

// Service computes the recaps.
type Service struct {
	store    *Store
	accounts AccountResolver
	settings recap.OverrideStore
	cache    *sharedcache.Aside
	log      *zap.Logger
	opts     Options
	slots    chan struct{}
	now      func() time.Time
}

// NewService builds the service. A nil cache computes every time; nil settings mean the
// defaults and RECAP_DEFAULTS only.
func NewService(store *Store, accounts AccountResolver, settings recap.OverrideStore, cache *sharedcache.Aside, log *zap.Logger, opts Options) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	opts = opts.withDefaults()
	return &Service{
		store: store, accounts: accounts, settings: settings, cache: cache,
		log: log.Named("yearrecap"), opts: opts, slots: make(chan struct{}, opts.MaxConcurrent), now: time.Now,
	}
}

func cacheKey(tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) string {
	return sharedcache.Key("pos", "recap", string(scope), tenantID.String(), subject.String(), strconv.Itoa(year))
}

// Business returns the tenant's year, or nil when that year is not open.
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeBusiness, uuid.Nil, year)
}

// Outlet returns one outlet's year, or nil when that year is not open.
func (s *Service) Outlet(ctx context.Context, tenantID, outletID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeOutlet, outletID, year)
}

// Staff returns one cashier's own year, or nil when the year is not open or staff recaps are off.
func (s *Service) Staff(ctx context.Context, tenantID, userID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeStaff, userID, year)
}

// LauncherYear is the year the in-app banner promotes now, if any.
func (s *Service) LauncherYear(ctx context.Context, tenantID uuid.UUID) (int, bool) {
	return s.Settings(ctx, tenantID).LauncherYear(s.now())
}

// DefaultYear is the year a request without ?year= means: the launcher's year in season, else
// the running year.
func (s *Service) DefaultYear(ctx context.Context, tenantID uuid.UUID) int {
	st := s.Settings(ctx, tenantID)
	if y, ok := st.LauncherYear(s.now()); ok {
		return y
	}
	return st.CurrentYear(s.now())
}

type result struct {
	r   recap.Recap
	err error
}

func (s *Service) get(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) (*recap.Recap, error) {
	st := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) || (scope == recap.ScopeStaff && !st.StaffRecaps) {
		return nil, nil
	}
	w := st.Window(year, now)
	ttl := st.RefreshCooldown()
	if w.Final {
		ttl = finalCacheTTL
	}
	key := cacheKey(tenantID, scope, subject, year)
	done := make(chan result, 1)
	go func() {
		// Detached from the request so a slow year still lands in the cache after a 202.
		r, err := sharedcache.GetOrSet(context.WithoutCancel(ctx), s.cache, key, ttl, func(fctx context.Context) (recap.Recap, error) {
			return s.bounded(fctx, func(cctx context.Context) (recap.Recap, error) {
				return s.compute(cctx, tenantID, scope, subject, w, st, now)
			})
		})
		done <- result{r, err}
	}()
	timer := time.NewTimer(s.opts.WaitBudget)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		return &res.r, nil
	case <-timer.C:
		s.log.Warn("recap still computing after the wait budget",
			zap.String("tenant_id", tenantID.String()), zap.String("scope", string(scope)), zap.Int("year", year))
		return nil, ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// bounded runs one computation in a free slot under ComputeBudget, or answers ErrBusy at once
// when every slot is taken. An error is never cached, so the next read tries again.
func (s *Service) bounded(ctx context.Context, fn func(context.Context) (recap.Recap, error)) (recap.Recap, error) {
	select {
	case s.slots <- struct{}{}:
	default:
		return recap.Recap{}, ErrBusy
	}
	defer func() { <-s.slots }()
	cctx, cancel := context.WithTimeout(ctx, s.opts.ComputeBudget)
	defer cancel()
	return fn(cctx)
}

// Refresh drops a cached recap so the next read computes it again. Inside the cooldown it
// returns ErrRefreshTooSoon and how long to wait, so the button can never hammer the database.
func (s *Service) Refresh(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) (time.Duration, error) {
	st := s.Settings(ctx, tenantID)
	key := cacheKey(tenantID, scope, subject, year)
	if rdb := s.cache.Client(); rdb != nil {
		if raw, err := rdb.Get(ctx, key).Bytes(); err == nil {
			var cached recap.Recap
			if json.Unmarshal(raw, &cached) == nil {
				if ok, wait := recap.RefreshAllowed(cached.ComputedAt, st, s.now()); !ok {
					return wait, ErrRefreshTooSoon
				}
			}
		}
	}
	s.cache.Invalidate(ctx, key)
	return 0, nil
}

func (s *Service) compute(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, w recap.Window, st recap.Settings, now time.Time) (recap.Recap, error) {
	f := filter{tenant: tenantID, from: w.From, to: w.CoveredTo, exclude: st.ExcludeCategories}
	switch scope {
	case recap.ScopeOutlet:
		f.outlet = subject
	case recap.ScopeStaff:
		f.user = subject
	}
	t, err := s.store.totals(ctx, f)
	if err != nil {
		return recap.Recap{}, err
	}
	var b *recap.Builder
	if scope == recap.ScopeStaff {
		b, err = s.staffCards(ctx, f, t, w, st)
	} else if t.Orders > 0 {
		b, err = s.businessCards(ctx, scope, subject, f, t, w, st)
	}
	if err != nil {
		return recap.Recap{}, err
	}
	if b == nil {
		return empty(scope, subject, w, st, now), nil
	}
	r, err := b.Build(now)
	if errors.Is(err, recap.ErrNoActivity) {
		return empty(scope, subject, w, st, now), nil
	}
	return r, err
}

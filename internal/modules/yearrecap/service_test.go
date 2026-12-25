package yearrecap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// stubSettings hands back fixed layers (recap.OverrideStore).
type stubSettings struct{ platform, tenant string }

func (s stubSettings) Overrides(context.Context, uuid.UUID) (string, string, error) {
	return s.platform, s.tenant, nil
}

// hangingDB blocks every query until its context ends, like a database that has stopped
// answering, and counts the calls.
type hangingDB struct{ calls atomic.Int32 }

func (h *hangingDB) QueryContext(ctx context.Context, _ string, _ ...any) (*sql.Rows, error) {
	h.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h *hangingDB) QueryRowContext(context.Context, string, ...any) *sql.Row {
	h.calls.Add(1)
	panic("hangingDB: QueryRowContext is not expected in this test")
}

// noAccounts resolves every contact to nothing.
type noAccounts struct{}

func (noAccounts) Accounts(context.Context, uuid.UUID, uuid.UUID) ([]string, []string, error) {
	return nil, nil, nil
}

// testService is a service whose clock reads 24 December 2026, so 2026 is open (provisional
// from 1 December) and 2025 is final.
func testService(t *testing.T, db Querier, settings recap.OverrideStore, cache *sharedcache.Aside, opts Options) *Service {
	t.Helper()
	t.Setenv("RECAP_DEFAULTS", "")
	s := NewService(NewStore(db), noAccounts{}, settings, cache, nil, opts)
	s.now = func() time.Time { return time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC) }
	return s
}

func TestBoundedAnswersBusyWhenEverySlotIsTaken(t *testing.T) {
	s := testService(t, &hangingDB{}, nil, nil, Options{MaxConcurrent: 1})
	s.slots <- struct{}{} // another computation holds the only slot
	ran := false
	_, err := s.bounded(context.Background(), func(context.Context) (recap.Recap, error) {
		ran = true
		return recap.Recap{}, nil
	})
	if !errors.Is(err, ErrBusy) || ran {
		t.Fatalf("a full process must answer ErrBusy at once without computing, got err=%v ran=%v", err, ran)
	}
}

func TestBoundedStopsAtTheComputeBudget(t *testing.T) {
	s := testService(t, &hangingDB{}, nil, nil, Options{ComputeBudget: 20 * time.Millisecond})
	start := time.Now()
	_, err := s.bounded(context.Background(), func(ctx context.Context) (recap.Recap, error) {
		<-ctx.Done()
		return recap.Recap{}, ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the compute budget to cut the work off, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the compute budget did not bound the work")
	}
	if len(s.slots) != 0 {
		t.Fatalf("the slot was not given back")
	}
}

// A database that hangs must not hold the request: it answers ErrBusy (202) after the wait
// budget, and the detached computation still ends at its own budget.
func TestGetGivesUpAfterTheWaitBudget(t *testing.T) {
	db := &hangingDB{}
	s := testService(t, db, nil, nil, Options{WaitBudget: 30 * time.Millisecond, ComputeBudget: 300 * time.Millisecond})
	start := time.Now()
	r, err := s.Business(context.Background(), uuid.New(), 2026)
	if !errors.Is(err, ErrBusy) || r != nil {
		t.Fatalf("want ErrBusy after the wait budget, got r=%v err=%v", r, err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the request waited %s, longer than its budget", took)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(s.slots) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(s.slots) != 0 {
		t.Fatalf("the detached computation outlived its compute budget")
	}
}

func TestClosedYearIsNilWithoutTouchingTheDatabase(t *testing.T) {
	db := &hangingDB{}
	s := testService(t, db, nil, nil, Options{})
	s.now = func() time.Time { return time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC) } // before 1 December
	tid := uuid.New()
	if r, err := s.Business(context.Background(), tid, 2026); r != nil || err != nil {
		t.Fatalf("a running year before the provisional date is not open, got r=%v err=%v", r, err)
	}
	if r, err := s.Business(context.Background(), tid, 2027); r != nil || err != nil {
		t.Fatalf("a future year is not open, got r=%v err=%v", r, err)
	}
	if r, err := s.Customer(context.Background(), tid, uuid.New(), 2026); r != nil || err != nil {
		t.Fatalf("a customer recap of a closed year is nil, got r=%v err=%v", r, err)
	}
	if n := db.calls.Load(); n != 0 {
		t.Fatalf("a closed year ran %d queries", n)
	}
}

func TestStaffRecapsCanBeSwitchedOff(t *testing.T) {
	db := &hangingDB{}
	s := testService(t, db, stubSettings{tenant: `{"staff_recaps": false}`}, nil, Options{})
	if r, err := s.Staff(context.Background(), uuid.New(), uuid.New(), 2025); r != nil || err != nil {
		t.Fatalf("staff recaps are off for this tenant, got r=%v err=%v", r, err)
	}
	if db.calls.Load() != 0 {
		t.Fatalf("a switched-off staff recap ran queries")
	}
}

func TestCustomerWithoutAccountsIsNil(t *testing.T) {
	db := &hangingDB{}
	s := testService(t, db, nil, nil, Options{})
	if r, err := s.Customer(context.Background(), uuid.New(), uuid.New(), 2025); r != nil || err != nil {
		t.Fatalf("a contact with no loyalty account has no recap, got r=%v err=%v", r, err)
	}
	if db.calls.Load() != 0 {
		t.Fatalf("a contact without accounts ran order queries")
	}
}

// The layers as the Ent store hands them to recap.Resolve: the platform row, then the tenant's
// timezone folded under the tenant's row.
func TestSettingsLayers(t *testing.T) {
	store := NewEntSettingsStore(nil, nil)
	id := uuid.New()
	cases := []struct {
		name              string
		platform, row, tz string
		want              func(recap.Settings) bool
	}{
		{"platform row over the defaults", `{"label": "Mwaka Wetu", "top_list_size": 3}`, "", "",
			func(s recap.Settings) bool { return s.Label == "Mwaka Wetu" && s.TopListSize == 3 }},
		{"tenant timezone over the platform row", `{"timezone": "Africa/Lagos"}`, "", "Africa/Kampala",
			func(s recap.Settings) bool { return s.Timezone == "Africa/Kampala" }},
		{"tenant row over the tenant timezone", "", `{"timezone": "Africa/Kigali"}`, "Africa/Kampala",
			func(s recap.Settings) bool { return s.Timezone == "Africa/Kigali" }},
		{"tenant row keeps the platform keys it does not set", `{"top_list_size": 7}`, `{"label": "Our year"}`, "Africa/Kampala",
			func(s recap.Settings) bool {
				return s.TopListSize == 7 && s.Label == "Our year" && s.Timezone == "Africa/Kampala"
			}},
		{"a broken platform row is skipped", `{"label":`, `{"top_list_size": 4}`, "",
			func(s recap.Settings) bool { return s.Label == recap.Defaults().Label && s.TopListSize == 4 }},
		{"a broken tenant row keeps the tenant timezone", `{"label": "Mwaka Wetu"}`, `{"label":`, "Africa/Kampala",
			func(s recap.Settings) bool { return s.Label == "Mwaka Wetu" && s.Timezone == "Africa/Kampala" }},
		{"an unknown tenant timezone is skipped", "", "", "Mars/Olympus",
			func(s recap.Settings) bool { return s.Timezone == recap.Defaults().Timezone }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			layers := stubSettings{platform: c.platform, tenant: store.withTenantTimezone(id, c.row, c.tz)}
			s := testService(t, &hangingDB{}, layers, nil, Options{})
			if got := s.Settings(context.Background(), id); !c.want(got) {
				t.Fatalf("unexpected settings: %+v", got)
			}
		})
	}
}

// Refresh inside the cooldown keeps the cached recap and says how long to wait; after the
// cooldown it drops the entry so the next read computes again.
func TestRefreshCooldown(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	s := testService(t, &hangingDB{}, nil, sharedcache.New(rdb, nil), Options{})
	ctx := context.Background()
	tid := uuid.New()
	key := cacheKey(tid, recap.ScopeBusiness, uuid.Nil, 2026)

	put := func(age time.Duration) {
		raw, _ := json.Marshal(recap.Recap{Scope: recap.ScopeBusiness, Year: 2026, ComputedAt: s.now().Add(-age)})
		if err := mr.Set(key, string(raw)); err != nil {
			t.Fatal(err)
		}
	}

	put(time.Minute)
	wait, err := s.Refresh(ctx, tid, recap.ScopeBusiness, uuid.Nil, 2026)
	if !errors.Is(err, ErrRefreshTooSoon) {
		t.Fatalf("a refresh one minute after computing must be refused, got %v", err)
	}
	if wait != 14*time.Minute {
		t.Fatalf("want 14m left of the 15m cooldown, got %s", wait)
	}
	if !mr.Exists(key) {
		t.Fatalf("a refused refresh dropped the cached recap")
	}

	put(20 * time.Minute)
	if _, err := s.Refresh(ctx, tid, recap.ScopeBusiness, uuid.Nil, 2026); err != nil {
		t.Fatalf("a refresh after the cooldown is allowed, got %v", err)
	}
	if mr.Exists(key) {
		t.Fatalf("an allowed refresh kept the cached recap")
	}

	// Nothing cached yet: the refresh is allowed and harmless.
	if _, err := s.Refresh(ctx, tid, recap.ScopeBusiness, uuid.Nil, 2026); err != nil {
		t.Fatalf("a refresh with nothing cached is allowed, got %v", err)
	}
}

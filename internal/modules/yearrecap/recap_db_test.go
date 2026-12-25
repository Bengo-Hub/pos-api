package yearrecap

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/salesagg"
)

func cardsByKey(r *recap.Recap) map[string]recap.Card {
	out := map[string]recap.Card{}
	for _, c := range r.Cards {
		out[c.Key] = c
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.005 }

func wantCard(t *testing.T, cards map[string]recap.Card, key string, value float64, label string) {
	t.Helper()
	c, ok := cards[key]
	if !ok {
		t.Errorf("card %q missing", key)
		return
	}
	if !near(c.Value, value) || (label != "" && c.Label != label) {
		t.Errorf("card %q = %v %q, want %v %q", key, c.Value, c.Label, value, label)
	}
}

func wantNoCard(t *testing.T, cards map[string]recap.Card, key string) {
	t.Helper()
	if _, ok := cards[key]; ok {
		t.Errorf("card %q should be absent", key)
	}
}

// TestYearRecapFromSQL runs every scope over one seeded tenant: 2025 seen on 15 January 2026.
func TestYearRecapFromSQL(t *testing.T) {
	db, client := openRecapDB(t)
	ctx := context.Background()
	f := seedFixture(t, ctx, client)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	svc := NewService(NewStore(db), NewEntAccountResolver(client), NewEntSettingsStore(client, nil), sharedcache.New(rdb, nil), nil, Options{})
	svc.now = func() time.Time { return nbo(2026, 1, 15, 9, 0) }
	t.Setenv("RECAP_DEFAULTS", "")

	t.Cleanup(func() {
		// A finished year stays a day; a customer recap is never cached.
		if ttl := mr.TTL(cacheKey(f.tenant, recap.ScopeBusiness, uuid.Nil, 2025)); ttl != finalCacheTTL {
			t.Errorf("a final business recap should be cached for %s, got %s", finalCacheTTL, ttl)
		}
		for _, k := range mr.Keys() {
			if strings.Contains(k, string(recap.ScopeCustomer)) {
				t.Errorf("a customer recap was cached under %q", k)
			}
		}
	})

	t.Run("business", func(t *testing.T) {
		r, err := svc.Business(ctx, f.tenant, 2025)
		if err != nil || r == nil {
			t.Fatalf("business recap: r=%v err=%v", r, err)
		}
		if r.Label != "Our year" || !r.Final || r.Year != 2025 {
			t.Fatalf("settings layers or window wrong: label=%q final=%v year=%d", r.Label, r.Final, r.Year)
		}
		cards := cardsByKey(r)
		wantCard(t, cards, "revenue", 3500, "")
		wantCard(t, cards, "orders", 7, "")
		wantCard(t, cards, "avg_ticket", 3500.0/6, "")
		wantCard(t, cards, "best_day", 1500, recap.DateLabel(time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC), "en"))
		wantCard(t, cards, "best_month", 1500, recap.MonthLabel(time.March, "en"))
		wantCard(t, cards, "busiest_hour", 4, recap.HourLabel(18, "en"))
		wantCard(t, cards, "busiest_weekday", 3, recap.WeekdayLabel(time.Monday, "en"))
		wantCard(t, cards, "top_category", 5, "Drinks")
		wantCard(t, cards, "new_customers", 2, "")
		wantCard(t, cards, "returning_customers", 1, "")
		wantCard(t, cards, "points_issued", 72, "")
		wantCard(t, cards, "outlets_active", 2, "")
		wantCard(t, cards, "growth_revenue", 3500, "")
		if g := cards["growth_revenue"]; g.ChangePct == nil || !near(*g.ChangePct, 250) {
			t.Errorf("growth against 2024 should be +250%%, got %v", g.ChangePct)
		}

		top := cards["top_items"]
		if len(top.Items) != 3 {
			t.Fatalf("the platform row caps lists at 3, got %d items", len(top.Items))
		}
		for i, want := range []struct {
			sku string
			qty float64
		}{{"SKU-A", 5}, {"SKU-C", 3}, {"SKU-B", 2}} {
			if top.Items[i].Label != "Item "+want.sku || !near(top.Items[i].Value, want.qty) {
				t.Errorf("top item %d = %q %v, want %s %v", i, top.Items[i].Label, top.Items[i].Value, want.sku, want.qty)
			}
		}

		// The unnamed cashier is left out, never shown as an id.
		staff := cards["top_staff"]
		if len(staff.Items) != 1 || staff.Items[0].Label != "Amina Otieno" || !near(staff.Items[0].Value, 2300) || !staff.Items[0].Person {
			t.Fatalf("top staff = %+v", staff.Items)
		}

		reconcileWithGo(t, ctx, client, f, r)
	})

	t.Run("outlet", func(t *testing.T) {
		r, err := svc.Outlet(ctx, f.tenant, f.outlet2, 2025)
		if err != nil || r == nil {
			t.Fatalf("outlet recap: r=%v err=%v", r, err)
		}
		if r.SubjectID != f.outlet2.String() {
			t.Fatalf("subject = %q", r.SubjectID)
		}
		cards := cardsByKey(r)
		wantCard(t, cards, "revenue", 1200, "")
		wantCard(t, cards, "orders", 1, "")
		wantCard(t, cards, "points_issued", 12, "")
		wantNoCard(t, cards, "outlets_active")
		wantNoCard(t, cards, "top_staff")
	})

	t.Run("staff", func(t *testing.T) {
		r, err := svc.Staff(ctx, f.tenant, f.cashier, 2025)
		if err != nil || r == nil {
			t.Fatalf("staff recap: r=%v err=%v", r, err)
		}
		cards := cardsByKey(r)
		wantCard(t, cards, "staff_orders", 6, "")
		wantCard(t, cards, "staff_revenue", 2300, "")
		wantCard(t, cards, "staff_top_item", 5, "Item SKU-A")
		wantCard(t, cards, "staff_shifts", 2, "")
		if len(r.Cards) != 4 {
			t.Errorf("a staff recap has only the cashier's own cards, got %d", len(r.Cards))
		}
	})

	t.Run("staff with no sales this year", func(t *testing.T) {
		r, err := svc.Staff(ctx, f.tenant, uuid.New(), 2025)
		if err != nil || r == nil {
			t.Fatalf("an idle cashier still gets an empty recap: r=%v err=%v", r, err)
		}
		if len(r.Cards) != 0 || len(r.Missing) != 1 || r.Missing[0].Reason != "no_activity" {
			t.Fatalf("want an empty recap marked no_activity, got %+v", r)
		}
	})

	t.Run("customer", func(t *testing.T) {
		r, err := svc.Customer(ctx, f.tenant, f.contact, 2025)
		if err != nil || r == nil {
			t.Fatalf("customer recap: r=%v err=%v", r, err)
		}
		cards := cardsByKey(r)
		wantCard(t, cards, "visits", 3, "")
		wantCard(t, cards, "spend", 1800, "")
		wantCard(t, cards, "favourite_item", 5, "Item SKU-A")
		wantCard(t, cards, "favourite_time", 3, recap.HourLabel(18, "en"))
		wantCard(t, cards, "first_visit", 0, recap.DateLabel(nbo(2025, 3, 10, 0, 0), "en"))
		wantCard(t, cards, "points_earned", 60, "")
		assertNoPII(t, r)
	})

	t.Run("customer under the visit minimum", func(t *testing.T) {
		if r, err := svc.Customer(ctx, f.tenant, f.light, 2025); r != nil || err != nil {
			t.Fatalf("one visit is under min_customer_visits, got r=%v err=%v", r, err)
		}
		if r, err := svc.Customer(ctx, f.tenant, uuid.New(), 2025); r != nil || err != nil {
			t.Fatalf("an unknown contact has no recap, got r=%v err=%v", r, err)
		}
	})

	t.Run("launcher", func(t *testing.T) {
		if y, ok := svc.LauncherYear(ctx, f.tenant); !ok || y != 2025 {
			t.Fatalf("mid January promotes the year just ended, got %d %v", y, ok)
		}
	})
}

// reconcileWithGo checks the SQL window against the Go reporting rule (orders.EffectiveOrderDate
// on completed sales), the rule SalesSummary and the other reports apply.
func reconcileWithGo(t *testing.T, ctx context.Context, client *ent.Client, f fixture, r *recap.Recap) {
	t.Helper()
	all := client.POSOrder.Query().Where(posorder.TenantID(f.tenant), posorder.Status(salesagg.CompletedStatus)).AllX(ctx)
	var count int
	var kes float64
	for _, o := range all {
		d := orders.EffectiveOrderDate(o)
		if d.Before(r.PeriodFrom) || !d.Before(r.CoveredTo) {
			continue
		}
		count++
		if o.Currency == "KES" {
			kes += o.TotalAmount
		}
	}
	cards := cardsByKey(r)
	if !near(cards["orders"].Value, float64(count)) || !near(cards["revenue"].Value, kes) {
		t.Fatalf("SQL recap (orders %v, revenue %v) differs from the Go rule (orders %d, revenue %v)",
			cards["orders"].Value, cards["revenue"].Value, count, kes)
	}
}

// assertNoPII fails when a customer recap carries the customer's phone or name, another
// person's name, or any item marked as a person.
func assertNoPII(t *testing.T, r *recap.Recap) {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, banned := range []string{"712345678", "0700000002", "Jane", "Wanjiku", "Amina", "Otieno", "Brian"} {
		if strings.Contains(body, banned) {
			t.Errorf("customer recap leaks %q: %s", banned, body)
		}
	}
	for _, c := range r.Cards {
		for _, it := range c.Items {
			if it.Person {
				t.Errorf("card %q names a person", c.Key)
			}
		}
	}
}

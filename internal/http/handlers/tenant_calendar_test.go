package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
)

// nairobi builds a time on the tenant's clock.
func nairobi(y int, m time.Month, d, hour, min, sec, nsec int) time.Time {
	return time.Date(y, m, d, hour, min, sec, nsec, loadLocation(""))
}

func TestQueryRange_DaysAreTheTenantsDays(t *testing.T) {
	loc := loadLocation("")
	fallback := nairobi(2026, 1, 1, 0, 0, 0, 0)
	r := httptest.NewRequest(http.MethodGet, "/?from=2026-12-01&to=2026-12-31", nil)
	from, to := queryRange(r, "from", "to", loc, fallback, fallback)
	if !from.Equal(time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)) {
		t.Errorf("from = %s", from)
	}
	// The next midnight less the smallest step PostgreSQL stores, so it never rounds into January.
	if want := nairobi(2027, 1, 1, 0, 0, 0, 0).Add(-time.Microsecond); !to.Equal(want) {
		t.Errorf("to = %s, want %s", to, want)
	}

	r = httptest.NewRequest(http.MethodGet, "/?from=2026-12-01T10:00:00Z&to=nonsense", nil)
	from, to = queryRange(r, "from", "to", loc, fallback, fallback)
	if !from.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) || !to.Equal(fallback) {
		t.Errorf("an exact time stays as given and a bad value keeps the default: %s to %s", from, to)
	}
}

// Without dates a report covers this calendar month, never the last 30 days: a month total must not
// drop on a day with sales because a day of last month fell out of the window.
func TestParseDateRange_DefaultsToThisMonth(t *testing.T) {
	loc := loadLocation("")
	from, to := parseDateRange(httptest.NewRequest(http.MethodGet, "/", nil), loc)
	now := time.Now().In(loc)
	if !from.Equal(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)) || to.Sub(now).Abs() > time.Minute {
		t.Errorf("range = %s to %s", from, to)
	}
}

func TestSummaryWindows(t *testing.T) {
	loc := loadLocation("")
	now := nairobi(2026, 12, 31, 14, 30, 0, 0)
	day := func(m time.Month, d int) time.Time { return nairobi(2026, m, d, 0, 0, 0, 0) }
	end := func(m time.Month, d int) time.Time { return day(m, d).AddDate(0, 0, 1).Add(-time.Microsecond) }

	for name, tc := range map[string]struct {
		query      string
		from, to   time.Time
		pfrom, pto time.Time
	}{
		"no dates: today so far against yesterday": {"", day(12, 31), now, day(12, 30), day(12, 31)},
		"the caller names the month before":        {"from=2026-12-01&to=2026-12-31&compare_from=2026-11-01&compare_to=2026-11-30", day(12, 1), end(12, 31), day(11, 1), end(11, 30)},
		"otherwise as many days just before":       {"from=2026-12-08&to=2026-12-14", day(12, 8), end(12, 14), day(12, 1), end(12, 7)},
		"dates the wrong way round give one day":   {"from=2026-12-08&to=2026-12-01", day(12, 8), end(12, 8), day(12, 7), end(12, 7)},
		"only an end: from the start of today":     {"to=2026-12-31", day(12, 31), end(12, 31), day(12, 30), end(12, 30)},
	} {
		t.Run(name, func(t *testing.T) {
			f, to, pf, pt := summaryWindows(httptest.NewRequest(http.MethodGet, "/?"+tc.query, nil), loc, now)
			if !f.Equal(tc.from) || !to.Equal(tc.to) || !pf.Equal(tc.pfrom) || !pt.Equal(tc.pto) {
				t.Errorf("got %s to %s against %s to %s", f, to, pf, pt)
			}
		})
	}
}

// seedDecember puts four sales on the edges of December 2026: half an hour into the 1st, one moved
// to the 5th, one in the last half second of the 31st, and one just after New Year.
func seedDecember(t *testing.T, client *ent.Client, tid, outlet uuid.UUID) {
	t.Helper()
	moved := nairobi(2026, 12, 5, 0, 0, 0, 0)
	for _, s := range []dueSeed{
		{total: 100, paid: 100, created: nairobi(2026, 12, 1, 0, 30, 0, 0)},
		{total: 200, paid: 200, created: nairobi(2026, 12, 9, 12, 0, 0, 0), businessDate: &moved},
		{total: 400, paid: 400, created: nairobi(2026, 12, 31, 23, 59, 59, 500_000_000)},
		{total: 800, paid: 800, created: nairobi(2027, 1, 1, 0, 0, 0, 0)},
	} {
		s.outlet, s.status = outlet, "completed"
		seedDueOrder(t, client, tid, s)
	}
}

func TestDailyBreakdown_BucketsByTheTenantsDay(t *testing.T) {
	h, client := newReportsTestHandler(t)
	tid, outlet := uuid.New(), uuid.New()
	seedDecember(t, client, tid, outlet)

	rows := func(query string) map[string]float64 {
		t.Helper()
		rec := httptest.NewRecorder()
		h.DailyBreakdown(rec, reportsRequest(t, tid, &outlet, query))
		var list []struct {
			Date    string  `json:"date"`
			Revenue float64 `json:"revenue"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d, %v: %s", rec.Code, err, rec.Body.String())
		}
		out := map[string]float64{}
		for _, r := range list {
			out[r.Date] = r.Revenue
		}
		return out
	}

	days := rows("from=2026-12-01&to=2026-12-31")
	if len(days) != 31 || days["2026-12-01"] != 100 || days["2026-12-05"] != 200 || days["2026-12-31"] != 400 {
		t.Errorf("%d days, %v", len(days), days)
	}
	if _, extra := days["2026-11-30"]; extra {
		t.Error("December starts on 30 November")
	}
	if months := rows("from=2026-12-01&to=2026-12-31&granularity=month"); len(months) != 1 || months["2026-12-01"] != 700 {
		t.Errorf("months = %v", months)
	}
}

func TestExportDailyReport_RowsAreTheTenantsDays(t *testing.T) {
	h, client := newReportsTestHandler(t)
	tid, outlet := uuid.New(), uuid.New()
	seedDecember(t, client, tid, outlet)

	rec := httptest.NewRecorder()
	h.ExportDailyReport(rec, reportsRequest(t, tid, &outlet, "from=2026-12-01&to=2026-12-31"))
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if rec.Code != http.StatusOK || len(lines) < 32 || !strings.HasPrefix(lines[1], "2026-12-01,1,") ||
		!strings.HasPrefix(lines[5], "2026-12-05,1,") || !strings.HasPrefix(lines[31], "2026-12-31,1,") {
		t.Errorf("status %d:\n%s", rec.Code, rec.Body.String())
	}
}

// The close of day adds up one outlet's own day: a refund of another shop is not its money.
func TestCloseDay_OwnRefundsAndOwnDay(t *testing.T) {
	client := openSQLiteTestClient(t, "close_day")
	ctx := context.Background()
	tid := client.Tenant.Create().SetID(uuid.New()).SetName("Demo").SetSlug("demo").SaveX(ctx).ID
	outlet := client.Outlet.Create().SetTenantID(tid).SetTenantSlug("demo").SetCode("MAIN").SetName("Main").
		SetUseCase("retail").SaveX(ctx).ID
	now := time.Now().In(loadLocation(""))
	mine := seedDueOrder(t, client, tid, dueSeed{outlet: outlet, status: "completed", total: 1000, paid: 1000, created: now})
	otherOutlet := seedDueOrder(t, client, tid, dueSeed{outlet: uuid.New(), status: "completed", total: 500, paid: 500, created: now})
	otherTenant := seedDueOrder(t, client, uuid.New(), dueSeed{outlet: uuid.New(), status: "completed", total: 700, paid: 700, created: now})
	seedDueOrder(t, client, tid, dueSeed{outlet: outlet, status: "completed", total: 9000, paid: 9000, created: now.AddDate(0, 0, -1)})
	for order, amount := range map[uuid.UUID]float64{mine.ID: 50, otherOutlet.ID: 60, otherTenant.ID: 70} {
		client.POSRefund.Create().SetOrderID(order).SetAmount(amount).SetOccurredAt(now).SaveX(ctx)
	}
	for opened, cash := range map[time.Time]float64{startOfDayIn(now, now.Location()): 300, now.AddDate(0, 0, -1): 4000} {
		client.CashDrawer.Create().SetTenantID(tid).SetOutletID(outlet).SetDeviceID(uuid.New()).
			SetStartingCash(cash).SetOpenedAt(opened).SaveX(ctx)
	}

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"cash_actual":1250}`))
	rc := chi.NewRouteContext()
	rc.URLParams.Add("outletID", outlet.String())
	reqCtx := context.WithValue(httpware.WithTenantID(req.Context(), tid.String()), chi.RouteCtxKey, rc)
	rec := httptest.NewRecorder()
	NewDailyClosingHandler(zap.NewNop(), client).CloseDay(rec, req.WithContext(reqCtx))

	var out struct {
		Breakdown map[string]float64 `json:"breakdown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d, %v: %s", rec.Code, err, rec.Body.String())
	}
	if b := out.Breakdown; b["cash_sales"] != 1000 || b["refunds"] != 50 || b["starting_cash"] != 300 || b["variance"] != 0 {
		t.Errorf("breakdown = %v", b)
	}
	if got := client.DailyClosing.Query().OnlyX(ctx).BusinessDate.UTC().Format(time.DateOnly); got != now.Format(time.DateOnly) {
		t.Errorf("closed %s, want %s", got, now.Format(time.DateOnly))
	}
}

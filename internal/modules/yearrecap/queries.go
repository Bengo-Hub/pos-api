package yearrecap

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/modules/salesagg"
)

// Every query reads completed orders only, dated by their effective date exactly as the sales
// reports are (salesagg.EffectiveIn), over the tenant's date indexes. Nothing loads orders into
// memory: each query returns at most a few hundred grouped rows.

// Querier is the part of *sql.DB the store needs (the read replica in production).
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store runs the recap's SQL.
type Store struct{ db Querier }

// NewStore wraps the database handle.
func NewStore(db Querier) *Store { return &Store{db: db} }

// filter selects the completed orders of one tenant in a span, optionally of one outlet, one
// cashier or one customer.
type filter struct {
	tenant   uuid.UUID
	from, to time.Time
	outlet   uuid.UUID
	user     uuid.UUID
	phones   []string // customer phone spellings
	accounts []string // customer loyalty account ids
	exclude  []string // lower-cased categories left out of the rankings (recap.Settings.ExcludeCategories)
}

// query collects the bound arguments of one statement.
type query struct{ args []any }

func (q *query) bind(v any) string {
	q.args = append(q.args, v)
	return "$" + strconv.Itoa(len(q.args))
}

// where renders the filter on the orders alias a. With before set, the span is everything
// before f.from instead of [from, to).
func (q *query) where(a string, f filter, before bool) string {
	var b strings.Builder
	b.WriteString(a + ".tenant_id = " + q.bind(f.tenant))
	b.WriteString(" AND " + a + ".status = '" + salesagg.CompletedStatus + "'")
	if before {
		b.WriteString(" AND " + salesagg.EffectiveBefore(a, q.bind(f.from)))
	} else {
		from := q.bind(f.from)
		b.WriteString(" AND " + salesagg.EffectiveIn(a, from, q.bind(f.to)))
	}
	if f.outlet != uuid.Nil {
		b.WriteString(" AND " + a + ".outlet_id = " + q.bind(f.outlet))
	}
	if f.user != uuid.Nil {
		b.WriteString(" AND " + a + ".user_id = " + q.bind(f.user))
	}
	if f.phones != nil || f.accounts != nil {
		tenant := q.bind(f.tenant)
		b.WriteString(" AND (" + a + ".customer_phone = ANY(" + q.bind(nonNil(f.phones)) + "::text[])" +
			" OR " + a + ".id IN (SELECT lt.order_id FROM loyalty_transactions lt WHERE lt.tenant_id = " + tenant +
			" AND lt.account_id = ANY(" + q.bind(nonNil(f.accounts)) + "::text[]::uuid[]) AND lt.order_id IS NOT NULL))")
	}
	return b.String()
}

// ranksAsProduct keeps the lines a ranking counts: charged lines only, so free sides and
// supplies (non_billable, or a price of 0) never top the list, and none from an excluded
// category such as packaging.
func (q *query) ranksAsProduct(l string, f filter) string {
	return l + ".unit_price > 0 AND (" + l + ".metadata->>'non_billable') IS DISTINCT FROM 'true'" +
		" AND lower(coalesce(" + l + ".category, '')) <> ALL(" + q.bind(nonNil(f.exclude)) + "::text[])"
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// totals are the order counts and revenue of a span. Money is summed in one currency only (the
// one with the most revenue), so a card never adds two currencies together.
type totals struct {
	Orders      int
	Outlets     int
	Currency    string
	MainOrders  int
	MainRevenue float64
	First       time.Time
}

func (s *Store) totals(ctx context.Context, f filter) (totals, error) {
	var t totals
	q := &query{}
	rows, err := s.db.QueryContext(ctx, `
SELECT o.currency, count(*), coalesce(sum(o.total_amount), 0), count(DISTINCT o.outlet_id), min(`+salesagg.EffectiveDate("o")+`)
FROM pos_orders o
WHERE `+q.where("o", f, false)+`
GROUP BY o.currency
ORDER BY 3 DESC, 1`, q.args...)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for rows.Next() {
		var cur string
		var n, outlets int
		var revenue float64
		var first time.Time
		if err := rows.Scan(&cur, &n, &revenue, &outlets, &first); err != nil {
			return t, err
		}
		t.Orders += n
		if outlets > t.Outlets {
			t.Outlets = outlets
		}
		if t.Currency == "" && cur != "" && revenue > 0 {
			t.Currency, t.MainOrders, t.MainRevenue = cur, n, revenue
		}
		if t.First.IsZero() || first.Before(t.First) {
			t.First = first
		}
	}
	return t, rows.Err()
}

// peaks are the best day and month by revenue in the main currency, and the busiest hour and
// weekday by orders, all in the tenant's timezone. Day, month and weekday follow the effective
// date; the hour follows the till time, since a business_date move changes the day only.
type peaks struct {
	BestDay        time.Time
	BestDayRevenue float64
	BestMonth      time.Month
	BestMonthRev   float64
	BusiestHour    int
	HourOrders     int
	BusiestWeekday time.Weekday
	WeekdayOrders  int
}

func (s *Store) peaks(ctx context.Context, f filter, tz, currency string) (peaks, error) {
	var p peaks
	q := &query{}
	where := q.where("o", f, false)
	tzPH, curPH := q.bind(tz)+"::text", q.bind(currency)
	eff, ring := salesagg.EffectiveDate("o"), salesagg.RingTime("o")
	rows, err := s.db.QueryContext(ctx, `
SELECT d, m, h, w, count(*), coalesce(sum(total_amount) FILTER (WHERE currency = `+curPH+`), 0)
FROM (SELECT to_char(`+eff+` AT TIME ZONE `+tzPH+`, 'YYYY-MM-DD') AS d,
             extract(month FROM `+eff+` AT TIME ZONE `+tzPH+`)::int AS m,
             extract(hour FROM `+ring+` AT TIME ZONE `+tzPH+`)::int AS h,
             extract(dow FROM `+eff+` AT TIME ZONE `+tzPH+`)::int AS w,
             o.total_amount, o.currency
      FROM pos_orders o
      WHERE `+where+`) x
GROUP BY GROUPING SETS ((d), (m), (h), (w))
ORDER BY d, m, h, w`, q.args...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var d sql.NullString
		var m, h, w sql.NullInt64
		var n int
		var revenue float64
		if err := rows.Scan(&d, &m, &h, &w, &n, &revenue); err != nil {
			return p, err
		}
		switch {
		case d.Valid:
			if revenue > p.BestDayRevenue {
				if day, err := time.Parse("2006-01-02", d.String); err == nil {
					p.BestDay, p.BestDayRevenue = day, revenue
				}
			}
		case m.Valid:
			if revenue > p.BestMonthRev {
				p.BestMonth, p.BestMonthRev = time.Month(m.Int64), revenue
			}
		case h.Valid:
			if n > p.HourOrders {
				p.BusiestHour, p.HourOrders = int(h.Int64), n
			}
		case w.Valid:
			if n > p.WeekdayOrders {
				p.BusiestWeekday, p.WeekdayOrders = time.Weekday(w.Int64), n
			}
		}
	}
	return p, rows.Err()
}

// ranked is one row of a ranking: a label (an item, a category, a person) and its value.
type ranked struct {
	Key   string
	Label string
	Value float64
}

// topItems ranks charged SKUs by units sold after voids, highest first (ranksAsProduct).
func (s *Store) topItems(ctx context.Context, f filter, limit int) ([]ranked, error) {
	q := &query{}
	qty := salesagg.ActiveQty("l")
	return s.rank(ctx, `
SELECT l.sku, max(l.name), sum(`+qty+`) AS qty
FROM pos_order_lines l
JOIN pos_orders o ON o.id = l.order_id
WHERE `+q.where("o", f, false)+` AND `+q.ranksAsProduct("l", f)+`
GROUP BY l.sku
HAVING sum(`+qty+`) > 0
ORDER BY qty DESC, l.sku
LIMIT `+q.bind(limit), q.args)
}

// topCategory is the category with the most charged units sold after voids (uncategorised
// lines skipped, ranksAsProduct applied).
func (s *Store) topCategory(ctx context.Context, f filter) ([]ranked, error) {
	q := &query{}
	qty := salesagg.ActiveQty("l")
	return s.rank(ctx, `
SELECT l.category, l.category, sum(`+qty+`) AS qty
FROM pos_order_lines l
JOIN pos_orders o ON o.id = l.order_id
WHERE `+q.where("o", f, false)+` AND coalesce(l.category, '') <> '' AND `+q.ranksAsProduct("l", f)+`
GROUP BY l.category
HAVING sum(`+qty+`) > 0
ORDER BY qty DESC, l.category
LIMIT 1`, q.args)
}

// topStaff ranks cashiers by revenue in the main currency. Labels are filled in by staffNames.
func (s *Store) topStaff(ctx context.Context, f filter, currency string, limit int) ([]ranked, error) {
	q := &query{}
	where := q.where("o", f, false)
	return s.rank(ctx, `
SELECT o.user_id::text, '', coalesce(sum(o.total_amount) FILTER (WHERE o.currency = `+q.bind(currency)+`), 0) AS rev
FROM pos_orders o
WHERE `+where+`
GROUP BY o.user_id
ORDER BY rev DESC, 1
LIMIT `+q.bind(limit), q.args)
}

func (s *Store) rank(ctx context.Context, stmt string, args []any) ([]ranked, error) {
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ranked
	for rows.Next() {
		var r ranked
		var label sql.NullString
		if err := rows.Scan(&r.Key, &label, &r.Value); err != nil {
			return nil, err
		}
		r.Label = label.String
		out = append(out, r)
	}
	return out, rows.Err()
}

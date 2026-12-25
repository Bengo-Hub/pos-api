package yearrecap

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

// staffNames are the full names of the given cashiers (orders carry the auth user id, which
// may be a users row's id or its auth_service_user_id). Emails are never used as a label.
func (s *Store) staffNames(ctx context.Context, tenantID uuid.UUID, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	// Ids travel as text[] and are cast in SQL: pgx cannot bind a []string to a uuid[] directly.
	rows, err := s.db.QueryContext(ctx, `
SELECT id::text, coalesce(auth_service_user_id::text, ''), coalesce(full_name, '')
FROM users
WHERE tenant_id = $1 AND (id = ANY($2::text[]::uuid[]) OR auth_service_user_id = ANY($2::text[]::uuid[]))`, tenantID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, authID, name string
		if err := rows.Scan(&id, &authID, &name); err != nil {
			return nil, err
		}
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		out[id] = name
		if authID != "" {
			out[authID] = name
		}
	}
	return out, rows.Err()
}

// customers counts the span's customers (by phone, the last nine digits so 07.., 2547.. and
// +2547.. spellings meet) that had no completed sale before the span, and those that came more
// than once in the span. Walk-ins without a phone cannot be told apart and are left out.
func (s *Store) customers(ctx context.Context, f filter) (fresh, returning int, err error) {
	q := &query{}
	cur := q.where("o", f, false)
	prior := q.where("p", f, true)
	who := func(a string) string { return `right(regexp_replace(` + a + `.customer_phone, '\D', '', 'g'), 9)` }
	err = s.db.QueryRowContext(ctx, `
WITH cur AS (
    SELECT `+who("o")+` AS who, count(*) AS n
    FROM pos_orders o
    WHERE `+cur+` AND coalesce(o.customer_phone, '') <> ''
    GROUP BY 1
), prior AS (
    SELECT DISTINCT `+who("p")+` AS who
    FROM pos_orders p
    WHERE `+prior+` AND coalesce(p.customer_phone, '') <> ''
)
SELECT count(*) FILTER (WHERE prior.who IS NULL), count(*) FILTER (WHERE cur.n > 1)
FROM cur LEFT JOIN prior ON prior.who = cur.who
WHERE cur.who <> ''`, q.args...).Scan(&fresh, &returning)
	return fresh, returning, err
}

// pointsIssued sums the loyalty points earned (earn and referral transactions) in a span,
// optionally at one outlet, or by the given loyalty accounts.
func (s *Store) pointsIssued(ctx context.Context, tenantID uuid.UUID, from, to time.Time, outlet uuid.UUID, accounts []string) (float64, error) {
	q := &query{}
	stmt := `SELECT coalesce(sum(points), 0) FROM loyalty_transactions
WHERE tenant_id = ` + q.bind(tenantID) + ` AND type_field IN ('earn', 'referral')
  AND created_at >= ` + q.bind(from) + ` AND created_at < ` + q.bind(to)
	if outlet != uuid.Nil {
		stmt += ` AND outlet_id = ` + q.bind(outlet)
	}
	if accounts != nil {
		stmt += ` AND account_id = ANY(` + q.bind(nonNil(accounts)) + `::text[]::uuid[])`
	}
	var v float64
	err := s.db.QueryRowContext(ctx, stmt, q.args...).Scan(&v)
	return v, err
}

// revenueIn is the main currency's revenue over a span, for the growth card.
func (s *Store) revenueIn(ctx context.Context, f filter, currency string) (float64, error) {
	q := &query{}
	where := q.where("o", f, false)
	var v float64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(sum(o.total_amount), 0) FROM pos_orders o
WHERE `+where+` AND o.currency = `+q.bind(currency), q.args...).Scan(&v)
	return v, err
}

// shifts counts the till sessions a cashier opened in a span.
func (s *Store) shifts(ctx context.Context, tenantID, userID uuid.UUID, from, to time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pos_device_sessions
WHERE tenant_id = $1 AND user_id = $2 AND opened_at >= $3 AND opened_at < $4`, tenantID, userID, from, to).Scan(&n)
	return n, err
}

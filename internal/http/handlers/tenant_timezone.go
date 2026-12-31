package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/shared/tenanttime"
)

// defaultTenantTZ is the platform-wide fallback timezone (East Africa Time).
const defaultTenantTZ = tenanttime.Default

// loadLocation resolves an IANA timezone name, falling back to defaultTenantTZ.
func loadLocation(tz string) *time.Location { return tenanttime.Load(tz) }

// tenantLocation resolves the reporting timezone for a tenant. Every POS report and
// day-bucketing call site computes its day boundaries in this zone, so a tenant's
// "today" and "this month" match the wall clock, not UTC.
func tenantLocation(ctx context.Context, client *ent.Client, tenantID uuid.UUID) *time.Location {
	return tenanttime.Location(ctx, client, tenantID)
}

// requestTenantLocation resolves the tenant timezone for the current request,
// tolerating a missing/invalid tenant context by falling back to the default zone.
func requestTenantLocation(r *http.Request, client *ent.Client) *time.Location {
	tid, err := parseTenantUUID(r)
	if err != nil {
		return loadLocation(defaultTenantTZ)
	}
	return tenantLocation(r.Context(), client, tid)
}

// startOfDayIn returns midnight (00:00:00) of t's calendar day in loc.
func startOfDayIn(t time.Time, loc *time.Location) time.Time {
	lt := t.In(loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, loc)
}

// startOfMonthIn returns midnight of the first day of t's calendar month in loc.
func startOfMonthIn(t time.Time, loc *time.Location) time.Time {
	lt := t.In(loc)
	return time.Date(lt.Year(), lt.Month(), 1, 0, 0, 0, 0, loc)
}

// calendarDateIn returns the date t falls on in loc, written as UTC midnight. Columns that hold a
// date and no time (a stay's arrival, a day's closing) keep it that way.
func calendarDateIn(t time.Time, loc *time.Location) time.Time {
	lt := t.In(loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.UTC)
}

// parseDayStartIn parses a "YYYY-MM-DD" string as midnight of that calendar day in
// loc (not UTC), so a tenant-local day maps to the correct absolute instant.
func parseDayStartIn(s string, loc *time.Location) (time.Time, error) {
	return time.ParseInLocation("2006-01-02", strings.TrimSpace(s), loc)
}

// parseDayEndIn parses a "YYYY-MM-DD" string as the last moment of that calendar day in loc: the
// next midnight less a microsecond, the finest step PostgreSQL stores. A sale in the last second of
// the day is included, and a sale at midnight never counts for two days.
func parseDayEndIn(s string, loc *time.Location) (time.Time, error) {
	t, err := parseDayStartIn(s, loc)
	if err != nil {
		return time.Time{}, err
	}
	return t.AddDate(0, 0, 1).Add(-time.Microsecond), nil
}

// queryRange reads two query parameters as a range, starting from the given defaults. A date
// ("YYYY-MM-DD") is a whole calendar day in loc; an RFC3339 value is taken as it is. Every report
// and list reads its days here, so they all agree on when a day begins and ends.
func queryRange(r *http.Request, fromKey, toKey string, loc *time.Location, from, to time.Time) (time.Time, time.Time) {
	q := r.URL.Query()
	if s := q.Get(fromKey); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			from = t
		} else if t, err := parseDayStartIn(s, loc); err == nil {
			from = t
		}
	}
	if s := q.Get(toKey); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			to = t
		} else if t, err := parseDayEndIn(s, loc); err == nil {
			to = t
		}
	}
	return from, to
}

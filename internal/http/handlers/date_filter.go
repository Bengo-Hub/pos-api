package handlers

import (
	"net/http"
	"time"

	"github.com/bengobox/pos-service/internal/ent"
)

// parseCreatedAtRange parses optional ?from=&to= (YYYY-MM-DD) query params for the plain lists
// (Layaway, Staff Credit, Commissions, Returns) that filter on CreatedAt. They have no backdating,
// so the reports package's effective date does not apply, but a day is the tenant's day here too:
// `from` is its midnight and `to` its last moment. ok is false when neither param is present
// (caller applies no date filter at all).
func parseCreatedAtRange(r *http.Request, client *ent.Client) (from, to time.Time, ok bool) {
	if r.URL.Query().Get("from") == "" && r.URL.Query().Get("to") == "" {
		return time.Time{}, time.Time{}, false
	}
	from, to = queryRange(r, "from", "to", requestTenantLocation(r, client), time.Time{}, time.Now())
	return from, to, true
}

// Package tenanttime answers which clock a tenant lives by. A day, a month and a printed time follow
// the tenant's zone, never the server's UTC clock: between midnight and 03:00 in Nairobi the server
// is still on the day before.
package tenanttime

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	enttenant "github.com/bengobox/pos-service/internal/ent/tenant"
)

// Default is East Africa Time, used when a tenant has no zone or an unknown one.
const Default = "Africa/Nairobi"

// Load returns the zone of an IANA name, Default for an empty or unknown name, and UTC only when
// the machine has no time zone data at all. It never fails, so a report always renders.
func Load(name string) *time.Location {
	for _, tz := range []string{strings.TrimSpace(name), Default} {
		if tz == "" {
			continue
		}
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	return time.UTC
}

// Location returns the tenant's zone from the local tenants projection, which auth-api keeps in step.
func Location(ctx context.Context, client *ent.Client, tenantID uuid.UUID) *time.Location {
	if client == nil || tenantID == uuid.Nil {
		return Load("")
	}
	t, err := client.Tenant.Query().Where(enttenant.ID(tenantID)).Only(ctx)
	if err != nil {
		return Load("")
	}
	return Load(t.Timezone)
}

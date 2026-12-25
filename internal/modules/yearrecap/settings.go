package yearrecap

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/serviceconfig"
	enttenant "github.com/bengobox/pos-service/internal/ent/tenant"
)

// EntSettingsStore is the recap.OverrideStore over pos-api's service_configs: the platform's
// year_recap row (no tenant) and the tenant's own row, which exists only once the tenant
// customises something, so it inherits every later change to the defaults it did not touch.
//
// The tenant's timezone (synced from auth-api onto the tenants row) is folded under the
// tenant's row. That way it beats the platform row, since a platform-wide zone means nothing
// to a tenant in another country, and the tenant's row still beats it.
type EntSettingsStore struct {
	client *ent.Client
	log    *zap.Logger
}

// NewEntSettingsStore builds the store. A nil logger is allowed.
func NewEntSettingsStore(client *ent.Client, log *zap.Logger) *EntSettingsStore {
	if log == nil {
		log = zap.NewNop()
	}
	return &EntSettingsStore{client: client, log: log.Named("yearrecap.settings")}
}

// Overrides implements recap.OverrideStore: one query for both config rows, one for the
// tenant's timezone. A failed timezone read only drops the timezone.
func (s *EntSettingsStore) Overrides(ctx context.Context, tenantID uuid.UUID) (platform, tenant string, err error) {
	rows, err := s.client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(recap.ConfigKey),
			serviceconfig.Or(serviceconfig.TenantIDIsNil(), serviceconfig.TenantID(tenantID))).
		All(ctx)
	if err != nil {
		return "", "", err
	}
	for _, r := range rows {
		if r.TenantID == nil {
			platform = r.ConfigValue
		} else {
			tenant = r.ConfigValue
		}
	}
	tz := ""
	t, err := s.client.Tenant.Query().Where(enttenant.ID(tenantID)).Only(ctx)
	switch {
	case err == nil:
		tz = strings.TrimSpace(t.Timezone)
	case !ent.IsNotFound(err):
		s.log.Warn("tenant timezone not read, using the recap default", zap.String("tenant_id", tenantID.String()), zap.Error(err))
	}
	return platform, s.withTenantTimezone(tenantID, tenant, tz), nil
}

// withTenantTimezone lays the tenant's row over the tenant's timezone: the zone applies unless
// the row names one itself. An unknown zone is left out. A row that is not a JSON object is
// logged and dropped, keeping the zone, so one bad row never costs the tenant its own clock.
func (s *EntSettingsStore) withTenantTimezone(tenantID uuid.UUID, row, tz string) string {
	if tz == "" {
		return row
	}
	if _, err := time.LoadLocation(tz); err != nil {
		s.log.Warn("tenant timezone ignored", zap.String("tenant_id", tenantID.String()), zap.String("timezone", tz))
		return row
	}
	layer := map[string]json.RawMessage{}
	if trimmed := strings.TrimSpace(row); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &layer); err != nil {
			s.log.Warn("recap override ignored", zap.String("layer", "tenant"), zap.String("tenant_id", tenantID.String()), zap.Error(err))
			layer = map[string]json.RawMessage{}
		}
	}
	if _, set := layer["timezone"]; !set {
		zone, _ := json.Marshal(tz)
		layer["timezone"] = zone
	}
	out, err := json.Marshal(layer)
	if err != nil {
		return row
	}
	return string(out)
}

// Settings are the tenant's recap options: the built-in defaults, then RECAP_DEFAULTS, then the
// platform row, then the tenant's row with its timezone (recap.Resolve). A bad layer is logged
// and skipped, never fatal.
func (s *Service) Settings(ctx context.Context, tenantID uuid.UUID) recap.Settings {
	return recap.Resolve(ctx, s.settings, tenantID, s.log)
}

// Package tenantconfig resolves JSON settings that follow the platform pattern: the platform
// default is a service_config row with tenant_id NULL, a tenant row exists only after the tenant
// customises the setting, and reset deletes that row so the tenant inherits the default again.
// Defaults are never copied per tenant.
package tenantconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/serviceconfig"
)

// Keys of the settings this package manages.
const (
	KeyCashierLimits     = "pos.cashier_limits"
	KeyApprovalLadder    = "pos.approval_ladder"
	KeyC2BAccountRef     = "pos.c2b_account_reference"
	KeyOffSystemReceipts = "pos.off_system_receipts"
)

// Definition is one managed setting: its description and its platform default value. Every
// default keeps today's behaviour, so a tenant sees no change until it opts in.
type Definition struct {
	Key         string
	Description string
	Default     any
}

var definitions = map[string]Definition{
	KeyCashierLimits: {
		Key:         KeyCashierLimits,
		Description: "Per-till cashier limits (discount ceiling, price override, voids, returns, credit sales, drawer access)",
		Default:     DefaultCashierLimits(),
	},
	KeyApprovalLadder: {
		Key:         KeyApprovalLadder,
		Description: "Approval ladder: levels, who approves each, and the amount thresholds per action",
		Default:     DefaultApprovalLadder(),
	},
	KeyC2BAccountRef: {
		Key:         KeyC2BAccountRef,
		Description: "Paybill account reference format that settles a credit sale automatically",
		Default:     DefaultC2BAccountRef(),
	},
	KeyOffSystemReceipts: {
		Key:         KeyOffSystemReceipts,
		Description: "Off-system receipt capture (hand-written sales books)",
		Default:     DefaultOffSystemReceipts(),
	},
}

// Lookup returns the definition of a managed key.
func Lookup(key string) (Definition, bool) {
	d, ok := definitions[key]
	return d, ok
}

// Keys lists the managed keys.
func Keys() []string {
	return []string{KeyCashierLimits, KeyApprovalLadder, KeyC2BAccountRef, KeyOffSystemReceipts}
}

// Resolved is a setting as a tenant sees it.
type Resolved struct {
	Key        string          `json:"key"`
	Value      json.RawMessage `json:"value"`
	Customised bool            `json:"customised"`
	Default    json.RawMessage `json:"default"`
}

// Resolve returns the tenant row when it exists, else the platform row, else the built-in default.
func Resolve(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string) (Resolved, error) {
	def, ok := definitions[key]
	if !ok {
		return Resolved{}, fmt.Errorf("tenantconfig: unknown key %q", key)
	}
	builtIn, _ := json.Marshal(def.Default)
	out := Resolved{Key: key, Value: builtIn, Default: builtIn}
	if client == nil {
		return out, nil
	}
	rows, err := client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(key),
			serviceconfig.Or(serviceconfig.TenantID(tenantID), serviceconfig.TenantIDIsNil())).
		All(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		if r.TenantID == nil && json.Valid([]byte(r.ConfigValue)) {
			out.Default = json.RawMessage(r.ConfigValue)
			if !out.Customised {
				out.Value = out.Default
			}
		}
		if r.TenantID != nil && *r.TenantID == tenantID && json.Valid([]byte(r.ConfigValue)) {
			out.Value = json.RawMessage(r.ConfigValue)
			out.Customised = true
		}
	}
	return out, nil
}

// Decode resolves key and unmarshals it into dst (dst should already hold the default, so fields
// missing from a stored value keep their default).
func Decode(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string, dst any) error {
	res, err := Resolve(ctx, client, tenantID, key)
	if err != nil {
		return err
	}
	return json.Unmarshal(res.Value, dst)
}

// Customise writes the tenant's own row for key (create or replace).
func Customise(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string, value json.RawMessage) error {
	if _, ok := definitions[key]; !ok {
		return fmt.Errorf("tenantconfig: unknown key %q", key)
	}
	if !json.Valid(value) || strings.TrimSpace(string(value)) == "null" {
		return fmt.Errorf("tenantconfig: value must be valid JSON")
	}
	existing, err := client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).Only(ctx)
	switch {
	case err == nil:
		return existing.Update().SetConfigValue(string(value)).Exec(ctx)
	case ent.IsNotFound(err):
		return client.ServiceConfig.Create().SetTenantID(tenantID).SetConfigKey(key).
			SetConfigValue(string(value)).SetConfigType("json").
			SetDescription(definitions[key].Description).Exec(ctx)
	default:
		return err
	}
}

// Reset deletes the tenant's row so it inherits the platform default again.
func Reset(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string) error {
	_, err := client.ServiceConfig.Delete().
		Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).Exec(ctx)
	return err
}

// EnsurePlatformDefaults seeds the platform row of every managed key that has none. Existing
// platform rows are left as the platform owner set them.
func EnsurePlatformDefaults(ctx context.Context, client *ent.Client) error {
	for _, key := range Keys() {
		def := definitions[key]
		exists, err := client.ServiceConfig.Query().
			Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).Exist(ctx)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		raw, _ := json.Marshal(def.Default)
		if err := client.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(string(raw)).
			SetConfigType("json").SetDescription(def.Description).Exec(ctx); err != nil && !ent.IsConstraintError(err) {
			return err
		}
	}
	return nil
}

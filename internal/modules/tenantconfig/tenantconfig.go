// Package tenantconfig holds the POS settings a company inherits from the platform and may
// customise. The layering is the shared httpware/settings: the default in code, the platform's
// service_config row (no tenant_id), then the company's row. A row stores only the fields its owner
// changed, so a company keeps following the platform for the rest. Defaults are never copied into
// rows, and a reset deletes the company's row.
package tenantconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Bengo-Hub/httpware/settings"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	"github.com/bengobox/pos-service/internal/ent/serviceconfig"
)

// Keys of the settings this package manages.
const (
	KeyCashierLimits     = "pos.cashier_limits"
	KeyApprovalLadder    = "pos.approval_ladder"
	KeyC2BAccountRef     = "pos.c2b_account_reference"
	KeyOffSystemReceipts = "pos.off_system_receipts"
)

// Platform is the owner of the platform's own rows.
var Platform = settings.Platform

var (
	// ErrInvalid wraps a value the setting does not allow.
	ErrInvalid = settings.ErrInvalid
	// ErrUnknownKey is returned for a key this package does not manage.
	ErrUnknownKey = errors.New("unknown setting")
)

// Setting is one managed setting. Every default keeps the behaviour from before the setting
// existed, so a company sees no change until it opts in.
type Setting[T any] settings.Spec[T]

// The managed settings. Code that acts on one reads it with For.
var (
	CashierLimitsSetting = Setting[CashierLimits]{
		Key:         KeyCashierLimits,
		Description: "Per-till cashier limits (discount ceiling, price override, voids, returns, credit sales, drawer access)",
		Default:     DefaultCashierLimits,
	}
	ApprovalLadderSetting = Setting[ApprovalLadder]{
		Key:         KeyApprovalLadder,
		Description: "Approval ladder: levels, who approves each, and the amount thresholds per action",
		Default:     DefaultApprovalLadder,
		Validate:    ApprovalLadder.validate,
	}
	C2BAccountRefSetting = Setting[C2BAccountRef]{
		Key:         KeyC2BAccountRef,
		Description: "Paybill account reference format that settles a credit sale automatically",
		Default:     DefaultC2BAccountRef,
		Validate:    C2BAccountRef.validate,
	}
	OffSystemReceiptsSetting = Setting[OffSystemReceipts]{
		Key:         KeyOffSystemReceipts,
		Description: "Off-system receipt capture (hand-written sales books)",
		Default:     DefaultOffSystemReceipts,
	}
)

// managed is a Setting whatever its type, for the screens that show and change any of them.
type managed interface {
	key() string
	resolve(ctx context.Context, s settings.Store, tenantID uuid.UUID) (Resolved, error)
	check(ctx context.Context, s settings.Store, tenantID uuid.UUID, value []byte) error
	customise(ctx context.Context, s settings.Store, tenantID uuid.UUID, value []byte) error
	reset(ctx context.Context, s settings.Store, tenantID uuid.UUID) error
}

var all = []managed{CashierLimitsSetting, ApprovalLadderSetting, C2BAccountRefSetting, OffSystemReceiptsSetting}

// Keys lists the managed keys.
func Keys() []string {
	out := make([]string, len(all))
	for i, m := range all {
		out[i] = m.key()
	}
	return out
}

func find(key string) (managed, error) {
	for _, m := range all {
		if m.key() == key {
			return m, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownKey, key)
}

// Resolved is a setting as a company sees it, with the value it would inherit.
type Resolved struct {
	Key        string          `json:"key"`
	Value      json.RawMessage `json:"value"`
	Customised bool            `json:"customised"`
	Default    json.RawMessage `json:"default"`
}

// For is the value that applies to a company. With an error it is the default in code, so a caller
// that only logs the error still has a usable value.
func (st Setting[T]) For(ctx context.Context, client *ent.Client, tenantID uuid.UUID) (T, error) {
	rec, err := settings.Spec[T](st).Effective(ctx, rows{client}, tenantID)
	if err != nil {
		return st.Default(), err
	}
	return rec.Value, nil
}

func (st Setting[T]) key() string { return st.Key }

func (st Setting[T]) resolve(ctx context.Context, s settings.Store, tenantID uuid.UUID) (Resolved, error) {
	platform, tenant, err := s.Load(ctx, st.Key, tenantID)
	if err != nil {
		return Resolved{}, err
	}
	own, err := settings.Overlay(st.Default(), platform, tenant)
	if err != nil {
		return Resolved{}, err
	}
	inherited, err := settings.Overlay(st.Default(), platform, nil)
	if err != nil {
		return Resolved{}, err
	}
	out := Resolved{Key: st.Key, Customised: own.Customised}
	if out.Value, err = json.Marshal(own.Value); err != nil {
		return Resolved{}, err
	}
	out.Default, err = json.Marshal(inherited.Value)
	return out, err
}

func (st Setting[T]) check(ctx context.Context, s settings.Store, tenantID uuid.UUID, value []byte) error {
	var inherited, own settings.Fields
	if tenantID != Platform {
		var err error
		if inherited, _, err = s.Load(ctx, st.Key, tenantID); err != nil {
			return err
		}
	}
	if err := json.Unmarshal(value, &own); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	rec, err := settings.Overlay(st.Default(), inherited, own)
	if err == nil && st.Validate != nil {
		err = st.Validate(rec.Value)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

func (st Setting[T]) customise(ctx context.Context, s settings.Store, tenantID uuid.UUID, value []byte) error {
	_, err := settings.Spec[T](st).Customise(ctx, s, tenantID, value)
	return err
}

func (st Setting[T]) reset(ctx context.Context, s settings.Store, tenantID uuid.UUID) error {
	_, err := settings.Spec[T](st).Reset(ctx, s, tenantID)
	return err
}

// Resolve reads one setting for a company.
func Resolve(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string) (Resolved, error) {
	m, err := find(key)
	if err != nil {
		return Resolved{}, err
	}
	return m.resolve(ctx, rows{client}, tenantID)
}

// Check says whether value may be stored as the row of a company, or of the platform for Platform.
// The platform admin's config screen writes rows of any key as plain text, and a row that cannot be
// read would switch the setting back to its default for everyone below it. A key this package does
// not manage is accepted.
func Check(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key, value string) error {
	m, err := find(key)
	if err != nil {
		return nil
	}
	return m.check(ctx, rows{client}, tenantID, []byte(value))
}

// Customise changes the fields in value (a JSON object) and stores what now differs from the
// platform as the company's own.
func Customise(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string, value json.RawMessage) error {
	m, err := find(key)
	if err != nil {
		return err
	}
	return m.customise(ctx, rows{client}, tenantID, value)
}

// Reset deletes the company's row, so it inherits every field again.
func Reset(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key string) error {
	m, err := find(key)
	if err != nil {
		return err
	}
	return m.reset(ctx, rows{client}, tenantID)
}

// rows is the settings.Store over the service_config table. The Ent client gives no access to plain
// SQL, so the shared SQLStore does not fit here.
type rows struct{ client *ent.Client }

func ownedBy(tenantID uuid.UUID) predicate.ServiceConfig {
	if tenantID == settings.Platform {
		return serviceconfig.TenantIDIsNil()
	}
	return serviceconfig.TenantID(tenantID)
}

func (r rows) Load(ctx context.Context, key string, tenantID uuid.UUID) (platform, tenant settings.Fields, err error) {
	found, err := r.client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(key), serviceconfig.Or(serviceconfig.TenantIDIsNil(), ownedBy(tenantID))).
		Order(ent.Asc(serviceconfig.FieldCreatedAt)).All(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load %s: %w", key, err)
	}
	for _, row := range found {
		var fields settings.Fields
		if err := json.Unmarshal([]byte(row.ConfigValue), &fields); err != nil {
			return nil, nil, fmt.Errorf("%s is not a JSON object: %w", key, err)
		}
		if row.TenantID == nil {
			platform = fields
		} else {
			tenant = fields
		}
	}
	return platform, tenant, nil
}

func (r rows) Save(ctx context.Context, key, description string, tenantID uuid.UUID, fields settings.Fields) error {
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	changed, err := r.client.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), ownedBy(tenantID)).
		SetConfigValue(string(raw)).SetConfigType("json").Save(ctx)
	if err != nil || changed > 0 {
		return err
	}
	create := r.client.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(string(raw)).
		SetConfigType("json").SetDescription(description)
	if tenantID != settings.Platform {
		create.SetTenantID(tenantID)
	}
	return create.Exec(ctx)
}

func (r rows) Delete(ctx context.Context, key string, tenantID uuid.UUID) error {
	_, err := r.client.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(key), ownedBy(tenantID)).Exec(ctx)
	return err
}

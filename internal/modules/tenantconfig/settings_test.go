package tenantconfig

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"modernc.org/sqlite"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/enttest"
)

type sqlite3Driver struct{ *sqlite.Driver }

func (d sqlite3Driver) Open(name string) (driver.Conn, error) { return d.Driver.Open(name) }

func init() { sql.Register("sqlite3", sqlite3Driver{Driver: &sqlite.Driver{}}) }

func f(v float64) *float64 { return &v }

func TestCashierLimits_DisabledByDefaultChangesNothing(t *testing.T) {
	c := DefaultCashierLimits()
	c.Default.MaxDiscountPercent = f(0)
	if over, _ := c.Exceeds("o", "d", ActionDiscount, 100, 50); over {
		t.Fatal("disabled limits must never gate")
	}
}

func TestCashierLimits_TerminalOverridesOutletAndDefault(t *testing.T) {
	c := CashierLimits{Enabled: true,
		Default:   Limits{MaxDiscountPercent: f(10), CreditSaleMaxAmount: f(5000)},
		Outlets:   map[string]Limits{"o1": {MaxDiscountPercent: f(5)}},
		Terminals: map[string]Limits{"till-2": {MaxDiscountPercent: f(20), DrawerOpen: "approval"}},
	}
	if over, _ := c.Exceeds("o1", "till-1", ActionDiscount, 0, 6); !over {
		t.Fatal("outlet ceiling of 5% should gate 6%")
	}
	if over, _ := c.Exceeds("o1", "till-2", ActionDiscount, 0, 15); over {
		t.Fatal("terminal ceiling of 20% should allow 15%")
	}
	if over, _ := c.Exceeds("o1", "till-2", ActionDrawerOpen, 0, 0); !over {
		t.Fatal("terminal drawer approval not applied")
	}
	if over, _ := c.Exceeds("o1", "till-2", ActionCreditSale, 6000, 0); !over {
		t.Fatal("default credit limit should still apply on till-2")
	}
	if over, _ := c.Exceeds("o1", "till-2", ActionVoid, 1e9, 0); over {
		t.Fatal("no void limit set, so no gate")
	}
}

func TestApprovalLadder_RoutesByAmountAndCritical(t *testing.T) {
	l := DefaultApprovalLadder()
	l.Rules = append(l.Rules,
		Rule{Action: ActionCreditSale, MinAmount: 50000, Levels: []string{"branch_manager", "hq_accounts"}, ApprovalsPerLevel: 2},
	)
	levels, per, crit := l.Route(ActionCreditSale, 10000)
	if fmt.Sprint(levels) != "[branch_manager]" || per != 1 || crit {
		t.Fatalf("small credit: %v %d %v", levels, per, crit)
	}
	levels, per, _ = l.Route(ActionCreditSale, 60000)
	if fmt.Sprint(levels) != "[branch_manager hq_accounts]" || per != 2 {
		t.Fatalf("large credit: %v %d", levels, per)
	}
	levels, _, crit = l.Route(ActionCreditAboveLimit, 1)
	if !crit || levels[len(levels)-1] != "owner" {
		t.Fatalf("critical action must end at owner: %v", levels)
	}
	if !l.CanApprove("owner", "Admin") || l.CanApprove("owner", "cashier") {
		t.Fatal("role check wrong")
	}
}

func TestC2BAccountRef_Reference(t *testing.T) {
	c := C2BAccountRef{Enabled: true, Format: "INV-{order_number}"}
	ref, err := c.Reference("000123", "NRB")
	if err != nil || ref != "INV-000123" {
		t.Fatalf("got %q %v", ref, err)
	}
	if _, err := (C2BAccountRef{Format: "{outlet_code}"}).Reference("1", "X"); err == nil {
		t.Fatal("format without order number must be refused")
	}
	if _, err := (C2BAccountRef{Format: "{order_number}"}).Reference("123456789012345678901", ""); err == nil {
		t.Fatal("over 20 characters must be refused")
	}
}

func testClient(t *testing.T) *ent.Client {
	t.Helper()
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:tc_%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", uuid.NewString()))
	t.Cleanup(func() { client.Close() })
	return client
}

func TestResolveCustomiseReset(t *testing.T) {
	client, ctx, tid := testClient(t), context.Background(), uuid.New()
	for _, key := range Keys() {
		res, err := Resolve(ctx, client, tid, key)
		if err != nil || res.Customised || res.Key != key || string(res.Value) != string(res.Default) {
			t.Fatalf("inherits the default: %+v %v", res, err)
		}
	}
	if n, _ := client.ServiceConfig.Query().Count(ctx); n != 0 {
		t.Fatalf("reading must not write rows, got %d", n)
	}
	if err := Customise(ctx, client, tid, KeyC2BAccountRef, json.RawMessage(`{"enabled":true,"format":"P{order_number}"}`)); err != nil {
		t.Fatal(err)
	}
	if c, err := C2BAccountRefSetting.For(ctx, client, tid); err != nil || !c.Enabled || c.Format != "P{order_number}" {
		t.Fatalf("customised value not read: %+v %v", c, err)
	}
	// Another tenant still inherits.
	if other, _ := Resolve(ctx, client, uuid.New(), KeyC2BAccountRef); other.Customised {
		t.Fatal("customisation leaked to another tenant")
	}
	if err := Reset(ctx, client, tid, KeyC2BAccountRef); err != nil {
		t.Fatal(err)
	}
	if res, _ := Resolve(ctx, client, tid, KeyC2BAccountRef); res.Customised {
		t.Fatal("reset must delete the tenant row")
	}
	if n, _ := client.ServiceConfig.Query().Count(ctx); n != 0 {
		t.Fatalf("no row may stay after a reset, got %d", n)
	}
}

// The settings screen sends the whole object back. A company that changed one field must still
// follow the platform for the others.
func TestCompanyFollowsThePlatformForWhatItNeverChanged(t *testing.T) {
	client, ctx, tid := testClient(t), context.Background(), uuid.New()
	whole := DefaultApprovalLadder()
	whole.ExpiryMinutes = 60
	raw, _ := json.Marshal(whole)
	if err := Customise(ctx, client, tid, KeyApprovalLadder, raw); err != nil {
		t.Fatal(err)
	}
	if row := client.ServiceConfig.Query().OnlyX(ctx); row.ConfigValue != `{"expiry_minutes":60}` {
		t.Fatalf("stored %s, want only the changed field", row.ConfigValue)
	}
	if err := Customise(ctx, client, Platform, KeyApprovalLadder,
		json.RawMessage(`{"expiry_minutes":30,"critical_actions":["void"]}`)); err != nil {
		t.Fatal(err)
	}
	l, err := ApprovalLadderSetting.For(ctx, client, tid)
	if err != nil || l.ExpiryMinutes != 60 || fmt.Sprint(l.CriticalActions) != "[void]" {
		t.Fatalf("own 60 minutes and the platform's critical actions wanted: %+v %v", l, err)
	}
	res, err := Resolve(ctx, client, tid, KeyApprovalLadder)
	var inherited ApprovalLadder
	if err != nil || json.Unmarshal(res.Default, &inherited) != nil || inherited.ExpiryMinutes != 30 || !res.Customised {
		t.Fatalf("the default shown is the platform's: %s %v", res.Default, err)
	}
	if err := Customise(ctx, client, uuid.Nil, KeyApprovalLadder, raw); err == nil {
		t.Fatal("a change without a tenant must be refused")
	}
}

// Rows written before only changed fields were stored hold the whole object. Limits per till are
// left out of the JSON while there are none, and must survive a save and a removal.
func TestCashierLimits_WholeRowAndTills(t *testing.T) {
	client, ctx, tid := testClient(t), context.Background(), uuid.New()
	client.ServiceConfig.Create().SetConfigKey(KeyCashierLimits).SetConfigValue(`{"enabled":false,"default":{}}`).SetConfigType("json").SaveX(ctx)
	client.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyCashierLimits).SetConfigType("json").
		SetConfigValue(`{"enabled":true,"default":{"void_max_amount":500},"terminals":{"till-1":{"drawer_open":"approval"}}}`).SaveX(ctx)

	c, err := CashierLimitsSetting.For(ctx, client, tid)
	if err != nil || !c.Enabled || *c.Default.VoidMaxAmount != 500 || c.Terminals["till-1"].DrawerOpen != "approval" {
		t.Fatalf("whole row: %+v %v", c, err)
	}
	if err := Customise(ctx, client, tid, KeyCashierLimits, json.RawMessage(`{"enabled":true,"default":{"void_max_amount":0},"terminals":{"till-2":{"price_override":"approval"}}}`)); err != nil {
		t.Fatal(err)
	}
	if c, _ = CashierLimitsSetting.For(ctx, client, tid); *c.Default.VoidMaxAmount != 0 || len(c.Terminals) != 1 || c.Terminals["till-2"].PriceOverride != "approval" {
		t.Fatalf("after a save: %+v", c)
	}
	if err := Customise(ctx, client, tid, KeyCashierLimits, json.RawMessage(`{"terminals":{}}`)); err != nil {
		t.Fatal(err)
	}
	if c, _ = CashierLimitsSetting.For(ctx, client, tid); len(c.Terminals) != 0 || !c.Enabled {
		t.Fatalf("the last till removed: %+v", c)
	}
	if n := client.ServiceConfig.Query().CountX(ctx); n != 2 {
		t.Fatalf("one platform row and one of the company wanted, got %d", n)
	}
}

func TestInvalidValuesAreRefused(t *testing.T) {
	client, ctx, tid := testClient(t), context.Background(), uuid.New()
	for _, c := range []struct{ key, value string }{
		{KeyApprovalLadder, `{"levels":[{"key":"x","label":"X","roles":[]}]}`},
		{KeyApprovalLadder, `{"rules":[{"action":"void","min_amount":0,"levels":["nobody"]}]}`},
		{KeyApprovalLadder, `{"owner_level":"nobody"}`},
		{KeyC2BAccountRef, `{"format":"{outlet_code}"}`},
		{KeyCashierLimits, `{"enabled":"yes"}`},
		{KeyOffSystemReceipts, `[1]`},
	} {
		if err := Customise(ctx, client, tid, c.key, json.RawMessage(c.value)); !errors.Is(err, ErrInvalid) {
			t.Errorf("customise %s %s: %v, want ErrInvalid", c.key, c.value, err)
		}
		for name, owner := range map[string]uuid.UUID{"platform": Platform, "company": tid} {
			if err := Check(ctx, client, owner, c.key, c.value); !errors.Is(err, ErrInvalid) {
				t.Errorf("check for the %s %s %s: %v, want ErrInvalid", name, c.key, c.value, err)
			}
		}
	}
	if err := Check(ctx, client, Platform, "pos.other", "300"); err != nil {
		t.Errorf("a key this package does not manage: %v", err)
	}
	if err := Check(ctx, client, Platform, KeyApprovalLadder, `{"expiry_minutes":30}`); err != nil {
		t.Errorf("a platform row with one field: %v", err)
	}
	if _, err := Resolve(ctx, client, tid, "pos.other"); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("%v, want ErrUnknownKey", err)
	}

	// A row that cannot be read gives the default together with the error, and can be reset.
	client.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyCashierLimits).SetConfigValue(`on`).SaveX(ctx)
	if c, err := CashierLimitsSetting.For(ctx, client, tid); err == nil || c.Enabled {
		t.Errorf("unreadable row: %+v %v", c, err)
	}
	if err := Reset(ctx, client, tid, KeyCashierLimits); err != nil {
		t.Error(err)
	}
}

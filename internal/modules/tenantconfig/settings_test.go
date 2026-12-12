package tenantconfig

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"modernc.org/sqlite"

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

func TestResolveCustomiseReset(t *testing.T) {
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:tc_%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", uuid.NewString()))
	defer client.Close()
	ctx := context.Background()
	tid := uuid.New()
	if err := EnsurePlatformDefaults(ctx, client); err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(ctx, client, tid, KeyC2BAccountRef)
	if err != nil || res.Customised {
		t.Fatalf("inherits default: %+v %v", res, err)
	}
	if n, _ := client.ServiceConfig.Query().Count(ctx); n != len(Keys()) {
		t.Fatalf("only platform rows expected, got %d", n)
	}
	if err := Customise(ctx, client, tid, KeyC2BAccountRef, json.RawMessage(`{"enabled":true,"format":"P{order_number}"}`)); err != nil {
		t.Fatal(err)
	}
	var c C2BAccountRef
	c = DefaultC2BAccountRef()
	if err := Decode(ctx, client, tid, KeyC2BAccountRef, &c); err != nil || !c.Enabled || c.Format != "P{order_number}" {
		t.Fatalf("customised value not read: %+v %v", c, err)
	}
	// Another tenant still inherits.
	other, _ := Resolve(ctx, client, uuid.New(), KeyC2BAccountRef)
	if other.Customised {
		t.Fatal("customisation leaked to another tenant")
	}
	if err := Reset(ctx, client, tid, KeyC2BAccountRef); err != nil {
		t.Fatal(err)
	}
	res, _ = Resolve(ctx, client, tid, KeyC2BAccountRef)
	if res.Customised {
		t.Fatal("reset must delete the tenant row")
	}
}

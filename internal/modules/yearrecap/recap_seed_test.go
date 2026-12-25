package yearrecap

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/pos-service/internal/ent"
	_ "github.com/bengobox/pos-service/internal/ent/runtime"
	"github.com/bengobox/pos-service/internal/modules/customers"
)

// recapTestDSN is the local dev Postgres the other Postgres-only tests use. The recap SQL uses
// GROUPING SETS, FILTER and AT TIME ZONE, so SQLite cannot run it. The test skips when the
// database is unreachable or SKIP_POSTGRES_TESTS is set.
const recapTestDSN = "postgres://postgres:postgres@localhost:5432/pos?sslmode=disable"

// openRecapDB gives the test its own schema built from the current Ent schema.
func openRecapDB(t *testing.T) (*sql.DB, *ent.Client) {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", recapTestDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable (expected at %s): %v", recapTestDSN, err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx := context.Background()
	schema := "recap_it_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	for _, stmt := range []string{"CREATE EXTENSION IF NOT EXISTS pg_trgm", "CREATE SCHEMA " + schema} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("prepare test schema: %s: %v", stmt, err)
		}
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	db, err := sql.Open("pgx", recapTestDSN+"&search_path="+schema+",public")
	if err != nil {
		t.Fatalf("open test schema: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatalf("create current schema in %s: %v", schema, err)
	}
	return db, client
}

type seedLine struct {
	sku, category string
	qty, voided   float64
}

// seedExtra is a line that sells in bulk but must never rank: a free side (price 0), a
// non_billable supply, or an excluded category such as packaging.
type seedExtra struct {
	sku, category string
	qty, price    float64
	nonBillable   bool
}

type seedOrder struct {
	till     time.Time  // created_at
	business *time.Time // business_date override
	outlet   uuid.UUID
	user     uuid.UUID
	status   string
	currency string
	total    float64
	phone    string
	lines    []seedLine
	extras   []seedExtra
}

// fixture is one tenant's 2024 to 2026 history, seen on 15 January 2026 (2025 final, in season).
type fixture struct {
	tenant, other     uuid.UUID
	outlet1, outlet2  uuid.UUID
	cashier, cashier2 uuid.UUID // auth subjects on the orders
	contact, light    uuid.UUID // CRM contacts: a regular and a one-visit customer
	orders            []uuid.UUID
}

var nairobi = func() *time.Location {
	loc, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		panic(err)
	}
	return loc
}()

func nbo(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, nairobi)
}

func ptr[T any](v T) *T { return &v }

func seedFixture(t *testing.T, ctx context.Context, c *ent.Client) fixture {
	t.Helper()
	f := fixture{other: uuid.New(), cashier: uuid.New(), cashier2: uuid.New(), contact: uuid.New(), light: uuid.New()}
	slug := "recap-" + uuid.NewString()[:8]
	ten := c.Tenant.Create().SetName("Recap Test").SetSlug(slug).SaveX(ctx)
	f.tenant = ten.ID
	o1 := c.Outlet.Create().SetTenantID(f.tenant).SetTenantSlug(slug).SetCode("O1").SetName("Main").SaveX(ctx)
	o2 := c.Outlet.Create().SetTenantID(f.tenant).SetTenantSlug(slug).SetCode("O2").SetName("Branch").SaveX(ctx)
	f.outlet1, f.outlet2 = o1.ID, o2.ID

	// The cashier's users row has its own id; orders carry the auth subject.
	c.User.Create().SetTenantID(f.tenant).SetAuthServiceUserID(f.cashier).SetEmail("cashier@example.test").SetFullName("Amina Otieno").SaveX(ctx)

	// Platform row and tenant row of the recap settings, read through EntSettingsStore.
	c.ServiceConfig.Create().SetConfigKey(recap.ConfigKey).SetConfigValue(`{"top_list_size": 3}`).SetConfigType("json").SaveX(ctx)
	c.ServiceConfig.Create().SetTenantID(f.tenant).SetConfigKey(recap.ConfigKey).SetConfigValue(`{"label": "Our year"}`).SetConfigType("json").SaveX(ctx)

	A, B, C, D := "SKU-A", "SKU-B", "SKU-C", "SKU-D"
	seed := []seedOrder{
		// 0..3: the 2025 KES year of outlet 1 and 2.
		{till: nbo(2025, 3, 10, 18, 30), outlet: f.outlet1, user: f.cashier, total: 1000, phone: "0712345678",
			lines: []seedLine{{A, "Drinks", 2, 0}, {B, "Food", 1, 0}},
			// Outsell everything but never rank, for the business, the staff member and the customer.
			extras: []seedExtra{
				{sku: "PKG-1", category: "Packaging", qty: 50, price: 80},
				{sku: "SIDE-1", category: "Accompaniments", qty: 40},
				{sku: "TISSUE", category: "Drinks", qty: 30, price: 10, nonBillable: true},
			}},
		{till: nbo(2025, 3, 10, 18, 45), outlet: f.outlet1, user: f.cashier, total: 500, phone: "+254712345678",
			lines: []seedLine{{A, "Drinks", 1, 0}}},
		{till: nbo(2025, 7, 4, 12, 10), outlet: f.outlet2, user: f.cashier2, total: 1200, phone: "0799000111",
			lines: []seedLine{{C, "Food", 5, 2}}},
		{till: nbo(2025, 11, 20, 18, 5), outlet: f.outlet1, user: f.cashier, total: 300,
			lines: []seedLine{{A, "Drinks", 2, 0}}},
		// 4: voided, never counted.
		{till: nbo(2025, 5, 5, 11, 0), outlet: f.outlet1, user: f.cashier, status: "voided", total: 9999,
			lines: []seedLine{{"SKU-Z", "Drinks", 100, 0}}},
		// 5: rung on 31 December 2024 but moved to 2 January 2025: it belongs to 2025.
		{till: nbo(2024, 12, 31, 23, 0), business: ptr(nbo(2025, 1, 2, 0, 0)), outlet: f.outlet1, user: f.cashier, total: 100,
			lines: []seedLine{{D, "", 1, 0}}},
		// 6: rung on 31 December 2025 but moved to 1 January 2026: not in 2025.
		{till: nbo(2025, 12, 31, 23, 30), business: ptr(nbo(2026, 1, 1, 0, 0)), outlet: f.outlet1, user: f.cashier, total: 7000,
			lines: []seedLine{{B, "Food", 9, 0}}},
		// 7: a USD sale counts as an order but never adds to KES money.
		{till: nbo(2025, 2, 3, 10, 0), outlet: f.outlet1, user: f.cashier, currency: "USD", total: 50,
			lines: []seedLine{{D, "", 1, 0}}},
		// 8: last year, the growth base and the reason 0799000111 is not new.
		{till: nbo(2024, 6, 1, 9, 0), outlet: f.outlet1, user: f.cashier, total: 1000, phone: "0799000111",
			lines: []seedLine{{C, "Food", 1, 0}}},
		// 9: a merged shell's phone; the shell's orders are not the contact's.
		{till: nbo(2025, 8, 8, 18, 0), outlet: f.outlet1, user: f.cashier, total: 400, phone: "0700000002",
			lines: []seedLine{{B, "Snacks", 1, 0}}},
	}
	for i, so := range seed {
		f.orders = append(f.orders, createOrder(ctx, c, f.tenant, i, so))
	}
	// Another tenant's sale on the same day must never leak in.
	createOrder(ctx, c, f.other, 0, seedOrder{till: nbo(2025, 3, 10, 18, 30), outlet: uuid.New(), user: f.cashier, total: 88888, phone: "0712345678",
		lines: []seedLine{{A, "Drinks", 50, 0}}})

	// Order 9 was keyed under its own phone, so 2025 holds 0712345678 (twice), 0799000111 and
	// 0700000002: three customers seen, two of them new.
	acct := c.LoyaltyAccount.Create().SetTenantID(f.tenant).SetCustomerPhone("0712345678").SetCustomerName("Jane Wanjiku").
		SetCrmContactID(f.contact).SaveX(ctx)
	c.LoyaltyAccount.Create().SetTenantID(f.tenant).SetCustomerPhone("0700000002").SetCustomerName("Jane Shell").
		SetCrmContactID(f.contact).SetMetadata(map[string]any{customers.MergedIntoKey: acct.ID.String()}).SaveX(ctx)
	lightAcct := c.LoyaltyAccount.Create().SetTenantID(f.tenant).SetCustomerPhone("0799000111").SetCustomerName("Brian Kip").
		SetCrmContactID(f.light).SaveX(ctx)

	// Order 3 had no phone keyed but earned points on the contact's card, so it is her visit.
	points := []struct {
		account uuid.UUID
		order   *uuid.UUID
		outlet  uuid.UUID
		kind    string
		pts     int
		at      time.Time
	}{
		{acct.ID, &f.orders[3], f.outlet1, "earn", 50, nbo(2025, 11, 20, 18, 6)},
		{acct.ID, nil, f.outlet1, "referral", 10, nbo(2025, 4, 1, 10, 0)},
		{acct.ID, nil, f.outlet1, "redeem", -20, nbo(2025, 6, 1, 10, 0)},
		{acct.ID, nil, f.outlet1, "earn", 999, nbo(2024, 6, 1, 9, 5)},
		{lightAcct.ID, &f.orders[2], f.outlet2, "earn", 12, nbo(2025, 7, 4, 12, 11)},
	}
	for _, p := range points {
		lt := c.LoyaltyTransaction.Create().SetTenantID(f.tenant).SetAccountID(p.account).SetOutletID(p.outlet).
			SetTypeField(p.kind).SetPoints(p.pts).SetBalanceAfter(0).SetCreatedAt(p.at)
		if p.order != nil {
			lt.SetOrderID(*p.order)
		}
		lt.SaveX(ctx)
	}

	dev := c.POSDevice.Create().SetTenantID(f.tenant).SetOutletID(f.outlet1).SetDeviceCode("TILL-1").SaveX(ctx)
	for _, opened := range []time.Time{nbo(2025, 3, 10, 8, 0), nbo(2025, 11, 20, 8, 0), nbo(2024, 6, 1, 8, 0)} {
		c.POSDeviceSession.Create().SetTenantID(f.tenant).SetDeviceID(dev.ID).SetUserID(f.cashier).SetOpenedAt(opened).SaveX(ctx)
	}
	return f
}

func createOrder(ctx context.Context, c *ent.Client, tenant uuid.UUID, i int, so seedOrder) uuid.UUID {
	status, currency := so.status, so.currency
	if status == "" {
		status = "completed"
	}
	if currency == "" {
		currency = "KES"
	}
	oc := c.POSOrder.Create().SetTenantID(tenant).SetOutletID(so.outlet).SetDeviceID(uuid.New()).SetUserID(so.user).
		SetOrderNumber("R-" + strconv.Itoa(i)).SetStatus(status).SetCurrency(currency).
		SetSubtotal(so.total).SetTaxTotal(0).SetTotalAmount(so.total).SetPaidTotal(so.total).
		SetMetadata(map[string]any{}).SetCreatedAt(so.till)
	if so.business != nil {
		oc.SetBusinessDate(*so.business)
	}
	if so.phone != "" {
		oc.SetCustomerPhone(so.phone)
	}
	o := oc.SaveX(ctx)
	for _, l := range so.lines {
		lc := c.POSOrderLine.Create().SetOrderID(o.ID).SetCatalogItemID(uuid.New()).SetSku(l.sku).SetName("Item " + l.sku).
			SetQuantity(l.qty).SetUnitPrice(1).SetTotalPrice(l.qty)
		if l.category != "" {
			lc.SetCategory(l.category)
		}
		if l.voided > 0 {
			lc.SetVoidedQty(l.voided)
		}
		lc.SaveX(ctx)
	}
	for _, x := range so.extras {
		meta := map[string]any{}
		if x.nonBillable {
			meta["non_billable"] = true
		}
		c.POSOrderLine.Create().SetOrderID(o.ID).SetCatalogItemID(uuid.New()).SetSku(x.sku).SetName("Item " + x.sku).
			SetCategory(x.category).SetQuantity(x.qty).SetUnitPrice(x.price).SetTotalPrice(x.qty * x.price).
			SetMetadata(meta).SaveX(ctx)
	}
	return o.ID
}

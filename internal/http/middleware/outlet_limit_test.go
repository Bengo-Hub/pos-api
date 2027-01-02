package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// A manager given a list of outlets keeps to it, even with a manager-level role that would otherwise
// see every outlet. With no list nothing changes.
func TestOutletLimitOutranksManagerRole(t *testing.T) {
	held, other := uuid.New(), uuid.New()

	request := func(c *authclient.Claims) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		return r.WithContext(authclient.ContextWithClaims(context.Background(), c))
	}

	limited := request(&authclient.Claims{Roles: []string{"manager"}, OutletIDs: []string{held.String()}})
	if CanAccessAllOutlets(limited) {
		t.Fatal("limited manager must not read across all outlets")
	}
	if !CanViewOutlet(limited, nil, uuid.New(), held) {
		t.Fatal("limited manager must view an outlet on their list")
	}
	if CanViewOutlet(limited, nil, uuid.New(), other) {
		t.Fatal("limited manager must not view an outlet off their list")
	}

	if unset := request(&authclient.Claims{Roles: []string{"manager"}}); !CanAccessAllOutlets(unset) {
		t.Fatal("a manager with no list stays tenant-wide")
	}

	admin := request(&authclient.Claims{Roles: []string{"admin"}, OutletIDs: []string{held.String()}})
	if !CanAccessAllOutlets(admin) {
		t.Fatal("an admin is always tenant-wide, whatever the list says")
	}
}

// The platform owner opens an outlet of the company the page names; everybody else stays in their own
// company, whatever the request says.
func TestOutletContextForThePlatformOwner(t *testing.T) {
	client := newOutletContextTestClient(t)
	defer client.Close()
	ctx := context.Background()
	own, customer := uuid.New(), uuid.New()
	outlet := func(tenant uuid.UUID, code string) uuid.UUID {
		client.Tenant.Create().SetID(tenant).SetName(code).SetSlug(strings.ToLower(code)).SaveX(ctx)
		return client.Outlet.Create().SetTenantID(tenant).SetTenantSlug(strings.ToLower(code)).SetCode(code).SetName(code).SetIsHq(true).SaveX(ctx).ID
	}
	home, shop := outlet(own, "HOME"), outlet(customer, "SHOP")

	call := func(owner bool, outletID string) (int, string) {
		var got string
		h := OutletContextMiddleware(client, zap.NewNop())(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = httpware.GetOutletID(r.Context())
		}))
		claims := &authclient.Claims{TenantID: own.String(), Roles: []string{"admin"}, IsPlatformOwner: owner}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if outletID != "" {
			req.Header.Set(httpware.HeaderOutletID, outletID)
		}
		req = req.WithContext(httpware.WithTenantID(authclient.ContextWithClaims(ctx, claims), customer.String()))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, got
	}
	if code, got := call(true, shop.String()); code != http.StatusOK || got != shop.String() {
		t.Errorf("owner on the customer's page: %d, outlet %q, want %q", code, got, shop)
	}
	if code, got := call(true, ""); code != http.StatusOK || got != shop.String() {
		t.Errorf("owner without an outlet: %d, outlet %q, want the customer's main one", code, got)
	}
	if code, _ := call(false, shop.String()); code != http.StatusForbidden {
		t.Errorf("somebody else asking for another company's outlet: %d, want 403", code)
	}
	if _, got := call(false, ""); got != home.String() {
		t.Errorf("somebody else: outlet %q, want their own", got)
	}
}

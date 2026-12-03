package rbac

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/rolesync"
)

// authSyncRequest is a verbatim copy of auth-api's syncServiceRolesRequest
// (internal/httpapi/handlers/rbac_handler.go). DisallowUnknownFields proves every field sent is one
// auth reads.
type authSyncRequest struct {
	Service  string `json:"service"`
	Complete bool   `json:"complete"`
	Roles    []struct {
		RoleCode    string   `json:"role_code"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Scope       string   `json:"scope"`
		Permissions []string `json:"permissions"`
		Customer    bool     `json:"customer"`
	} `json:"roles"`
}

func decodeAuthSync(t *testing.T, body []byte) authSyncRequest {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req authSyncRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("auth would not decode the payload: %v\n%s", err, body)
	}
	return req
}

func roleRow(code, name string, tenant bool, perms ...string) *ent.POSRoleV2 {
	r := &ent.POSRoleV2{ID: uuid.New(), RoleCode: code, Name: name, Description: name + " role"}
	if tenant {
		tid := uuid.New()
		r.TenantID = &tid
	}
	for _, p := range perms {
		r.Edges.Permissions = append(r.Edges.Permissions, &ent.POSPermission{PermissionCode: p})
	}
	return r
}

func sampleCatalogue() []rolesync.Role {
	system := []*ent.POSRoleV2{
		roleRow("cashier", "Cashier", false, "pos.orders.view", "pos.orders.add"),
		roleRow("admin", "Admin", false, "pos.orders.manage"),
		roleRow("manager", "Manager", false, "pos.orders.manage"),
		roleRow("floor_supervisor", "Floor Supervisor", false, "pos.tables.manage"),
	}
	custom := []*ent.POSRoleV2{
		roleRow("night_shift", "Night Shift", true, "pos.orders.view"),
		roleRow("cashier", "Tenant cashier copy", true),
		roleRow("night_shift", "Other tenant's night shift", true),
		roleRow("admin", "Tenant admin", true),
	}
	return ssoCatalogueFrom(system, custom)
}

// The push is what pos used to send in two parts (system roles from the seed, custom roles one at a
// time), now one complete catalogue: admin and manager stay with auth's platform scope, a custom
// role never replaces a system role, every role is scope pos, system roles carry their permission
// codes and custom roles none.
func TestSSOCataloguePayload(t *testing.T) {
	body, err := rolesync.Payload(ServiceTag, sampleCatalogue())
	if err != nil {
		t.Fatal(err)
	}
	req := decodeAuthSync(t, body)
	if req.Service != "pos" || !req.Complete {
		t.Fatalf("request = %+v", req)
	}
	got := map[string]int{}
	for i, r := range req.Roles {
		got[r.RoleCode] = i
		if r.Scope != "pos" || r.Customer {
			t.Errorf("role %+v", r)
		}
	}
	if len(req.Roles) != 3 {
		t.Fatalf("roles %+v", req.Roles)
	}
	for _, code := range []string{"admin", "manager"} {
		if _, ok := got[code]; ok {
			t.Errorf("%s pushed under scope pos", code)
		}
	}
	cashier := req.Roles[got["cashier"]]
	if cashier.Name != "Cashier" || !slices.Equal(cashier.Permissions, []string{"pos.orders.add", "pos.orders.view"}) {
		t.Errorf("cashier = %+v", cashier)
	}
	night := req.Roles[got["night_shift"]]
	if night.Name != "Night Shift" || night.Description != "Night Shift role" || len(night.Permissions) != 0 {
		t.Errorf("night_shift = %+v", night)
	}
	if fs := req.Roles[got["floor_supervisor"]]; !slices.Equal(fs.Permissions, []string{"pos.tables.manage"}) {
		t.Errorf("floor_supervisor = %+v", fs)
	}
}

// fakeAPIKey is a test fixture, not a credential.
const fakeAPIKey = "fixture-key" // secret-scan:allow

func catalogueSyncer(url string, attempts int) *rolesync.Syncer {
	return rolesync.New(rolesync.Config{AuthURL: url, APIKey: fakeAPIKey, Service: ServiceTag, MaxAttempts: attempts,
		BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond, CallTimeout: time.Second},
		func(context.Context) ([]rolesync.Role, error) { return sampleCatalogue(), nil })
}

// A failing auth is retried with the key and a decodable body each time, then the push succeeds.
func TestSSOCatalogueSyncRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rolesync.SyncPath || r.Header.Get("X-API-Key") != fakeAPIKey {
			t.Errorf("bad request %s key=%q", r.URL.Path, r.Header.Get("X-API-Key"))
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		decodeAuthSync(t, buf.Bytes())
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		_, _ = w.Write([]byte(`{"synced":true}`))
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 6).Sync(context.Background()); err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

// An auth that never recovers gets exactly the configured attempts, then an error; a 422 is not retried.
func TestSSOCatalogueSyncGivesUp(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 4).Sync(context.Background()); err == nil || calls != 4 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}

	var rejected int32
	srv422 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&rejected, 1)
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv422.Close()
	if err := catalogueSyncer(srv422.URL, 4).Sync(context.Background()); err == nil || rejected != 1 {
		t.Fatalf("err=%v calls=%d", err, rejected)
	}
}

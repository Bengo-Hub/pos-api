package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/platform/clientinfo"
	"github.com/bengobox/pos-service/internal/platform/erp"
)

type sentShift struct {
	ended bool
	data  map[string]any
}

type fakeDevicePublisher struct{ shifts []sentShift }

func (f *fakeDevicePublisher) PublishShift(_ context.Context, _ uuid.UUID, ended bool, data map[string]any) error {
	f.shifts = append(f.shifts, sentShift{ended, data})
	return nil
}

func (f *fakeDevicePublisher) PublishDeviceRegistered(context.Context, uuid.UUID, map[string]any) error {
	return nil
}

type fakeTills struct {
	asked  []erp.TillCheckRequest
	answer erp.TillCheck
	err    error
}

func (f *fakeTills) Enabled() bool { return true }

func (f *fakeTills) TillCheck(_ context.Context, _ string, req erp.TillCheckRequest) (*erp.TillCheck, error) {
	f.asked = append(f.asked, req)
	if f.err != nil {
		return nil, f.err
	}
	a := f.answer
	return &a, nil
}

// shiftEnv is one outlet with its web terminal, of which one browser is an own till.
type shiftEnv struct {
	t           *testing.T
	h           *DeviceHandler
	client      *ent.Client
	pub         *fakeDevicePublisher
	tills       *fakeTills
	tid, outlet uuid.UUID
	till, phone string
	device      *ent.POSDevice
}

func newShiftEnv(t *testing.T, client *ent.Client) *shiftEnv {
	t.Helper()
	e := &shiftEnv{t: t, client: client, pub: &fakeDevicePublisher{}, tills: &fakeTills{}, tid: uuid.New(), till: uuid.NewString(), phone: uuid.NewString()}
	client.Tenant.Create().SetID(e.tid).SetName("Cafe").SetSlug("cafe").SaveX(context.Background())
	o := client.Outlet.Create().SetTenantID(e.tid).SetTenantSlug("cafe").SetCode("CAFE").SetName("Cafe").SaveX(context.Background())
	e.outlet = o.ID
	e.device = client.POSDevice.Create().SetTenantID(e.tid).SetOutletID(o.ID).SetDeviceCode("WEB-1").SetDeviceType("web_terminal").
		SetMetadata(map[string]any{deviceClientsKey: map[string]any{
			e.till:  map[string]any{"client_id": e.till, clientAtOutletKey: true},
			e.phone: map[string]any{"client_id": e.phone},
		}}).SaveX(context.Background())
	e.h = NewDeviceHandler(zap.NewNop(), client)
	e.h.SetPublisher(e.pub)
	e.h.SetTillChecker(e.tills)
	return e
}

func (e *shiftEnv) call(fn http.HandlerFunc, user uuid.UUID, browser string, body any, params ...string) (int, map[string]any) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	rctx := chi.NewRouteContext()
	for i := 0; i+1 < len(params); i += 2 {
		rctx.URLParams.Add(params[i], params[i+1])
	}
	ctx := context.WithValue(httpware.WithTenantID(context.Background(), e.tid.String()), chi.RouteCtxKey, rctx)
	claims := &authclient.Claims{TenantID: e.tid.String(), OutletID: e.outlet.String()}
	claims.Subject = user.String()
	ctx = clientinfo.WithInfo(authclient.ContextWithClaims(ctx, claims), clientinfo.Info{ClientID: browser, DeviceKind: clientinfo.KindMobile})
	w := httptest.NewRecorder()
	fn(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b)).WithContext(ctx))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// The shift event says whether it was made on an own till, and where.
func TestShiftEventPlace(t *testing.T) {
	e := newShiftEnv(t, openSQLiteTestClient(t, "shift_place"))
	waiter, cashier := uuid.New(), uuid.New()
	here := map[string]any{"opening_float": 0, "location": map[string]any{"lat": -1.29, "lng": 36.82, "accuracy_m": 20}}
	if code, out := e.call(e.h.OpenSession, waiter, e.till, map[string]any{"opening_float": 0}); code != http.StatusCreated {
		t.Fatalf("open on the till: %d %v", code, out)
	}
	if code, out := e.call(e.h.OpenSession, cashier, e.phone, here); code != http.StatusCreated {
		t.Fatalf("open on a phone: %d %v", code, out)
	}
	if len(e.pub.shifts) != 2 || e.pub.shifts[0].data["own_till"] != true || e.pub.shifts[0].data["location"] != nil {
		t.Fatalf("till: %+v", e.pub.shifts)
	}
	phone := e.pub.shifts[1].data
	loc, _ := phone["location"].(map[string]any)
	if phone["own_till"] != false || loc["lat"] != -1.29 || loc["accuracy_m"] != 20.0 || phone["outlet_name"] != "Cafe" {
		t.Fatalf("phone: %+v", phone)
	}
	for _, s := range e.client.POSDeviceSession.Query().AllX(context.Background()) {
		if s.Metadata["location"] != nil {
			t.Fatal("the POS keeps no location")
		}
	}
	if code, _ := e.call(e.h.CloseSession, waiter, e.phone, map[string]any{"closing_float": 0}); code != http.StatusOK {
		t.Fatalf("close: %d", code)
	}
	if last := e.pub.shifts[len(e.pub.shifts)-1]; len(e.pub.shifts) != 3 || !last.ended || last.data["own_till"] != false || last.data["location"] != nil {
		t.Fatalf("ended on a phone without a location: %+v", last)
	}
	// A manager ends the cashier's shift: that is not the cashier going home.
	if code, _ := e.call(e.h.CloseSession, uuid.New(), e.till, map[string]any{"closing_float": 0}); code != http.StatusOK {
		t.Fatalf("close somebody else's shift: %d", code)
	}
	if len(e.pub.shifts) != 3 {
		t.Fatalf("a colleague's shift ended by a manager was announced: %+v", e.pub.shifts[3])
	}
}

func TestClockCheck(t *testing.T) {
	e := newShiftEnv(t, openSQLiteTestClient(t, "clock_check"))
	user := uuid.New()
	e.tills.answer = erp.TillCheck{Follows: true, Reason: "location_needed", State: "out"}
	code, out := e.call(e.h.ClockCheck, user, e.phone, map[string]any{})
	if code != http.StatusOK || out["follows"] != true || out["counts"] != false || out["reason"] != "location_needed" || out["own_till"] != false {
		t.Fatalf("phone: %d %v", code, out)
	}
	e.tills.answer = erp.TillCheck{Follows: true, Counts: true, State: "in"}
	_, out = e.call(e.h.ClockCheck, user, e.till, map[string]any{"location": map[string]any{"lat": 0, "lng": 0}})
	if out["counts"] != true || out["own_till"] != true {
		t.Fatalf("till: %v", out)
	}
	if got := e.tills.asked; len(got) != 2 || got[0].AuthUserID != user.String() || got[0].OwnTill || !got[1].OwnTill || got[1].Location != nil {
		t.Fatalf("asked %+v", got)
	}
	e.tills.err = errors.New("down")
	if code, out = e.call(e.h.ClockCheck, user, e.phone, map[string]any{}); code != http.StatusOK || out["unavailable"] != true || out["follows"] != false {
		t.Fatalf("erp down: %d %v", code, out)
	}
}

func TestMarkClient(t *testing.T) {
	now, by := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), uuid.New()
	known, own := uuid.NewString(), clientinfo.Info{ClientID: uuid.NewString(), DeviceName: "Front PC"}
	meta := map[string]any{"note": "kept", deviceClientsKey: map[string]any{known: map[string]any{"client_id": known, "device_name": "Bar tablet"}}}
	entry := func(m map[string]any, key string) map[string]any {
		clients, _ := m[deviceClientsKey].(map[string]any)
		e, _ := clients[key].(map[string]any)
		return e
	}
	on, ok := markClient(meta, known, true, own, by, now)
	if !ok || on["note"] != "kept" || !isAtOutlet(entry(on, known)) || entry(on, known)["device_name"] != "Bar tablet" || entry(on, known)["at_outlet_by"] != by.String() {
		t.Fatalf("marked: %v %v", on, ok)
	}
	if isAtOutlet(entry(meta, known)) {
		t.Fatal("the stored metadata was changed in place")
	}
	off, ok := markClient(on, known, false, own, by, now)
	if e := entry(off, known); !ok || isAtOutlet(e) || e["at_outlet_by"] != nil || e["device_name"] != "Bar tablet" {
		t.Fatalf("unmarked: %v", e)
	}
	// The browser in front of the manager can be marked before its first PIN sign-in, another cannot.
	if m, ok := markClient(meta, own.ClientID, true, own, by, now); !ok || entry(m, own.ClientID)["device_name"] != "Front PC" || !isAtOutlet(entry(m, own.ClientID)) {
		t.Fatalf("own browser: %v %v", m, ok)
	}
	if _, ok := markClient(meta, uuid.NewString(), true, own, by, now); ok {
		t.Fatal("an unknown browser was marked")
	}
}

func TestPruneKeepsOwnTills(t *testing.T) {
	clients := map[string]any{
		"old-till":  map[string]any{"last_seen_at": "2026-01-01T00:00:00Z", clientAtOutletKey: true},
		"old-phone": map[string]any{"last_seen_at": "2026-02-01T00:00:00Z"},
		"phone":     map[string]any{"last_seen_at": "2026-12-01T00:00:00Z"},
	}
	pruneDeviceClients(clients, 1)
	if len(clients) != 2 || clients["old-till"] == nil || clients["phone"] == nil {
		t.Fatalf("kept %v", clients)
	}
}

// Marking a browser locks the row, which SQLite cannot do, so this one needs Postgres.
func TestSetClientAtOutlet(t *testing.T) {
	_, client := openSummaryParityDB(t)
	e := newShiftEnv(t, client)
	manager := uuid.New()
	mark := func(key string, at any) (int, map[string]any) {
		return e.call(e.h.SetClientAtOutlet, manager, e.till, map[string]any{"at_outlet": at}, "deviceID", e.device.ID.String(), "clientKey", key)
	}
	if code, out := mark(e.phone, true); code != http.StatusOK {
		t.Fatalf("mark: %d %v", code, out)
	}
	e.call(e.h.OpenSession, uuid.New(), e.phone, map[string]any{"opening_float": 0})
	if got := e.pub.shifts; len(got) != 1 || got[0].data["own_till"] != true {
		t.Fatalf("after the mark: %+v", got)
	}
	// The next PIN sign-in on that browser keeps the mark.
	ctx := clientinfo.WithInfo(context.Background(), clientinfo.Info{ClientID: e.phone, DeviceKind: clientinfo.KindMobile})
	touchOutletDeviceClient(ctx, client, zap.NewNop(), e.tid, e.outlet, uuid.New(), "Wafula")
	dev := client.POSDevice.GetX(ctx, e.device.ID)
	if entry, _ := dev.Metadata[deviceClientsKey].(map[string]any)[e.phone].(map[string]any); !isAtOutlet(entry) || entry["last_user_name"] != "Wafula" {
		t.Fatalf("after a sign-in: %v", entry)
	}
	if code, _ := mark(e.phone, false); code != http.StatusOK || ownTill(ctx, client.POSDevice.GetX(ctx, e.device.ID)) {
		t.Fatalf("mark not taken away: %d", code)
	}
	for key, want := range map[string]int{uuid.NewString(): http.StatusNotFound, "ua-1234": http.StatusBadRequest} {
		if code, _ := mark(key, true); code != want {
			t.Errorf("%s: %d, want %d", key, code, want)
		}
	}
	if code, _ := mark(e.phone, nil); code != http.StatusBadRequest {
		t.Errorf("no at_outlet: %d", code)
	}
}

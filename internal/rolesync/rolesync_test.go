package rolesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// authSyncRequest is a verbatim copy of auth-api's syncServiceRolesRequest
// (internal/httpapi/handlers/rbac_handler.go). Decoding with DisallowUnknownFields proves every field
// the client sends is one auth reads; the checks below prove auth gets each value it needs.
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

func decodeAuth(t *testing.T, body []byte) authSyncRequest {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req authSyncRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("auth would not decode the payload: %v\n%s", err, body)
	}
	return req
}

var sample = []Role{
	{Code: "viewer_x", Name: "Viewer", Permissions: []string{"svc.a.view", "svc.a.view", " "}},
	{Code: "manager_x", Name: "Manager", Description: "Runs things", Permissions: []string{"svc.b.manage", "svc.a.view"}},
	{Code: "client_x", Name: "Client", Customer: true, Scope: "other"},
	{Code: "manager_x", Name: "Duplicate"},
	{Code: "a", Name: "Too short"},
}

func TestPayloadMatchesAuthDTO(t *testing.T) {
	body, err := Payload("svc", sample)
	if err != nil {
		t.Fatal(err)
	}
	req := decodeAuth(t, body)
	if req.Service != "svc" || !req.Complete || len(req.Roles) != 3 {
		t.Fatalf("request = %+v", req)
	}
	// Sorted by code; scope defaults to the service; permissions sorted and de-duplicated.
	if req.Roles[0].RoleCode != "client_x" || !req.Roles[0].Customer || req.Roles[0].Scope != "other" {
		t.Errorf("client_x = %+v", req.Roles[0])
	}
	m := req.Roles[1]
	if m.RoleCode != "manager_x" || m.Name != "Manager" || m.Description != "Runs things" || m.Scope != "svc" ||
		len(m.Permissions) != 2 || m.Permissions[0] != "svc.a.view" || m.Permissions[1] != "svc.b.manage" {
		t.Errorf("manager_x = %+v", m)
	}
	if v := req.Roles[2]; v.RoleCode != "viewer_x" || len(v.Permissions) != 1 || v.Customer {
		t.Errorf("viewer_x = %+v", v)
	}
}

// The same catalogue in any order gives the same bytes, so repeated pushes are identical.
func TestPayloadIsDeterministic(t *testing.T) {
	a, _ := Payload("svc", sample)
	// The first of two roles with one code wins, so the duplicate is dropped before reversing.
	unique := []Role{sample[0], sample[1], sample[2], sample[4]}
	rev := []Role{unique[3], unique[2], unique[1], unique[0]}
	b, _ := Payload("svc", rev)
	if !bytes.Equal(a, b) {
		t.Fatalf("order changed the payload:\n%s\n%s", a, b)
	}
	if again, _ := Payload("svc", sample); !bytes.Equal(a, again) {
		t.Fatal("same catalogue, different bytes")
	}
	if _, err := Payload("svc", []Role{{Code: "x"}}); !errors.Is(err, ErrEmptyCatalogue) {
		t.Fatalf("empty catalogue err = %v", err)
	}
}

type recorder struct{ delays []time.Duration }

func (r *recorder) sleep(_ context.Context, d time.Duration) error {
	r.delays = append(r.delays, d)
	return nil
}

func testSyncer(url string, attempts int, rec *recorder, logs *[]string) *Syncer {
	s := New(Config{AuthURL: url, APIKey: "k", Service: "svc", MaxAttempts: attempts,
		BaseDelay: time.Second, MaxDelay: 4 * time.Second, CallTimeout: time.Second,
		Log: func(level, msg string, _ map[string]any) { *logs = append(*logs, level+": "+msg) }},
		func(context.Context) ([]Role, error) { return sample, nil })
	s.cfg.sleep = rec.sleep
	return s
}

// 503 twice then 200: three calls, two bounded delays, each call carries the key and a valid body.
func TestSyncRetriesWithBackoffThenSucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != SyncPath || r.Header.Get("X-API-Key") != "k" || r.Method != http.MethodPost {
			t.Errorf("bad request %s %s key=%q", r.Method, r.URL.Path, r.Header.Get("X-API-Key"))
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		decodeAuth(t, buf.Bytes())
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	rec := &recorder{}
	var logs []string
	if err := testSyncer(srv.URL, 5, rec, &logs).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || len(rec.delays) != 2 {
		t.Fatalf("calls=%d delays=%v", calls, rec.delays)
	}
	// Attempt 1: 1s base, jitter keeps it in [0.5s, 1s]; attempt 2: [1s, 2s].
	if d := rec.delays[0]; d < 500*time.Millisecond || d > time.Second {
		t.Errorf("first delay %v", d)
	}
	if d := rec.delays[1]; d < time.Second || d > 2*time.Second {
		t.Errorf("second delay %v", d)
	}
}

// A dependency that never recovers: exactly MaxAttempts calls, delays capped, an error log, an error.
func TestSyncGivesUpAfterMaxAttempts(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	rec := &recorder{}
	var logs []string
	err := testSyncer(srv.URL, 5, rec, &logs).Sync(context.Background())
	if err == nil || calls != 5 || len(rec.delays) != 4 {
		t.Fatalf("err=%v calls=%d delays=%v", err, calls, rec.delays)
	}
	for _, d := range rec.delays {
		if d > 4*time.Second {
			t.Errorf("delay %v above the cap", d)
		}
	}
	if last := logs[len(logs)-1]; last != "error: role sync gave up; the next start or role change tries again" {
		t.Errorf("last log = %q", last)
	}
}

// A 400 cannot get better by repeating it: one call, no retry.
func TestSyncDoesNotRetryClientErrors(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	rec := &recorder{}
	var logs []string
	if err := testSyncer(srv.URL, 5, rec, &logs).Sync(context.Background()); err == nil || calls != 1 || len(rec.delays) != 0 {
		t.Fatalf("err=%v calls=%d delays=%v", err, calls, rec.delays)
	}
}

// Missing settings disable the sync without a call or an error; Start returns at once.
func TestDisabledSyncerIsANoop(t *testing.T) {
	s := New(Config{Service: "svc"}, func(context.Context) ([]Role, error) {
		t.Fatal("catalogue loaded while disabled")
		return nil, nil
	})
	if s.Enabled() {
		t.Fatal("enabled without URL and key")
	}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Start(context.Background())
	s.Trigger()
}

// Start syncs once, then once more per burst of triggers, and stops with its context.
func TestStartAndTrigger(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	rec := &recorder{}
	var logs []string
	s := testSyncer(srv.URL, 1, rec, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	waitFor(t, func() bool { return atomic.LoadInt32(&calls) >= 1 })
	s.Trigger()
	s.Trigger()
	s.Trigger()
	waitFor(t, func() bool { return atomic.LoadInt32(&calls) >= 2 })
	time.Sleep(50 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n > 3 {
		t.Fatalf("triggers did not coalesce: %d calls", n)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

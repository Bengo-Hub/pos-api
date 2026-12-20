package cashcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// treasury answers money as decimal strings; the instruction keeps the lines and totals.
const instructionBody = `{
 "outlet_id":"%s","business_date":"2026-12-15","enabled":true,
 "takings":"12500.00","deposit_total":"10000","deposited":"0","shortfall_total":"500",
 "available_for_purchases":"2500.00",
 "instructions":[
  {"label":"Rent","kind":"fixed","destination_account_id":"6f1c2d3e-0000-4000-8000-000000000001",
   "required":"6000","instructed":"5500","carried_in":"500","deposited":"0","carry_forward":true},
  {"label":"Savings","kind":"percent","required":"4500","instructed":"4500","carried_in":"0","deposited":"0"}
 ]}`

func TestInstruction_ParsesAndRetriesTransientFailure(t *testing.T) {
	outlet := uuid.New()
	var calls int32
	var gotBody map[string]any
	var gotKey, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		gotPath, gotKey = r.URL.Path, r.Header.Get("X-API-Key")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_, _ = w.Write([]byte(fmt.Sprintf(instructionBody, outlet.String())))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k1", 3*time.Second, zap.NewNop())
	inst, err := c.Instruction(context.Background(), "demo", outlet, "2026-12-15")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("want one retry after the 503, got %d calls", calls)
	}
	if gotPath != "/api/v1/s2s/demo/cash-control/allocation/instruction" || gotKey != "k1" {
		t.Fatalf("path %q key %q", gotPath, gotKey)
	}
	if gotBody["outlet_id"] != outlet.String() || gotBody["business_date"] != "2026-12-15" {
		t.Fatalf("body %v", gotBody)
	}
	if !inst.Enabled || inst.DepositTotal != 10000 || inst.ShortfallTotal != 500 || inst.AvailableForPurchases != 2500 {
		t.Fatalf("totals %+v", inst)
	}
	if len(inst.Lines) != 2 || inst.Lines[0].Label != "Rent" || inst.Lines[0].Instructed != 5500 || !inst.Lines[0].CarryForward {
		t.Fatalf("lines %+v", inst.Lines)
	}
	if inst.Lines[0].Shortfall() != 500 {
		t.Fatalf("shortfall per line: %v", inst.Lines[0].Shortfall())
	}
}

func TestInstruction_OffOrDownGivesNoInstruction(t *testing.T) {
	off := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"enabled":false,"instructions":[]}`))
	}))
	defer off.Close()
	c := NewClient(off.URL, "k", time.Second, zap.NewNop())
	if got := c.ForClose(context.Background(), "demo", uuid.New(), "2026-12-15"); got != nil {
		t.Fatalf("feature off must give no instruction, got %+v", got)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()
	c = NewClient(down.URL, "k", 300*time.Millisecond, zap.NewNop())
	start := time.Now()
	if got := c.ForClose(context.Background(), "demo", uuid.New(), "2026-12-15"); got != nil {
		t.Fatal("treasury down must give no instruction")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("retries must be bounded, took %v", time.Since(start))
	}
	var nilClient *Client
	if nilClient.ForClose(context.Background(), "demo", uuid.New(), "2026-12-15") != nil {
		t.Fatal("no client, no instruction")
	}
}

func TestReasons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("applies_to") != "drawer_close" {
			t.Errorf("applies_to %q", r.URL.Query().Get("applies_to"))
		}
		_, _ = w.Write([]byte(`{"reasons":[{"code":"short_change","label":"Short on change","applies_to":["drawer_close"],"requires_note":true},{"code":"old","label":"Old","disabled":true}],"total":2}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", time.Second, zap.NewNop())
	rs, err := c.Reasons(context.Background(), "demo", "drawer_close")
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Code != "short_change" || !rs[0].RequiresNote {
		t.Fatalf("disabled reasons are dropped: %+v", rs)
	}
}

func TestSummaryForMetadata(t *testing.T) {
	inst := &Instruction{Enabled: true, BusinessDate: "2026-12-15", DepositTotal: 100, ShortfallTotal: 5, AvailableForPurchases: 20,
		Lines: []Line{{Label: "Rent", Required: 50, Instructed: 45, CarriedIn: 0}}}
	m := inst.Summary()
	if m["deposit_total"] != 100.0 || len(m["lines"].([]map[string]any)) != 1 {
		t.Fatalf("summary %v", m)
	}
}

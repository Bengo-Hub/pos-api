package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
)

// C10: closing a drawer asks treasury for the day's deposit instruction, keeps it on the drawer
// and returns it with the close. With treasury down the drawer still closes, with no instruction.
func TestCloseDrawer_DepositInstruction(t *testing.T) {
	client := openSQLiteTestClient(t, "c10_drawer")
	ctx := context.Background()
	tid, outlet := uuid.New(), uuid.New()

	var gotPath, gotOutlet string
	up := true
	treasury := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		gotPath = r.URL.Path
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotOutlet, _ = body["outlet_id"].(string)
		_, _ = w.Write([]byte(`{"enabled":true,"business_date":"2026-12-15","takings":"9000","deposit_total":"8000",
		  "shortfall_total":"200","available_for_purchases":"1000",
		  "instructions":[{"label":"Rent","kind":"fixed","required":"8200","instructed":"8000","carried_in":"0","carry_forward":true}]}`))
	}))
	defer treasury.Close()

	h := NewDrawerHandler(zap.NewNop(), client, nil)
	h.SetCashControl(cashcontrol.NewClient(treasury.URL, "k", 2*time.Second, zap.NewNop()))

	closeOne := func() (int, map[string]any, uuid.UUID) {
		d := client.CashDrawer.Create().SetTenantID(tid).SetOutletID(outlet).SetDeviceID(uuid.New()).
			SetStatus("open").SetStartingCash(500).SetOpenedAt(time.Now()).SaveX(ctx)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"endingCash":9500,"varianceReasonCode":"short_change"}`))
		c := httpware.WithTenantID(req.Context(), tid.String())
		c = httpware.WithTenantSlug(c, "demo")
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", d.ID.String())
		rec := httptest.NewRecorder()
		h.CloseDrawer(rec, req.WithContext(context.WithValue(c, chi.RouteCtxKey, rc)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, d.ID
	}

	code, out, id := closeOne()
	if code != http.StatusOK {
		t.Fatalf("close: %d %v", code, out)
	}
	if gotPath != "/api/v1/s2s/demo/cash-control/allocation/instruction" || gotOutlet != outlet.String() {
		t.Fatalf("treasury called at %q for outlet %q", gotPath, gotOutlet)
	}
	inst, ok := out["deposit_instruction"].(map[string]any)
	if !ok || inst["deposit_total"] != 8000.0 || inst["available_for_purchases"] != 1000.0 {
		t.Fatalf("instruction in response: %v", out["deposit_instruction"])
	}
	saved := client.CashDrawer.GetX(ctx, id)
	if saved.Status != "closed" || saved.Metadata[varianceReasonKey] != "short_change" || saved.Metadata[depositInstructionKey] == nil {
		t.Fatalf("stored drawer: %+v", saved.Metadata)
	}
	if pairs := depositInstructionPairs(roundTripJSON(t, saved.Metadata)); len(pairs) != 4 || pairs[0].Label != "Rent" {
		t.Fatalf("slip lines: %+v", pairs)
	}

	up = false
	code, out, id = closeOne()
	if code != http.StatusOK || out["deposit_instruction"] != nil {
		t.Fatalf("treasury down must still close, without an instruction: %d %v", code, out)
	}
	if client.CashDrawer.GetX(ctx, id).Status != "closed" {
		t.Fatal("drawer not closed")
	}
}

func roundTripJSON(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(m)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCleanReasonCode(t *testing.T) {
	if cleanReasonCode(" short_change ") != "short_change" || cleanReasonCode("two words") != "" || cleanReasonCode(strings.Repeat("x", 65)) != "" {
		t.Fatal("reason code shape")
	}
}

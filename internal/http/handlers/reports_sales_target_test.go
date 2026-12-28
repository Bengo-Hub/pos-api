package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// fakeTargets stands in for treasury and remembers what it was asked.
type fakeTargets struct {
	target         float64
	err            error
	slug, outlet   string
	fromDay, toDay string
}

func (f *fakeTargets) SalesTarget(_ context.Context, slug, outletID, from, to string) (float64, error) {
	f.slug, f.outlet, f.fromDay, f.toDay = slug, outletID, from, to
	return f.target, f.err
}

// The target is net of VAT, so it is compared with the net sales, not with the card's revenue.
func TestGetSummary_SalesTarget(t *testing.T) {
	summary := func(t *testing.T, targets *fakeTargets) map[string]any {
		t.Helper()
		h, client := newReportsTestHandler(t)
		h.SetSalesTargets(targets)
		tid, outletID := uuid.New(), uuid.New()
		client.Tenant.Create().SetID(tid).SetName("Demo").SetSlug("demo").SaveX(context.Background())
		seedCompletedSaleWithTax(t, client, tid, outletID, "SKU-1", "Widget", 1000, 160)
		rec := httptest.NewRecorder()
		h.GetSummary(rec, reportsRequest(t, tid, &outletID, ""))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 {
			t.Fatalf("status %d, %v: %s", rec.Code, err, rec.Body.String())
		}
		if targets.slug != "demo" || targets.outlet != outletID.String() || targets.fromDay == "" || targets.fromDay != targets.toDay {
			t.Errorf("asked treasury for %+v", targets)
		}
		return body
	}

	got := summary(t, &fakeTargets{target: 4000})
	if got["sales_target"] != 4000.0 || got["net_sales"] != 1000.0 || got["sales_target_pct"] != 25.0 || got["total_revenue"] != 1160.0 {
		t.Errorf("summary = %v", got)
	}
	for name, targets := range map[string]*fakeTargets{"no target set": {}, "treasury away": {err: errors.New("away")}} {
		if got := summary(t, targets); got["sales_target"] != nil || got["total_revenue"] != 1160.0 {
			t.Errorf("%s: summary = %v", name, got)
		}
	}
}

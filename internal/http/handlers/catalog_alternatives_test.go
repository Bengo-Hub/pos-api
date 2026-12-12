package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Bengo-Hub/httpware"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

// C37: the till asks pos-api for an item's interchangeable alternatives; pos-api passes the
// outlet to inventory-api (which owns the link) and returns its answer. Inventory down means
// "no alternatives", never an error at the till.
func TestGetItemAlternatives_ProxiesWithOutlet(t *testing.T) {
	var gotPath, gotOutlet string
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotOutlet = r.URL.Path, r.Header.Get("X-Outlet-ID")
		_, _ = w.Write([]byte(`{"enabled":true,"items":[{"item_id":"b","name":"Beta","available":3}]}`))
	}))
	defer inv.Close()
	t.Setenv("INVENTORY_API_URL", inv.URL)

	h := &CatalogHandler{log: zap.NewNop()}
	call := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Outlet-ID", "outlet-1")
		ctx := httpware.WithTenantSlug(req.Context(), "demo")
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", "item-a")
		rec := httptest.NewRecorder()
		h.GetItemAlternatives(rec, req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rc)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	out := call()
	if gotPath != "/v1/demo/inventory/items/item-a/alternatives" || gotOutlet != "outlet-1" {
		t.Fatalf("proxied to %q with outlet %q", gotPath, gotOutlet)
	}
	if out["enabled"] != true || len(out["items"].([]any)) != 1 {
		t.Fatalf("body: %v", out)
	}

	inv.Close()
	out = call()
	if out["enabled"] != false || len(out["items"].([]any)) != 0 {
		t.Fatalf("inventory down must read as no alternatives: %v", out)
	}
}

package orders

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// pathRecorder is a treasury stub that serves VAT16 for one tenant slug and records every path
// it is asked for, answering 400 to a tenantless path the way treasury does.
type pathRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (p *pathRecorder) resolver(t *testing.T, slug string) *TaxResolver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.paths = append(p.paths, r.URL.Path)
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/s2s//"):
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "tenant context required"})
		case r.URL.Path == "/api/v1/s2s/"+slug+"/taxes/VAT16":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "VAT16", "rate": 16, "tax_type": "vat", "kra_code": "B"})
		case r.URL.Path == "/api/v1/s2s/"+slug+"/tax-profile":
			_ = json.NewEncoder(w).Encode(map[string]any{"vat_active": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return NewTaxResolver(treasury.NewClient(srv.URL, "test-key", 5*time.Second), nil, zap.NewNop())
}

func (p *pathRecorder) tenantless() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var bad []string
	for _, path := range p.paths {
		if strings.Contains(path, "/s2s//") {
			bad = append(bad, path)
		}
	}
	return bad
}

// The live bug: the till's create-sale request carried no slug, so a coded line asked treasury
// for /s2s//taxes/D, got 400 "tenant context required" and lost its rate. With no slug from
// the caller, the service now finds it on the tenant row and the line keeps its 16%.
func TestResolveLineTaxes_EmptySlugUsesTheTenantRow(t *testing.T) {
	svc, client := newTestOrdersService(t)
	ctx := context.Background()
	ten := client.Tenant.Create().SetName("Shop").SetSlug("shop-" + uuid.NewString()[:8]).SaveX(ctx)
	rec := &pathRecorder{}
	svc.SetTaxResolver(rec.resolver(t, ten.Slug))

	lines := []OrderLineInput{{SKU: "CODED", TaxCodeID: "VAT16", UnitPrice: 100, Quantity: 1}}
	got := svc.ResolveLineTaxes(ctx, ten.ID, "", lines, OutletTaxFallback{})

	if bad := rec.tenantless(); len(bad) > 0 {
		t.Fatalf("treasury was called without a tenant: %v", bad)
	}
	if got[0].Rate != 16 || got[0].KRACode != "B" || got[0].Amount != 16 {
		t.Fatalf("got %+v, want VAT16 at 16%% (band B) resolved under the tenant's slug", got[0])
	}
}

// A tenant without a local row is sent by id rather than as an empty path segment.
func TestResolveLineTaxes_UnknownTenantIsSentByID(t *testing.T) {
	svc, _ := newTestOrdersService(t)
	tid := uuid.New()
	rec := &pathRecorder{}
	svc.SetTaxResolver(rec.resolver(t, tid.String()))

	lines := []OrderLineInput{{SKU: "CODED", TaxCodeID: "VAT16", UnitPrice: 100, Quantity: 1}}
	got := svc.ResolveLineTaxes(context.Background(), tid, "", lines, OutletTaxFallback{})

	if bad := rec.tenantless(); len(bad) > 0 {
		t.Fatalf("treasury was called without a tenant: %v", bad)
	}
	if got[0].Rate != 16 {
		t.Fatalf("got %+v, want the code resolved under the tenant id", got[0])
	}
}

// The resolver itself never sends a tenantless request, whoever calls it.
func TestTaxResolver_EmptyTenantNeverReachesTreasury(t *testing.T) {
	rec := &pathRecorder{}
	r := rec.resolver(t, "any")
	info, err := r.Resolve(context.Background(), "", "VAT16")
	if info != nil || err != nil {
		t.Fatalf("an empty tenant resolves to nothing, got %+v %v", info, err)
	}
	rec.mu.Lock()
	n := len(rec.paths)
	rec.mu.Unlock()
	if n != 0 {
		t.Fatalf("an empty tenant still called treasury %d times: %v", n, rec.paths)
	}
}

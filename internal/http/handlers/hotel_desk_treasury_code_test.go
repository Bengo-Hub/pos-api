package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// The hotel desk asks treasury the same way the till does: a code that already paid an invoice or
// an ordering order is refused with 409, and a treasury failure never blocks the desk.
func TestDeskRefusesCodeTreasuryHolds(t *testing.T) {
	h, _ := newHotelTestHandler(t)
	tid := uuid.New()
	used := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/s2s/hotel-tenant/payments/reference-check" || r.URL.Query().Get("method") != "mpesa_manual" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"used": used, "message": "already recorded on an invoice"})
	}))
	defer srv.Close()
	h.treasuryClient = treasury.NewClient(srv.URL, "k", 0)

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("tenantID", "hotel-tenant")
	ctx := context.WithValue(context.Background(), chi.RouteCtxKey, rctx)

	// The desk sends a sighted M-Pesa code as "mpesa"; it is checked as mpesa_manual.
	_, status, err := h.checkDeskTender(ctx, tid, "mpesa", "ul2404mcl8", "")
	if status != http.StatusConflict || !errors.Is(err, errDeskCodeUsed) {
		t.Fatalf("used in treasury: status %d err %v, want 409", status, err)
	}

	used = false
	if got, status, err := h.checkDeskTender(ctx, tid, "mpesa", "UL2404MCL9", ""); err != nil || status != 0 || got.Reference != "UL2404MCL9" {
		t.Fatalf("fresh code: %+v status %d err %v", got, status, err)
	}

	// Treasury down: fail open.
	srv.Close()
	if _, status, err := h.checkDeskTender(ctx, tid, "mpesa", "UL2404MCL7", ""); err != nil || status != 0 {
		t.Fatalf("treasury down: status %d err %v, want the desk to go on", status, err)
	}
}

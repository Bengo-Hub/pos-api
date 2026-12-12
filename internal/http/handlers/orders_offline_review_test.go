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
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// C13 item 4: an offline replay that fails a late approval check is accepted and flagged; an
// online request still gets the approval_required 422.
func TestRejectOrFlag_OfflineFlagsOnlineRejects(t *testing.T) {
	var flags []offlineReviewFlag
	rec := httptest.NewRecorder()
	if rejectOrFlag(rec, false, &flags, "price.override", "needs a manager") {
		t.Fatal("online request must stop")
	}
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "approval_required") {
		t.Fatalf("online: got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	if !rejectOrFlag(rec, true, &flags, "price.override", "needs a manager") {
		t.Fatal("offline replay must continue")
	}
	if rec.Body.Len() != 0 || len(flags) != 1 || flags[0].Check != "price.override" {
		t.Fatalf("offline: wrote %q flags=%v", rec.Body.String(), flags)
	}
	now := time.Now()
	if !isOfflineReplay(createOrderInput{OfflineCreatedAt: &now, ClientReference: "abc"}) {
		t.Fatal("offline replay not detected")
	}
	if isOfflineReplay(createOrderInput{ClientReference: "abc"}) {
		t.Fatal("online order detected as replay")
	}
}

// C13 item 8: a credit sale allowed offline against a cached limit flags the synced order,
// keeping flags it already had and replacing a repeat of the same check.
func TestFlagExistingOrder_MergesFlags(t *testing.T) {
	client := openSQLiteTestClient(t, "offline_credit_flag")
	ctx := context.Background()
	tid := uuid.New()
	meta := withOfflineReview(map[string]any{"keep": "me"},
		[]offlineReviewFlag{{Check: "price.override", Reason: "no manager"}})
	o, err := client.POSOrder.Create().
		SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("POS-9").SetStatus("completed").SetSubtotal(10).SetTaxTotal(0).
		SetTotalAmount(10).SetPaidTotal(10).SetMetadata(meta).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	for i := 0; i < 2; i++ {
		if err := flagExistingOrder(r, client, tid, o.ID, offlineReviewFlag{Check: "offline_credit", Reason: "cached"}); err != nil {
			t.Fatal(err)
		}
	}
	got := client.POSOrder.GetX(ctx, o.ID).Metadata
	if got["keep"] != "me" {
		t.Fatalf("other metadata lost: %v", got)
	}
	rv := got[offlineReviewMetaKey].(map[string]any)
	if rv["status"] != "pending" || len(rv["flags"].([]any)) != 2 {
		t.Fatalf("want 2 pending flags, got %v", rv)
	}
	if err := flagExistingOrder(r, client, uuid.New(), o.ID, offlineReviewFlag{Check: "x"}); err == nil {
		t.Fatal("another tenant's order must not be flagged")
	}
}

func TestOfflineReview_ListAndResolve(t *testing.T) {
	client := openSQLiteTestClient(t, "offline_review")
	ctx := context.Background()
	tid := uuid.New()
	meta := withOfflineReview(map[string]any{"offline": map[string]any{"synced_at": "x"}},
		[]offlineReviewFlag{{Check: "promotion_limit_reached", Reason: "limit used"}})
	flagged, err := client.POSOrder.Create().
		SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("POS-1").SetStatus("completed").SetSubtotal(100).SetTaxTotal(0).
		SetTotalAmount(100).SetPaidTotal(100).SetMetadata(meta).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.POSOrder.Create().
		SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("POS-2").SetStatus("completed").SetSubtotal(50).SetTaxTotal(0).
		SetTotalAmount(50).SetPaidTotal(50).Save(ctx); err != nil {
		t.Fatal(err)
	}
	h := NewPOSOrderHandler(zap.NewNop(), client, nil, nil)
	withTenant := func(r *http.Request, orderID string) *http.Request {
		c := httpware.WithTenantID(r.Context(), tid.String())
		c = authclient.ContextWithClaims(c, &authclient.Claims{})
		rc := chi.NewRouteContext()
		rc.URLParams.Add("orderID", orderID)
		return r.WithContext(context.WithValue(c, chi.RouteCtxKey, rc))
	}

	rec := httptest.NewRecorder()
	h.ListOfflineReview(rec, withTenant(httptest.NewRequest(http.MethodGet, "/", nil), ""))
	var list struct{ Data []map[string]any }
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != 200 || len(list.Data) != 1 || list.Data[0]["order_number"] != "POS-1" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}

	// A note is required.
	rec = httptest.NewRecorder()
	h.ResolveOfflineReview(rec, withTenant(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"resolution":"accepted"}`)), flagged.ID.String()))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing note: want 400, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ResolveOfflineReview(rec, withTenant(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"resolution":"accepted","note":"promo honoured"}`)), flagged.ID.String()))
	if rec.Code != 200 {
		t.Fatalf("resolve: %d %s", rec.Code, rec.Body.String())
	}
	got, _ := client.POSOrder.Get(ctx, flagged.ID)
	review := got.Metadata[offlineReviewMetaKey].(map[string]any)
	if review["status"] != "accepted" || review["note"] != "promo honoured" {
		t.Fatalf("review not stored: %v", review)
	}
	// Resolved sales leave the queue; a second resolve is refused.
	rec = httptest.NewRecorder()
	h.ListOfflineReview(rec, withTenant(httptest.NewRequest(http.MethodGet, "/", nil), ""))
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Data) != 0 {
		t.Fatalf("resolved sale still listed: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ResolveOfflineReview(rec, withTenant(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"resolution":"accepted","note":"again"}`)), flagged.ID.String()))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second resolve: want 409, got %d", rec.Code)
	}
}

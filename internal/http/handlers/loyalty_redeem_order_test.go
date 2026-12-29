package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
)

// redeemFixture is an account with 2,000 points at KES 1 a point, and a KES 1,800 unpaid order.
func redeemFixture(t *testing.T) (*LoyaltyHandler, *ent.Client, uuid.UUID, *ent.LoyaltyAccount, *ent.POSOrder) {
	t.Helper()
	ctx := context.Background()
	db := openSQLiteTestClient(t, "loyalty_redeem_order")
	tid := uuid.New()
	prog := db.LoyaltyProgram.Create().SetTenantID(tid).SetName("Points").SetRedeemRate(1).SetIsActive(true).SaveX(ctx)
	acc := db.LoyaltyAccount.Create().SetTenantID(tid).SetProgramID(prog.ID).SetCustomerPhone("0700000001").
		SetCustomerName("Test").SetPointsBalance(2000).SaveX(ctx)
	order := db.POSOrder.Create().SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("ORD-" + uuid.NewString()[:8]).SetStatus(orders.StatusDraft).
		SetSubtotal(1800).SetTaxTotal(0).SetTotalAmount(1800).SaveX(ctx)

	h := NewLoyaltyHandler(zap.NewNop(), db, nil)
	h.SetSettlement(payments.NewService(db, orders.NewService(db, orders.Config{DefaultCurrency: "KES"}, zap.NewNop()), "KES", zap.NewNop()))
	return h, db, tid, acc, order
}

func redeem(t *testing.T, h *LoyaltyHandler, tid, accountID, orderID uuid.UUID, points int) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	h.RedeemToOrder(w, referralRequest(t, tid, accountID, map[string]any{"order_id": orderID.String(), "points": points}))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// Points that cover the bill close the sale like any other payment. Before this the points were
// taken and the sale stayed a draft, ready to be rung up again.
func TestRedeemToOrderClosesAPaidSale(t *testing.T) {
	h, db, tid, acc, order := redeemFixture(t)
	code, body := redeem(t, h, tid, acc.ID, order.ID, 1800)
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %v", code, body)
	}
	if got := db.POSOrder.GetX(context.Background(), order.ID); got.Status != orders.StatusCompleted || got.PaidTotal != 1800 {
		t.Errorf("order = %s paid %v, want completed 1800", got.Status, got.PaidTotal)
	}
	if body["order_status"] != orders.StatusCompleted || body["outstanding"] != 0.0 {
		t.Errorf("reply = %v / %v, want completed / 0", body["order_status"], body["outstanding"])
	}

	// A second tap must not take points for a sale that is already paid.
	if code, _ := redeem(t, h, tid, acc.ID, order.ID, 200); code != http.StatusConflict {
		t.Errorf("second redemption = %d, want 409", code)
	}
	if got := db.LoyaltyAccount.GetX(context.Background(), acc.ID); got.PointsBalance != 200 {
		t.Errorf("points left = %d, want 200", got.PointsBalance)
	}
}

func TestRedeemToOrderReportsTheBalance(t *testing.T) {
	h, db, tid, acc, order := redeemFixture(t)
	code, body := redeem(t, h, tid, acc.ID, order.ID, 1600)
	if code != http.StatusOK || body["order_status"] != orders.StatusDraft || body["outstanding"] != 200.0 {
		t.Fatalf("got %d %v / %v, want 200 draft / 200", code, body["order_status"], body["outstanding"])
	}
	if got := db.POSOrder.GetX(context.Background(), order.ID); got.Status != orders.StatusDraft {
		t.Errorf("order = %s, want draft", got.Status)
	}
}

// The order id comes from the till, so it is checked against the signed-in business.
func TestRedeemToOrderRefusesAnotherBusinessOrder(t *testing.T) {
	h, db, tid, acc, _ := redeemFixture(t)
	ctx := context.Background()
	other := db.POSOrder.Create().SetTenantID(uuid.New()).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
		SetOrderNumber("ORD-other").SetStatus(orders.StatusDraft).
		SetSubtotal(500).SetTaxTotal(0).SetTotalAmount(500).SaveX(ctx)
	if code, _ := redeem(t, h, tid, acc.ID, other.ID, 500); code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", code)
	}
	if n := db.POSPayment.Query().CountX(ctx); n != 0 {
		t.Errorf("payments recorded = %d, want 0", n)
	}
	if got := db.LoyaltyAccount.GetX(ctx, acc.ID); got.PointsBalance != 2000 {
		t.Errorf("points = %d, want 2000 untouched", got.PointsBalance)
	}
}

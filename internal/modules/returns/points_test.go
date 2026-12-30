package returns

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/modules/payments"
)

// seedPointsSale is a 500 sale paid with loyalty points for pointsValue (two points per shilling,
// the row the till writes) and with cash for the rest. The customer has 50 points left.
func seedPointsSale(t *testing.T, client *ent.Client, pointsValue float64) (*ent.POSOrder, *ent.LoyaltyAccount) {
	t.Helper()
	ctx := context.Background()
	order := seedOrder(t, client, uuid.New(), uuid.New(), "completed")
	prog := client.LoyaltyProgram.Create().SetTenantID(order.TenantID).SetName("Points").SetRedeemRate(0.5).SetIsActive(true).SaveX(ctx)
	acc := client.LoyaltyAccount.Create().SetTenantID(order.TenantID).SetProgramID(prog.ID).
		SetCustomerPhone("0700000001").SetCustomerName("Test").SetPointsBalance(50).SetLifetimePoints(2000).SaveX(ctx)
	points := int(pointsValue * 2)
	client.POSPayment.Create().
		SetOrderID(order.ID).SetTenderID(uuid.New()).SetAmount(pointsValue).SetCurrency("KES").SetStatus(payments.StatusCompleted).
		SetPaymentData(map[string]any{"loyalty_account_id": acc.ID.String(), "points_redeemed": points}).SaveX(ctx)
	client.LoyaltyTransaction.Create().SetTenantID(order.TenantID).SetAccountID(acc.ID).SetOrderID(order.ID).
		SetTypeField("redeem").SetPoints(-points).SetBalanceAfter(50).ExecX(ctx)
	if cash := 500 - pointsValue; cash > 0 {
		seedPayment(t, client, order.ID, "cash", cash)
	}
	return order, acc
}

func balance(client *ent.Client, acc *ent.LoyaltyAccount) int {
	return client.LoyaltyAccount.GetX(context.Background(), acc.ID).PointsBalance
}

// The part of a return that was paid with points comes back as points whatever method staff picked;
// only the rest is refunded, and only that leaves the drawer.
func TestCompleteReturnGivesThePointsPartBack(t *testing.T) {
	type portion struct {
		amount           float64
		channel, refType string
	}
	replacement := []LineInput{{CatalogItemID: uuid.New(), SKU: "SKU-2", Name: "Replacement", Quantity: 1, UnitPrice: 100, TotalPrice: 100}}
	cash, storeCredit := posreturn.RefundChannelCash, posreturn.RefundChannelStoreCredit
	for _, tc := range []struct {
		name        string
		pointsValue float64
		rtype       posreturn.ReturnType
		stored      *posreturn.RefundChannel
		req         CompleteReturnRequest
		want        []portion
		channel     posreturn.RefundChannel
		points      int
		cashOut     any
	}{
		{
			name: "part points, part cash", pointsValue: 200, rtype: posreturn.ReturnTypeRefund,
			want:    []portion{{150, "cash", "pos_return"}, {100, "loyalty", RestRefundReferenceType}},
			channel: posreturn.RefundChannelCash, points: 200, cashOut: 150.0,
		},
		{
			name: "all points, cash picked", pointsValue: 500, rtype: posreturn.ReturnTypeRefund, stored: &cash,
			req:     CompleteReturnRequest{RefundChannel: "cash"},
			want:    []portion{{250, "loyalty", "pos_return"}},
			channel: posreturn.RefundChannelLoyalty, points: 500,
		},
		{
			name: "store credit for the money part only", pointsValue: 200, rtype: posreturn.ReturnTypeStoreCredit, stored: &storeCredit,
			want:    []portion{{150, "store_credit", "pos_return"}, {100, "loyalty", RestRefundReferenceType}},
			channel: posreturn.RefundChannelStoreCredit, points: 200,
		},
		{
			name: "all points, store credit asked", pointsValue: 500, rtype: posreturn.ReturnTypeStoreCredit,
			want:    []portion{{250, "loyalty", "pos_return"}},
			channel: posreturn.RefundChannelLoyalty, points: 500,
		},
		{
			// 100 of the 250 pays for the replacement, 60 of the 150 left over was paid with points.
			name: "exchange leftover", pointsValue: 200, rtype: posreturn.ReturnTypeExchange,
			req:     CompleteReturnRequest{ExchangeLines: replacement},
			want:    []portion{{190, "cash", "pos_return"}, {60, "loyalty", RestRefundReferenceType}},
			channel: posreturn.RefundChannelCash, points: 120, cashOut: 90.0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client, rec := newRefundTestService(t)
			order, acc := seedPointsSale(t, client, tc.pointsValue)
			ret := seedApprovedReturn(t, client, order, tc.rtype, tc.stored)

			done := complete(t, svc, ret, tc.req)
			calls := rec.sent()
			if len(calls) != len(tc.want) {
				t.Fatalf("treasury refunds = %+v, want %+v", calls, tc.want)
			}
			for i, w := range tc.want {
				if c := calls[i]; c.Amount != w.amount || c.RefundChannel != w.channel || c.ReferenceType != w.refType {
					t.Errorf("refund %d = %v %q %q, want %+v", i, c.Amount, c.RefundChannel, c.ReferenceType, w)
				}
			}
			if done.RefundChannel == nil || *done.RefundChannel != tc.channel {
				t.Errorf("stored channel = %v, want %q", done.RefundChannel, tc.channel)
			}
			if got := balance(client, acc); got != 50+tc.points {
				t.Errorf("points balance = %d, want %d", got, 50+tc.points)
			}
			if done.Metadata[MetaCashPaidOut] != tc.cashOut {
				t.Errorf("cash paid out = %v, want %v", done.Metadata[MetaCashPaidOut], tc.cashOut)
			}
			p := svc.completedPayload(context.Background(), done, nil, "")
			if len(tc.want) > 1 && p["ledger_refund_amount"] != tc.want[0].amount {
				t.Errorf("ledger_refund_amount = %v, want %v", p["ledger_refund_amount"], tc.want[0].amount)
			}
		})
	}
}

// Two returns of half the sale each give back every point and never more.
func TestCompleteReturnTwiceGivesAllPointsBackOnce(t *testing.T) {
	svc, client, rec := newRefundTestService(t)
	order, acc := seedPointsSale(t, client, 200)
	for i, want := range []int{250, 450} {
		complete(t, svc, seedApprovedReturn(t, client, order, posreturn.ReturnTypeRefund, nil), CompleteReturnRequest{})
		if got := balance(client, acc); got != want {
			t.Fatalf("after return %d: points balance = %d, want %d", i+1, got, want)
		}
	}
	// A third one (more than the sale) has no points left to give.
	complete(t, svc, seedApprovedReturn(t, client, order, posreturn.ReturnTypeRefund, nil), CompleteReturnRequest{})
	if got := balance(client, acc); got != 450 {
		t.Errorf("points balance = %d, want 450", got)
	}
	sum := map[string]float64{}
	for _, c := range rec.sent() {
		sum[c.RefundChannel] += c.Amount
	}
	if sum["loyalty"] != 200 {
		t.Errorf("points refunded for %v, want 200", sum["loyalty"])
	}
}

// When treasury is away the points still come back, and the refund of that part is sent on a retry.
func TestPointsRestIsRetried(t *testing.T) {
	svc, client, rec := newRefundTestService(t)
	order, acc := seedPointsSale(t, client, 200)
	rec.mu.Lock()
	rec.failRefType = RestRefundReferenceType
	rec.mu.Unlock()
	done := complete(t, svc, seedApprovedReturn(t, client, order, posreturn.ReturnTypeRefund, nil), CompleteReturnRequest{})
	if done.Metadata[pointsRest.key("pending")] != true || balance(client, acc) != 250 {
		t.Fatalf("pending %v, balance %d; want true and 250", done.Metadata[pointsRest.key("pending")], balance(client, acc))
	}
	rec.mu.Lock()
	rec.failRefType = ""
	rec.mu.Unlock()
	for i, want := range []int{1, 0} {
		if n := svc.RetryPendingRests(context.Background()); n != want {
			t.Errorf("retry %d sent %d, want %d", i, n, want)
		}
	}
	calls := rec.sent()
	if len(calls) != 2 || calls[1].Amount != 100 || calls[1].RefundChannel != "loyalty" || calls[1].ReferenceID != pointsRest.refundID(done.ID).String() {
		t.Errorf("treasury refunds = %+v, want the main one, then 100 loyalty under its own id", calls)
	}
	if got := balance(client, acc); got != 250 {
		t.Errorf("points balance after the retry = %d, want 250", got)
	}
}

// A deleted loyalty account cannot take points back, so the whole return is refunded as money.
func TestReturnWithoutALoyaltyAccountRefundsMoney(t *testing.T) {
	svc, client, rec := newRefundTestService(t)
	order, acc := seedPointsSale(t, client, 200)
	client.LoyaltyAccount.DeleteOneID(acc.ID).ExecX(context.Background())

	done := complete(t, svc, seedApprovedReturn(t, client, order, posreturn.ReturnTypeRefund, nil), CompleteReturnRequest{})
	if got := onlyRefund(t, rec); got.Amount != 250 || got.RefundChannel != "cash" {
		t.Errorf("treasury refund = %v %q, want 250 cash", got.Amount, got.RefundChannel)
	}
	if _, ok := done.Metadata[MetaPointsValue]; ok {
		t.Errorf("points value = %v, want none", done.Metadata[MetaPointsValue])
	}
}

package reversals

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	entpospayment "github.com/bengobox/pos-service/internal/ent/pospayment"
	"github.com/bengobox/pos-service/internal/modules/payments"
)

// seedPointsPayment turns the sale's "loyalty" payment into the row the till writes (the redeemed
// points and no method) and records the redemption: points paid, balance left.
func seedPointsPayment(t *testing.T, client *ent.Client, rev *ent.POSReversal, points, balance int) *ent.LoyaltyAccount {
	t.Helper()
	ctx := context.Background()
	prog := client.LoyaltyProgram.Create().SetTenantID(rev.TenantID).SetName("Points").SetRedeemRate(1).SetIsActive(true).SaveX(ctx)
	acc := client.LoyaltyAccount.Create().SetTenantID(rev.TenantID).SetProgramID(prog.ID).
		SetCustomerPhone("0700000001").SetCustomerName("Test").SetPointsBalance(balance).SetLifetimePoints(900).SaveX(ctx)
	for _, p := range client.POSPayment.Query().Where(entpospayment.OrderID(rev.OrderID)).AllX(ctx) {
		if p.PaymentData["method"] == "loyalty" {
			p.Update().SetPaymentData(map[string]any{"loyalty_account_id": acc.ID.String(), "points_redeemed": points}).ExecX(ctx)
		}
	}
	client.LoyaltyTransaction.Create().SetTenantID(rev.TenantID).SetAccountID(acc.ID).SetOrderID(rev.OrderID).
		SetTypeField("redeem").SetPoints(-points).SetBalanceAfter(balance).ExecX(ctx)
	return acc
}

// Undoing a sale paid with points gives the points back and pays no cash for them. Before this the
// points part was refunded as cash and the points were gone.
func TestReversalGivesRedeemedPointsBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope string
		qty   float64
		pays  []pay
		want  []wantPortion
		// balance after: 50 points were left, 2 points were paid per shilling.
		balance int
	}{
		{
			name: "whole sale", scope: "full", qty: 3,
			pays:    []pay{{"cash", 100, 0}, {"loyalty", 200, 10}},
			want:    []wantPortion{{"cash", "pos_return", "cash", 100, 20}, {payments.RefundChannelLoyalty, ReversalRestReferenceType, "loyalty", 200, 40}},
			balance: 450,
		},
		{
			// The newest payment gives way first: 100 of the 200 paid with points.
			name: "one unit of three", scope: "partial", qty: 1,
			pays:    []pay{{"cash", 100, 10}, {"loyalty", 200, 0}},
			want:    []wantPortion{{payments.RefundChannelLoyalty, ReversalRestReferenceType, "", 100, 20}},
			balance: 250,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rec, trc := newRecordingTreasuryServer(t)
			svc, client := newTestReversalsService(t, trc)
			rev := seedTenderReversal(t, svc, client, tc.scope, tc.qty, false, tc.pays...)
			acc := seedPointsPayment(t, client, rev, 400, 50)

			runReversalMoneySteps(t, svc, rev)
			checkPortions(t, rev, recordedCalls(rec), tc.want)

			for range 2 { // the Retry endpoint may run the step again
				if _, _, _, err := svc.stepLoyaltyCommission(ctx, rev); err != nil {
					t.Fatalf("stepLoyaltyCommission: %v", err)
				}
				got := client.LoyaltyAccount.GetX(ctx, acc.ID)
				if got.PointsBalance != tc.balance || got.LifetimePoints != 900 {
					t.Errorf("points = %d (lifetime %d), want %d (900)", got.PointsBalance, got.LifetimePoints, tc.balance)
				}
			}
		})
	}
}

// A sale with no points payment leaves every loyalty account alone.
func TestReversalWithoutPointsReturnsNone(t *testing.T) {
	ctx := context.Background()
	_, trc := newRecordingTreasuryServer(t)
	svc, client := newTestReversalsService(t, trc)
	rev := seedTenderReversal(t, svc, client, "full", 3, false, pay{"cash", 300, 0})
	other := *rev
	other.OrderID = uuid.New()
	acc := seedPointsPayment(t, client, &other, 400, 50)

	runReversalMoneySteps(t, svc, rev)
	if _, _, _, err := svc.stepLoyaltyCommission(ctx, rev); err != nil {
		t.Fatalf("stepLoyaltyCommission: %v", err)
	}
	if got := client.LoyaltyAccount.GetX(ctx, acc.ID).PointsBalance; got != 50 {
		t.Errorf("points = %d, want 50", got)
	}
}

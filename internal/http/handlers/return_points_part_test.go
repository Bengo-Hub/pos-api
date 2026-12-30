package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent/posreturn"
)

// The return detail carries the part that will come back as loyalty points, so pos-ui tells the
// cashier to hand over only the rest. A completed return and an exchange carry none.
func TestReturnDetailPointsPart(t *testing.T) {
	client := openSQLiteTestClient(t, "return_points_part")
	h := NewReturnHandler(zap.NewNop(), client, nil)
	ctx := context.Background()
	tid, outlet := uuid.New(), uuid.New()

	for _, tc := range []struct {
		name   string
		points float64
		rtype  posreturn.ReturnType
		status posreturn.Status
		want   float64
	}{
		{"part points", 400, posreturn.ReturnTypeRefund, posreturn.StatusApproved, 200},
		{"no points", 0, posreturn.ReturnTypeRefund, posreturn.StatusApproved, 0},
		{"exchange", 400, posreturn.ReturnTypeExchange, posreturn.StatusApproved, 0},
		{"completed", 400, posreturn.ReturnTypeRefund, posreturn.StatusCompleted, 0},
	} {
		order := client.POSOrder.Create().
			SetTenantID(tid).SetOutletID(outlet).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
			SetOrderNumber("ORD-" + uuid.NewString()[:6]).SetStatus("completed").
			SetSubtotal(1160).SetTaxTotal(0).SetTotalAmount(1160).SetPaidTotal(1160).
			SaveX(ctx)
		pay := func(amount float64, data map[string]any) {
			client.POSPayment.Create().SetOrderID(order.ID).SetTenderID(uuid.New()).SetAmount(amount).
				SetCurrency("KES").SetStatus("completed").SetPaymentData(data).ExecX(ctx)
		}
		if tc.points > 0 {
			pay(tc.points, map[string]any{"points_redeemed": 800})
		}
		pay(1160-tc.points, map[string]any{"method": "cash"})
		ret := client.POSReturn.Create().
			SetTenantID(tid).SetOutletID(outlet).SetOrderID(order.ID).SetReturnNumber("RET-" + uuid.NewString()[:6]).
			SetReturnType(tc.rtype).SetStatus(tc.status).SetReason("x").
			SetRefundAmount(580).SetRequestedBy(uuid.New()).
			SaveX(ctx)
		if got := h.withOrderNumber(ctx, tid, ret).PointsPart; got != tc.want {
			t.Errorf("%s: points_part = %v, want %v", tc.name, got, tc.want)
		}
	}
}

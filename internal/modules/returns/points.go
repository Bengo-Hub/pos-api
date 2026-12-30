package returns

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/Bengo-Hub/httpware/money"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	"github.com/bengobox/pos-service/internal/modules/customers"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/salecorrection"
)

// PointsPart is how much of amount, the value a return hands back, was paid with loyalty points. That
// part comes back as points and only the rest as money, whatever refund method is picked (owner
// decision 2026-12-30), so nobody turns points into cash by returning goods.
//
// Points and money paid for every item of the sale in the same proportion, so a return of half the
// sale gives half the points back. It never exceeds what earlier returns left. share is value as a
// part of what is left, the figure salecorrection.ReturnRedeemedPointsTx takes.
func PointsPart(ctx context.Context, client *ent.Client, ret *ent.POSReturn, amount float64) (value, share float64, err error) {
	if amount <= 0.009 {
		return 0, 0, nil
	}
	pays, err := client.POSPayment.Query().
		Where(
			pospayment.OrderID(ret.OrderID),
			pospayment.Status(payments.StatusCompleted),
			pospayment.HasOrderWith(entposorder.TenantID(ret.TenantID)),
		).
		All(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("load the sale's payments: %w", err)
	}
	paid := 0.0
	for _, p := range pays {
		if payments.IsPointsPayment(p) {
			paid += p.Amount
		}
	}
	if paid <= 0.009 {
		return 0, 0, nil
	}
	order, err := client.POSOrder.Query().
		Where(entposorder.ID(ret.OrderID), entposorder.TenantID(ret.TenantID)).
		Only(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("load the sale: %w", err)
	}
	back, err := salecorrection.PointsValueReturned(ctx, client, ret.TenantID, ret.OrderID)
	if err != nil {
		return 0, 0, err
	}
	open := money.Round2(paid - back)
	if open <= 0.009 {
		return 0, 0, nil
	}
	value = amount
	if order.TotalAmount > paid {
		value = amount * paid / order.TotalAmount
	}
	value = math.Min(money.Round2(value), open)
	return value, value / open, nil
}

// returnPoints gives the points part of a return back to the customer inside tx, so it is saved only
// when the return completes. It returns the part's value in money and the number of points. When the
// loyalty account no longer exists there is nobody to give points to, and the whole return is
// refunded by the chosen method.
func (s *Service) returnPoints(ctx context.Context, tx *ent.Tx, ret *ent.POSReturn, amount float64) (float64, int, error) {
	value, share, err := PointsPart(ctx, s.client, ret, amount)
	if err != nil || value <= 0.009 {
		return 0, 0, err
	}
	points, err := salecorrection.ReturnRedeemedPointsTx(ctx, tx, ret.TenantID, ret.OrderID, share, ret.ReturnNumber)
	if ent.IsNotFound(err) || errors.Is(err, customers.ErrMergeChainBroken) {
		s.log.Warn("return: the loyalty account that paid is gone, the points part is refunded as money",
			zap.String("return_id", ret.ID.String()), zap.Float64("amount", value))
		return 0, 0, nil
	}
	if err != nil || points == 0 {
		return 0, 0, err
	}
	return value, points, nil
}

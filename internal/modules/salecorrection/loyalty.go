// Package salecorrection holds loyalty/commission clawback logic shared by every flow that
// reverses value on a finalized POS sale — the reversals engine (non-fiscalized in-place
// reductions, the platform-owner Txn Reversal tool, saledelete's fiscalized branch) and the
// returns engine's admin Edit-Sale auto-complete path (fiscalized reductions). Extracted out
// of internal/modules/reversals so routing a fiscalized reduction through a POSReturn instead
// of a POSReversal doesn't silently regress this clawback — before this extraction it only
// existed inside the reversals package.
package salecorrection

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entcommissionrecord "github.com/bengobox/pos-service/internal/ent/commissionrecord"
	entla "github.com/bengobox/pos-service/internal/ent/loyaltyaccount"
	entloyaltytransaction "github.com/bengobox/pos-service/internal/ent/loyaltytransaction"
	entposreturn "github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/modules/customers"
)

// ReverseLoyalty claws back a prorated share of the points an order earned (auto-earn +
// referral bonus, both keyed on order_id), floored at 0 so a balance already spent elsewhere
// never goes negative. Records a "reversal"-typed LoyaltyTransaction for audit. reasonRef is
// the correcting record's own reference (a reversal number or return number) recorded in the
// transaction note. ratio is 1.0 for a full reversal/return, or the reversed/returned
// fraction of the order's total for a partial one.
func ReverseLoyalty(ctx context.Context, log *zap.Logger, client *ent.Client, tenantID, orderID uuid.UUID, ratio float64, reasonRef string) string {
	txns, err := client.LoyaltyTransaction.Query().
		Where(
			entloyaltytransaction.TenantID(tenantID),
			entloyaltytransaction.OrderID(orderID),
			entloyaltytransaction.TypeFieldIn("earn", "referral"),
		).
		All(ctx)
	if err != nil || len(txns) == 0 {
		return ""
	}

	byAccount := map[uuid.UUID]int{}
	for _, t := range txns {
		if t.Points > 0 {
			byAccount[t.AccountID] += t.Points
		}
	}

	var parts []string
	for accountID, earned := range byAccount {
		clawback := int(math.Round(float64(earned) * ratio))
		if clawback <= 0 {
			continue
		}
		// Locked read-modify-write: two concurrent corrections against the same account
		// (e.g. a Retry racing a fresh edit) would otherwise both load the same
		// acc.PointsBalance here and both compute/save from it — a lost update that claws
		// back points twice. ForUpdate() makes the second caller wait for the first commit,
		// so it re-derives from the already-decremented balance.
		tx, txErr := client.Tx(ctx)
		if txErr != nil {
			log.Warn("clawback: loyalty tx start failed", zap.String("account_id", accountID.String()), zap.Error(txErr))
			continue
		}
		acc, err := tx.LoyaltyAccount.Query().Where(entla.ID(accountID), entla.TenantID(tenantID)).ForUpdate().Only(ctx)
		if err != nil {
			_ = tx.Rollback()
			log.Warn("clawback: loyalty account lookup failed", zap.String("account_id", accountID.String()), zap.Error(err))
			continue
		}
		actual := clawback
		if actual > acc.PointsBalance {
			actual = acc.PointsBalance // can't claw into points already redeemed elsewhere
		}
		if actual <= 0 {
			_ = tx.Rollback()
			continue
		}
		newBalance := acc.PointsBalance - actual
		newLifetime := acc.LifetimePoints - actual
		if newLifetime < 0 {
			newLifetime = 0
		}
		if _, err := tx.LoyaltyAccount.UpdateOneID(accountID).SetPointsBalance(newBalance).SetLifetimePoints(newLifetime).Save(ctx); err != nil {
			_ = tx.Rollback()
			log.Warn("clawback: loyalty balance update failed", zap.String("account_id", accountID.String()), zap.Error(err))
			continue
		}
		if _, err := tx.LoyaltyTransaction.Create().
			SetTenantID(tenantID).
			SetAccountID(accountID).
			SetOrderID(orderID).
			SetTypeField("reversal").
			SetPoints(-actual).
			SetBalanceAfter(newBalance).
			SetNotes(fmt.Sprintf("Correction %s: clawed back %d of %d earned point(s)", reasonRef, actual, earned)).
			Save(ctx); err != nil {
			log.Warn("clawback: loyalty transaction write failed", zap.Error(err))
		}
		if err := tx.Commit(); err != nil {
			log.Warn("clawback: loyalty tx commit failed", zap.String("account_id", accountID.String()), zap.Error(err))
			continue
		}
		parts = append(parts, fmt.Sprintf("%d loyalty pt(s) clawed back", actual))
	}
	return strings.Join(parts, ", ")
}

// ReturnRedeemedPoints gives back the points a customer paid an order with, when that part of the
// sale is undone. share is the part of the points payment being undone (1 for all of it). It counts
// from what earlier corrections have not given back yet, and a second call with the same reasonRef
// returns nothing, so a retried step never gives points twice. Lifetime points stay as they are:
// redeeming never lowered them.
func ReturnRedeemedPoints(ctx context.Context, client *ent.Client, tenantID, orderID uuid.UUID, share float64, reasonRef string) (string, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no effect after Commit
	returned, err := ReturnRedeemedPointsTx(ctx, tx, tenantID, orderID, share, reasonRef)
	if err != nil || returned == 0 {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("return points: %w", err)
	}
	return fmt.Sprintf("%d loyalty pt(s) given back", returned), nil
}

// ReturnRedeemedPointsTx is ReturnRedeemedPoints inside the caller's transaction, so the points come
// back only when the rest of the caller's work is saved too. It returns the number of points.
func ReturnRedeemedPointsTx(ctx context.Context, tx *ent.Tx, tenantID, orderID uuid.UUID, share float64, reasonRef string) (int, error) {
	redeemed, err := tx.LoyaltyTransaction.Query().
		Where(
			entloyaltytransaction.TenantID(tenantID),
			entloyaltytransaction.OrderID(orderID),
			entloyaltytransaction.TypeField("redeem"),
		).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("load redeemed points: %w", err)
	}
	accounts := map[uuid.UUID]bool{}
	for _, t := range redeemed {
		accounts[t.AccountID] = true
	}

	notePrefix := fmt.Sprintf("Correction %s: returned ", reasonRef)
	returned := 0
	for accountID := range accounts {
		// Locked before the sums are read, so two corrections of one sale never both return them. A
		// merged account is followed to the one that took over its points and transactions.
		acc, err := customers.LockAccount(ctx, tx, tenantID, accountID, true)
		if err != nil {
			return 0, fmt.Errorf("load loyalty account: %w", err)
		}
		txns, err := tx.LoyaltyTransaction.Query().
			Where(
				entloyaltytransaction.TenantID(tenantID),
				entloyaltytransaction.OrderID(orderID),
				entloyaltytransaction.AccountID(acc.ID),
				entloyaltytransaction.TypeFieldIn("redeem", "reversal"),
			).
			All(ctx)
		if err != nil {
			return 0, fmt.Errorf("load loyalty transactions: %w", err)
		}
		open, done := 0, false
		for _, t := range txns {
			switch {
			case t.TypeField == "redeem":
				open -= t.Points
			case t.Points > 0:
				open -= t.Points
				done = done || strings.HasPrefix(t.Notes, notePrefix)
			}
		}
		back := int(math.Round(float64(open) * share))
		if done || back <= 0 {
			continue
		}
		balance := acc.PointsBalance + back
		if err := tx.LoyaltyAccount.UpdateOneID(acc.ID).SetPointsBalance(balance).Exec(ctx); err != nil {
			return 0, fmt.Errorf("return points: %w", err)
		}
		if err := tx.LoyaltyTransaction.Create().
			SetTenantID(tenantID).
			SetAccountID(acc.ID).
			SetOrderID(orderID).
			SetTypeField("reversal").
			SetPoints(back).
			SetBalanceAfter(balance).
			SetNotes(fmt.Sprintf("%s%d point(s) paid on the sale", notePrefix, back)).
			Exec(ctx); err != nil {
			return 0, fmt.Errorf("record returned points: %w", err)
		}
		returned += back
	}
	return returned, nil
}

// MetaPointsValue is the return metadata key holding the part of a completed return, in money, that
// was given back as loyalty points.
const MetaPointsValue = "points_value"

// PointsValueReturned is the part of an order's points payment that its completed returns already
// gave back, in money.
func PointsValueReturned(ctx context.Context, client *ent.Client, tenantID, orderID uuid.UUID) (float64, error) {
	rets, err := client.POSReturn.Query().
		Where(entposreturn.TenantID(tenantID), entposreturn.OrderID(orderID), entposreturn.StatusEQ(entposreturn.StatusCompleted)).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("load the sale's returns: %w", err)
	}
	sum := 0.0
	for _, r := range rets {
		v, _ := r.Metadata[MetaPointsValue].(float64)
		sum += v
	}
	return sum, nil
}

// ReverseCommission voids the still-pending CommissionRecord(s) tied to an order (or, when
// skus is non-empty, only those matching the reversed/returned lines' SKUs — CommissionRecord.
// order_line_id is never populated by the auto-create path, so SKU is the reliable
// correlation key). Already-paid commissions are left untouched (can't claw back a payout
// automatically) and counted separately so the detail is honest about what wasn't recovered.
func ReverseCommission(ctx context.Context, log *zap.Logger, client *ent.Client, tenantID, orderID uuid.UUID, skus map[string]bool, reasonRef string) string {
	recs, err := client.CommissionRecord.Query().
		Where(entcommissionrecord.TenantID(tenantID), entcommissionrecord.OrderID(orderID)).
		All(ctx)
	if err != nil || len(recs) == 0 {
		return ""
	}

	inScope := func(r *ent.CommissionRecord) bool {
		return len(skus) == 0 || skus[r.ServiceSku]
	}

	voided, paidSkipped := 0, 0
	for _, r := range recs {
		if !inScope(r) {
			continue
		}
		switch r.Status {
		case "pending":
			note := r.Notes
			if note != "" {
				note += " | "
			}
			note += fmt.Sprintf("voided by correction %s", reasonRef)
			if _, err := r.Update().SetStatus("voided").SetNotes(note).Save(ctx); err != nil {
				log.Warn("clawback: commission void failed", zap.String("commission_id", r.ID.String()), zap.Error(err))
				continue
			}
			voided++
		case "paid":
			paidSkipped++
		}
	}

	var parts []string
	if voided > 0 {
		parts = append(parts, fmt.Sprintf("%d commission record(s) voided", voided))
	}
	if paidSkipped > 0 {
		parts = append(parts, fmt.Sprintf("%d already-paid commission(s) left untouched — recover manually", paidSkipped))
	}
	return strings.Join(parts, "; ")
}

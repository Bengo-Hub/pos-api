package reversals

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
	entposorderline "github.com/bengobox/pos-service/internal/ent/posorderline"
	entpospayment "github.com/bengobox/pos-service/internal/ent/pospayment"
	entposreversal "github.com/bengobox/pos-service/internal/ent/posreversal"
	"github.com/bengobox/pos-service/internal/ent/roomguest"
	entschema "github.com/bengobox/pos-service/internal/ent/schema"
	"github.com/bengobox/pos-service/internal/modules/inventory"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/salecorrection"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// runSteps executes every non-completed step in order, persisting the step ledger after
// each one. A failed step never aborts the remaining steps — each is independently
// idempotent, and the Retry endpoint re-runs whatever failed.
func (s *Service) runSteps(ctx context.Context, rev *ent.POSReversal, tenantSlug string) *ent.POSReversal {
	steps := append([]entschema.ReversalStepJSON(nil), rev.Steps...)

	run := func(name string, fn func() (ref, detail string, skip bool, err error)) {
		i := stepIndex(steps, name)
		if i < 0 || steps[i].Status == StatusCompleted || steps[i].Status == StatusSkipped {
			return
		}
		ref, detail, skip, err := fn()
		steps[i].At = time.Now().UTC().Format(time.RFC3339)
		steps[i].Ref = ref
		steps[i].Detail = detail
		switch {
		case err != nil:
			steps[i].Status = StatusFailed
			steps[i].Detail = err.Error()
			s.log.Error("reversal step failed",
				zap.String("reversal", rev.ReversalNumber), zap.String("step", name), zap.Error(err))
		case skip:
			steps[i].Status = StatusSkipped
		default:
			steps[i].Status = StatusCompleted
		}
		rev = s.persistSteps(ctx, rev, steps)
	}

	run(StepPOSTotals, func() (string, string, bool, error) { return s.stepPOSTotals(ctx, rev) })
	run(StepInventory, func() (string, string, bool, error) { return s.stepInventory(ctx, rev) })
	run(StepTreasuryGL, func() (string, string, bool, error) { return s.stepTreasuryGL(ctx, rev, tenantSlug) })
	run(StepEtimsCreditNote, func() (string, string, bool, error) { return s.stepEtimsCreditNote(ctx, rev, tenantSlug) })
	run(StepLoyaltyCommission, func() (string, string, bool, error) { return s.stepLoyaltyCommission(ctx, rev) })

	return s.finalizeStatus(ctx, rev, steps)
}

func stepIndex(steps []entschema.ReversalStepJSON, name string) int {
	for i := range steps {
		if steps[i].Step == name {
			return i
		}
	}
	return -1
}

// persistSteps saves the step ledger mid-run so the sync-monitor tab streams real progress.
func (s *Service) persistSteps(ctx context.Context, rev *ent.POSReversal, steps []entschema.ReversalStepJSON) *ent.POSReversal {
	updated, err := rev.Update().SetSteps(steps).Save(ctx)
	if err != nil {
		s.log.Warn("reversal: persist steps failed", zap.Error(err))
		return rev
	}
	return updated
}

// finalizeStatus derives the overall reversal status from its steps.
func (s *Service) finalizeStatus(ctx context.Context, rev *ent.POSReversal, steps []entschema.ReversalStepJSON) *ent.POSReversal {
	completed, failed := 0, 0
	for _, st := range steps {
		switch st.Status {
		case StatusCompleted, StatusSkipped:
			completed++
		case StatusFailed:
			failed++
		}
	}
	status := entposreversal.StatusPending
	switch {
	case failed == 0 && completed == len(steps):
		status = entposreversal.StatusCompleted
	case failed > 0 && completed > 0:
		status = entposreversal.StatusPartialFailure
	case failed == len(steps):
		status = entposreversal.StatusFailed
	case failed > 0:
		status = entposreversal.StatusPartialFailure
	}
	updated, err := rev.Update().SetSteps(steps).SetStatus(status).Save(ctx)
	if err != nil {
		s.log.Warn("reversal: persist final status failed", zap.Error(err))
		return rev
	}
	return updated
}

// stepPOSTotals soft-voids the reversed lines and fixes the order's money records:
//   - partial: RecomputeTotals (drops the voided value + its tax) and nets the completed
//     payment rows + paid_total down to the new total (2026-07-17 platform decision).
//   - full: all lines voided, order → refunded; totals and payments are KEPT (history
//     preserved) and stamped with the reversal reference.
//
// The whole sequence (void lines → recompute totals → net payments, for partial scope; void
// lines → mark refunded, for full scope) runs inside ONE ent.Tx: previously these were 3+
// separate unwrapped .Save(ctx) calls, so a crash between them could leave the order in a
// genuinely inconsistent state (lines voided but totals stale, or totals fixed but payments
// un-netted) with only Retry to converge it — and Retry re-running from scratch used to be
// unsafe for netPayments specifically (see its own doc comment). Wrapping in a transaction
// means either everything in this step lands, or nothing does — mirrors the locked-Tx
// pattern reverseLoyalty already uses elsewhere in this file for the same reason.
func (s *Service) stepPOSTotals(ctx context.Context, rev *ent.POSReversal) (string, string, bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return "", "", false, fmt.Errorf("begin tx: %w", err)
	}
	txClient := tx.Client()

	order, err := txClient.POSOrder.Query().
		Where(entposorder.ID(rev.OrderID), entposorder.TenantID(rev.TenantID)).
		Only(ctx)
	if err != nil {
		_ = tx.Rollback()
		return "", "", false, fmt.Errorf("load order: %w", err)
	}

	now := time.Now()
	voidReason := fmt.Sprintf("Reversal %s: %s", rev.ReversalNumber, rev.Reason)
	for _, rl := range rev.Lines {
		line, lerr := txClient.POSOrderLine.Query().
			Where(entposorderline.ID(rl.LineID), entposorderline.OrderID(order.ID)).
			Only(ctx)
		if lerr != nil {
			_ = tx.Rollback()
			return "", "", false, fmt.Errorf("load line %s: %w", rl.LineID, lerr)
		}
		// VoidedQty is CUMULATIVE — it tracks how much of this line has been voided so far,
		// across possibly several prior partial reversals, not a one-shot "has this line ever
		// been touched" flag (resolveLines' guard was fixed to match). So the idempotent-retry
		// check here can no longer be "VoidedQty != nil" (that would now also block a
		// genuinely NEW reduction of an already-partially-voided line) — it has to detect
		// specifically whether THIS reversal already wrote its own increment on a prior,
		// failed attempt. rev.ReversalNumber is unique per reversal, so comparing against the
		// exact voidReason string this reversal stamps is a safe, precise per-line-per-reversal
		// idempotency key.
		if line.VoidedReason != nil && *line.VoidedReason == voidReason {
			continue // idempotent retry — this reversal already voided its share of this line
		}
		already := 0.0
		if line.VoidedQty != nil {
			already = *line.VoidedQty
		}
		if _, uerr := line.Update().
			SetVoidedQty(money.Round2(already + rl.Quantity)).
			SetVoidedReason(voidReason).
			SetVoidedBy(rev.RequestedBy).
			SetVoidedAt(now).
			Save(ctx); uerr != nil {
			_ = tx.Rollback()
			return "", "", false, fmt.Errorf("void line %s: %w", rl.LineID, uerr)
		}
	}

	stamp := map[string]any{
		"reversal_number": rev.ReversalNumber,
		"reversal_id":     rev.ID.String(),
		"reversed_amount": rev.Amount,
		"reversed_at":     now.UTC().Format(time.RFC3339),
	}
	md := map[string]any{}
	for k, v := range order.Metadata {
		md[k] = v
	}
	md["reversal"] = stamp

	if rev.Scope == entposreversal.ScopeFull {
		if _, uerr := order.Update().
			SetStatus("refunded").
			SetMetadata(md).
			Save(ctx); uerr != nil {
			_ = tx.Rollback()
			return "", "", false, fmt.Errorf("mark order refunded: %w", uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", false, fmt.Errorf("commit: %w", cerr)
		}
		return rev.ReversalNumber, "order marked refunded; all active lines voided; totals/payments kept for history", false, nil
	}

	// Partial: re-derive totals from the (now soft-voided) lines — the same recompute the
	// line-void flow uses, so tax_total stays consistent — then net the payments. Both run
	// against the SAME tx-scoped client as the line-voiding above.
	updatedOrder, rerr := orders.RecomputeTotalsWithClient(ctx, txClient, rev.TenantID, order.ID)
	if rerr != nil {
		_ = tx.Rollback()
		return "", "", false, fmt.Errorf("recompute totals: %w", rerr)
	}
	if nerr := s.netPayments(ctx, txClient, rev, updatedOrder, md); nerr != nil {
		_ = tx.Rollback()
		return "", "", false, nerr
	}
	if cerr := tx.Commit(); cerr != nil {
		return "", "", false, fmt.Errorf("commit: %w", cerr)
	}
	detail := fmt.Sprintf("line(s) voided; totals recomputed to %.2f; payments netted down by %.2f", updatedOrder.TotalAmount, rev.Amount)
	return rev.ReversalNumber, detail, false, nil
}

// netPayments reduces the order's completed payment rows (newest first) by the reversed
// amount, stamps each touched row, and re-derives paid_total from the netted payments. Takes
// an explicit client (the caller's tx-scoped client, so this participates in stepPOSTotals'
// single transaction) rather than reading s.client directly.
func (s *Service) netPayments(ctx context.Context, client *ent.Client, rev *ent.POSReversal, order *ent.POSOrder, orderMD map[string]any) error {
	pays, err := client.POSPayment.Query().
		Where(entpospayment.OrderID(order.ID), entpospayment.StatusEQ("completed")).
		Order(ent.Desc(entpospayment.FieldOccurredAt)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("load payments: %w", err)
	}

	// A reduction on a PARTIALLY-PAID credit sale must shrink outstanding AR before touching a
	// real cash/mpesa/card row — never the reverse. Sorting newest-payment-first (as this query
	// already does) with no AR/cash distinction let a LATER real payment (e.g. a credit
	// settlement collected after the sale, always newer than the sale-time on_account marker)
	// get cut before the on_account row — tenderSplitForReversal then saw a real row that
	// shrank, misclassified the whole reduction as "cash refunded", and stepTreasuryGL posted a
	// phantom cash refund for money never physically returned while the customer's actual AR
	// debt in treasury stayed untouched. Confirmed live: a partially-paid on-account BOI
	// Enterprises order whose reduction should have shrunk balance_due instead posted a cash
	// refund and left the debt exactly where it was. Re-ordering (on_account rows first, real
	// payment rows only for any remainder) fixes this at the source — tenderSplitForReversal and
	// stepTreasuryGL need no changes; they already do the right thing once fed the right split.
	onAccountRows := make([]*ent.POSPayment, 0, len(pays))
	realRows := make([]*ent.POSPayment, 0, len(pays))
	for _, p := range pays {
		method, _ := p.PaymentData["method"].(string)
		if strings.EqualFold(method, payments.TenderOnAccount) {
			onAccountRows = append(onAccountRows, p)
		} else {
			realRows = append(realRows, p)
		}
	}
	pays = append(onAccountRows, realRows...)

	remaining := rev.Amount
	var newPaidTotal float64
	for _, p := range pays {
		newAmt := p.Amount
		method, _ := p.PaymentData["method"].(string)
		onAccount := strings.EqualFold(method, payments.TenderOnAccount)
		// Idempotent-retry check: if THIS reversal already netted this exact payment row on a
		// prior attempt (stamped in PaymentData["reversal"]), reuse its already-computed
		// netted_to value directly rather than cutting `remaining` against it again —
		// otherwise a retry re-derives `remaining` from rev.Amount (the reversal's ORIGINAL
		// full amount) and silently double-nets every payment already touched on a prior pass.
		// The transaction wrapping this whole step (see stepPOSTotals) already prevents most
		// of this from ever being reachable, but this stays as defense-in-depth for the one
		// residual class of failure a DB transaction can't cover (a commit that succeeds
		// server-side but whose acknowledgement is lost) — the same reasoning every other
		// reference-keyed idempotency guard in this codebase (e.g. ledger's
		// JournalEntryExistsByReference) exists for.
		if existing, ok := p.PaymentData["reversal"].(map[string]any); ok {
			if rn, _ := existing["reversal_number"].(string); rn == rev.ReversalNumber {
				if v, ok := existing["netted_to"].(float64); ok {
					if !onAccount {
						newPaidTotal += v
					}
					continue
				}
			}
		}
		if remaining > 0.009 && p.Amount > 0 {
			cut := remaining
			if cut > p.Amount {
				cut = p.Amount
			}
			newAmt = money.Round2(p.Amount - cut)
			remaining = money.Round2(remaining - cut)

			pd := map[string]any{}
			for k, v := range p.PaymentData {
				pd[k] = v
			}
			pd["reversal"] = map[string]any{
				"reversal_number": rev.ReversalNumber,
				"netted_from":     p.Amount,
				"netted_to":       newAmt,
			}
			if _, uerr := p.Update().SetAmount(newAmt).SetPaymentData(pd).Save(ctx); uerr != nil {
				return fmt.Errorf("net payment %s: %w", p.ID, uerr)
			}
		}
		// paid_total counts only money ACTUALLY COLLECTED — an on-account (credit) marker row
		// is a treasury AR debt, never cash banked, so it stays excluded here exactly like
		// payments.RecomputePaidTotal excludes it everywhere else (the single-source rule that
		// function documents). Before this fix, netting an on-account row's amount down — the
		// common case, an Edit-Sale quantity reduction on a credit sale — fed its POST-netting
		// amount straight into paid_total, making the order look partially "collected" for
		// money nobody had actually paid yet. Confirmed live on order POS-000155 (BOI
		// Enterprises, invoice 000155): reducing a 5-unit on-account line to 3 units
		// immediately showed "paid 2,100 / due 7,050" though zero cash had moved — the
		// cashier's next real payment (RecomputePaidTotal, called from SettleCreditPayment)
		// silently overwrote the wrong number, but only once, and only if a further payment
		// happened to be recorded at all.
		if !onAccount {
			newPaidTotal += newAmt
		}
	}

	if _, err := order.Update().
		SetPaidTotal(money.Round2(newPaidTotal)).
		SetMetadata(orderMD).
		Save(ctx); err != nil {
		return fmt.Errorf("update paid_total: %w", err)
	}
	return nil
}

// stepInventory reverses the recorded BOM/ingredient consumption via inventory-api S2S.
// Idempotent on the reversal id; inventory additionally caps add-backs so overlapping
// reversals can never over-return stock, and shortfall portions never return (they never left).
func (s *Service) stepInventory(ctx context.Context, rev *ent.POSReversal) (string, string, bool, error) {
	if s.inventoryClient == nil {
		return "", "inventory client not configured", true, nil
	}

	req := inventory.ReverseConsumptionRequest{
		OrderID:        rev.OrderID.String(),
		Reason:         fmt.Sprintf("Reversal %s: %s", rev.ReversalNumber, rev.Reason),
		Kind:           InventoryKind(rev.Reason),
		IdempotencyKey: "pos-reversal-" + rev.ID.String(),
	}
	if rev.Scope == entposreversal.ScopePartial {
		// of_quantity must be the TOTAL sold quantity of that SKU on the order (a SKU may
		// span several lines; inventory's consumption is aggregated per order+SKU).
		soldBySKU := map[string]float64{}
		lines, err := s.client.POSOrderLine.Query().
			Where(entposorderline.OrderID(rev.OrderID)).
			All(ctx)
		if err != nil {
			return "", "", false, fmt.Errorf("load lines for sku totals: %w", err)
		}
		for _, l := range lines {
			soldBySKU[l.Sku] += l.Quantity
		}
		revBySKU := map[string]float64{}
		for _, rl := range rev.Lines {
			revBySKU[rl.SKU] += rl.Quantity
		}
		for sku, qty := range revBySKU {
			req.Items = append(req.Items, inventory.ReverseConsumptionItem{
				SKU: sku, Quantity: qty, OfQuantity: soldBySKU[sku],
			})
		}
	}

	// A tighter, dedicated bound instead of inheriting the client's generic (much longer) default:
	// this step runs inline on the Edit-Sale save request, and prod latency for this S2S hop is
	// normally ~2-5s (internal ClusterIP DNS, see realtime-efficiency-pwa-2026-07-24.md) — 10s is
	// comfortable headroom. A timeout here is safe to fail fast on: this step is independently
	// retryable via the reversal's own step ledger/Retry endpoint (runSteps never aborts the
	// remaining steps on one failure), so cutting a hung call short costs nothing but a clearer,
	// quicker error instead of hanging the save for up to the router's full 30s ceiling.
	stepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := s.inventoryClient.ReverseConsumption(stepCtx, rev.TenantID.String(), req)
	if errors.Is(err, inventory.ErrNothingToReverse) {
		// Service-only sale, or the stock was already put back (e.g. by a customer return on
		// the same lines): nothing left to reverse is a finished step, same as saledelete.
		return "", "nothing to put back (no stock consumed, or already reversed)", true, nil
	}
	if err != nil {
		return "", "", false, err
	}
	detail := fmt.Sprintf("%d ingredient line(s) reversed; actual cost %.2f", len(resp.Ingredients), resp.TotalCostReversed)
	if resp.AlreadyProcessed {
		detail = "already reversed (idempotent replay)"
	}
	return resp.ID, detail, false, nil
}

// stepTreasuryGL posts the GL reversal via treasury's refunds endpoint — the SAME call the
// returns flow settles through (revenue+VAT reversal, COGS reversal when cost was posted,
// AR netting for store_credit/offset channels, auto credit-note document). Idempotent on
// the reversal id (reference_id + Idempotency-Key).
//
// The reversed amount can legitimately be larger than what stepPOSTotals (previous step) was
// able to net back from real POSPayment rows: an in-place Edit-Sale increase
// (saleedit.applyInPlaceIncrease) adds value to the order posted straight to AR/receivable,
// never collected as cash, so reducing/removing that same line later has no cash to give
// back for that portion. Found live 2026-08-05: removing a line added via Edit Sale netted a
// real KES 100 cash payment down to 0 while treasury recorded a phantom KES 1,400 CASH refund
// for money the business never actually received. Fix: split the GL reversal between however
// much was actually cash-netted (derived from stepPOSTotals' own PaymentData stamps — no new
// field) and whatever remains, which write off against AR via offset_invoice instead.
//
// Treasury raises a credit-note document for every "pos_return" refund, keyed on its reference
// id, so a split used to raise two documents for one reversal. The AR write-off portion now goes
// as ReversalRestReferenceType, which books the same refund GL but raises no document. It is
// posted only after the cash portion went through (a failure returns the error and the step
// ledger retries the step; both portions keep their deterministic ids, so treasury books each
// once). Reversals publish no GL backstop event, so nothing else books them.
func (s *Service) stepTreasuryGL(ctx context.Context, rev *ent.POSReversal, tenantSlug string) (string, string, bool, error) {
	if s.treasuryClient == nil {
		return "", "treasury client not configured", true, nil
	}
	if rev.Amount <= 0.009 {
		return "", "nothing to settle (zero-value lines)", true, nil
	}

	crmContactID, customerName, customerPhone := orders.ResolveOrderCustomer(ctx, s.client, rev.TenantID, rev.OrderID)

	// The reversal must settle in the ORIGINAL sale's currency, not a hardcoded assumption.
	currency := "KES"
	// The sale's outlet goes on every refund portion, so treasury picks that outlet's own
	// account for the channel (an outlet M-Pesa till), as the GL backstop does (S2-8 N-3).
	outlet := ""
	if origOrder, oerr := s.client.POSOrder.Get(ctx, rev.OrderID); oerr == nil {
		if origOrder.Currency != "" {
			currency = origOrder.Currency
		}
		if origOrder.OutletID != uuid.Nil {
			outlet = origOrder.OutletID.String()
		}
	}

	// The reversal splits by what the reversed part of the sale was paid with (see
	// tenderSplitForReversal): real money goes back through the refund channel, store and exchange
	// credit back to the customer as store credit, a complimentary part goes back against the
	// complimentary expense the sale debited (treasury's "complimentary" channel, no money moves), a
	// loyalty points part against the points discount the sale debited (the customer gets the points
	// back in stepLoyaltyCommission), and whatever is left is written off against AR (on account, or
	// an edit-added line never collected). Each bucket is capped at what is left of the amount, in
	// that order; a sub-cent rest goes to the last refunded portion so the posted portions add up.
	split := s.tenderSplitForReversal(ctx, rev)
	left := rev.Amount
	take := func(v float64) float64 {
		v = money.Round2(v)
		if v <= 0.009 {
			return 0
		}
		if v > left {
			v = money.Round2(left)
		}
		left = money.Round2(left - v)
		return v
	}
	// Points first: when earlier returns already refunded part of the sale, less than the tenders add
	// up to is left, and what was paid with points must not go out as money.
	points := take(split.points)
	cashNetted := take(split.money)
	storeCredit := take(split.storeCredit)
	complimentary := take(split.complimentary)
	arPortion := money.Round2(left)
	if arPortion <= 0.009 {
		arPortion = 0
		switch {
		case points > 0:
			points = money.Round2(points + left)
		case complimentary > 0:
			complimentary = money.Round2(complimentary + left)
		case storeCredit > 0:
			storeCredit = money.Round2(storeCredit + left)
		case cashNetted > 0:
			cashNetted = money.Round2(cashNetted + left)
		}
	}
	cashChannel := rev.RefundChannel
	if cashChannel == "" || cashChannel == "offset_invoice" {
		cashChannel = "cash"
	}
	// A room-charged sale is credited back to the open stay's folio (owner decision
	// 2026-11-12). The credit is idempotent on the reversal number, so a retried step never
	// credits twice. When the stay closed after the reversal was created, the refund goes out as
	// cash. The credit is capped at what the folio still owes, so a settled folio is never driven
	// negative; the rest is paid out in cash.
	// Since S2-20 the till books a room charge to the guest receivable, so treasury gets the
	// folio part as room_folio (it reduces the receivable) and any rest as its own cash portion
	// under folioRestReferenceType (no second credit note), see postCash below.
	folioNote := ""
	folioPart, folioRest := 0.0, 0.0
	if cashChannel == payments.RefundChannelRoomFolio {
		credit := cashNetted
		// A retried step finds the credit its first attempt made, whether or not the stay is still
		// open, and keeps room_folio; only a stay that is open now takes a new credit.
		folio, prior := 0.0, 0.0
		// A failed lookup fails the step (it is retried), never reads as "no stay" or "no credit
		// yet", which would pay the credit out as cash.
		stay, serr := payments.RoomStayForOrder(ctx, s.client, rev.TenantID, rev.OrderID)
		if serr != nil {
			return "", "", false, fmt.Errorf("room stay: %w", serr)
		}
		if stay != nil {
			var perr error
			if prior, perr = payments.ExistingFolioCredit(ctx, s.client, stay, rev.ReversalNumber); perr != nil {
				return "", "", false, fmt.Errorf("room folio credit: %w", perr)
			}
		}
		switch {
		case prior > 0:
			folio = prior
		case stay != nil && stay.Status == roomguest.StatusActive && credit > 0.009:
			// Capped at what the folio owes and at the sale's room-charged part (review I-1).
			// A failed lookup fails the step (it is retried), never reads as "owes nothing",
			// which would pay the whole credit out in cash while the folio still bills it.
			limit, lerr := payments.FolioCreditLimit(ctx, s.client, stay, rev.OrderID, rev.ReversalNumber)
			if lerr != nil {
				return "", "", false, fmt.Errorf("room folio credit limit: %w", lerr)
			}
			folio, _ = payments.SplitFolioCredit(credit, limit)
		}
		if folio > 0 {
			if prior == 0 {
				if _, err := payments.CreditRoomFolio(ctx, s.client, stay, folio, rev.ReversalNumber, rev.ID, rev.RequestedBy); err != nil {
					return "", "", false, fmt.Errorf("credit the room folio: %w", err)
				}
			}
			folioNote = fmt.Sprintf("; %.2f credited to the room folio", folio)
			folioPart = folio
			if rest := money.Round2(credit - folio); rest > 0.009 {
				folioNote += fmt.Sprintf(", %.2f paid out in cash", rest)
				folioRest = rest
			}
		} else {
			// The stay closed (or the folio owes nothing) after the reversal was created: the
			// refund went out in cash, so record that instead of room_folio.
			cashChannel = "cash"
			if err := s.client.POSReversal.UpdateOneID(rev.ID).SetRefundChannel(cashChannel).Exec(ctx); err != nil {
				s.log.Warn("reversal: could not record the cash refund channel", zap.String("reversal_id", rev.ID.String()), zap.Error(err))
			}
		}
	}
	cashChannel = payments.TreasuryRefundChannel(cashChannel)

	base := treasury.RefundRequest{
		SourceService: "pos", ReferenceType: "pos_return",
		Reference: rev.ReversalNumber, Currency: currency, Reason: rev.Reason,
		CrmContactID: crmContactID, CustomerIdentifier: customerPhone, CustomerName: customerName,
		OutletID: outlet,
	}

	// treasury's ProcessRefund requires ReferenceID to parse as a real uuid.UUID (it rejects
	// anything else with "reference_id must be a uuid") — a plain string-suffixed variant of
	// rev.ID is NOT one. Found live 2026-08-05: the split branch below silently failed both
	// calls in production (400 from treasury) before this was caught by checking treasury's own
	// handler, since the test double used while developing this fix didn't validate UUID
	// format. uuid.NewSHA1 derives a real, distinct UUID per portion that is nonetheless
	// deterministic across retries (same rev.ID + suffix → same id every time). The single-
	// portion cases keep posting under rev.ID itself (suffix ""), byte-identical to the
	// reference id this call used before this fix existed.
	var ids, details []string
	post := func(suffix, refType, channel string, amount, tax, cost float64) error {
		id := rev.ID
		if suffix != "" {
			id = uuid.NewSHA1(rev.ID, []byte(suffix))
		}
		req := base
		req.ReferenceID, req.ReferenceType = id.String(), refType
		req.Amount, req.TaxAmount, req.Cost, req.RefundChannel = amount, tax, cost, channel
		// Dedicated 10s bound — same reasoning as stepInventory above: this step is independently
		// retryable via the reversal's step ledger, so failing a hung call fast beats hanging the
		// Edit-Sale save request up to the router's full 30s ceiling.
		stepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		resp, err := s.treasuryClient.CreateRefund(stepCtx, tenantSlug, id.String(), req)
		if err != nil {
			return err
		}
		ids = append(ids, resp.ID)
		details = append(details, fmt.Sprintf("%.2f via %s", amount, channel))
		return nil
	}

	// postCash books the money-backed part of the reversal. A room folio credit that the folio
	// could only partly absorb goes as two portions: the credited part as room_folio under the
	// usual id (it reduces the guest receivable), then the rest as cash under its own id and
	// reference type, sent only after the first succeeded. Both ids are deterministic.
	postCash := func(suffix string, amount, tax, cost float64) error {
		if folioPart <= 0 || folioRest <= 0.009 || amount <= 0 {
			return post(suffix, "pos_return", cashChannel, amount, tax, cost)
		}
		share := folioPart / (folioPart + folioRest)
		fTax, fCost := money.Round2(tax*share), money.Round2(cost*share)
		fAmount := money.Round2(amount * share)
		if err := post(suffix, "pos_return", payments.RefundChannelRoomFolio, fAmount, fTax, fCost); err != nil {
			return err
		}
		return post(suffix+"folio-rest", folioRestReferenceType, "cash", money.Round2(amount-fAmount), money.Round2(tax-fTax), money.Round2(cost-fCost))
	}

	// The portions go in a fixed order (money, store credit, complimentary, points, AR write-off), each only
	// after the one before it went through. The money portion goes as pos_return (treasury raises the
	// one credit-note document for it), every other portion as ReversalRestReferenceType. A single portion keeps the
	// reversal id; a split gives each portion its own deterministic id ("cash", "store-credit",
	// "complimentary", "loyalty", "ar"), so a retry books each once. Tax and cost follow each portion's share of
	// the amount and the last portion takes the rounding rest. The complimentary part of a wholly
	// complimentary sale carries no tax, since treasury booked that sale without VAT
	// (PostComplimentarySale); a part complimentary sale was booked with VAT on the whole sale
	// (PostMixedSale), so its complimentary part takes its tax share like any other.
	type portion struct {
		suffix, name, channel string
		amount, tax, cost     float64
		untaxed               bool
	}
	var portions []portion
	if cashNetted > 0 {
		portions = append(portions, portion{suffix: "cash", name: "cash", amount: cashNetted})
	}
	if storeCredit > 0 {
		portions = append(portions, portion{suffix: "store-credit", name: "store credit", channel: "store_credit", amount: storeCredit})
	}
	if complimentary > 0 {
		portions = append(portions, portion{suffix: "complimentary", name: "complimentary", channel: "complimentary", amount: complimentary, untaxed: split.wholeComplimentary})
	}
	if points > 0 {
		portions = append(portions, portion{suffix: "loyalty", name: "loyalty points", channel: payments.RefundChannelLoyalty, amount: points})
	}
	if arPortion > 0 {
		portions = append(portions, portion{suffix: "ar", name: "AR write-off", channel: "offset_invoice", amount: arPortion})
	}
	if len(portions) == 0 {
		return "", "nothing to post: the reversed amount is zero", true, nil
	}
	postedAmt, taxedAmt, sumTax, sumCost, lastTaxed := 0.0, 0.0, 0.0, 0.0, -1
	for i := range portions {
		p := &portions[i]
		postedAmt += p.amount
		p.cost = money.Round2(rev.CostAmount * p.amount / rev.Amount)
		sumCost += p.cost
		if !p.untaxed {
			taxedAmt += p.amount
			p.tax = money.Round2(rev.TaxAmount * p.amount / rev.Amount)
			sumTax += p.tax
			lastTaxed = i
		}
	}
	last := &portions[len(portions)-1]
	last.cost = money.Round2(last.cost + money.Round2(rev.CostAmount*money.Round2(postedAmt)/rev.Amount) - sumCost)
	if lastTaxed >= 0 {
		portions[lastTaxed].tax = money.Round2(portions[lastTaxed].tax + money.Round2(rev.TaxAmount*money.Round2(taxedAmt)/rev.Amount) - sumTax)
	}
	// The credit-note document goes with the first portion that gave the customer something real
	// back: money, or an on-account debt reduced (owner decision 2026-11-14, review L-3). That
	// portion goes as pos_return; every other portion goes as the rest type, which treasury books
	// the same way but raises no credit-note document for, so a complimentary or store-credit-only
	// void gets no refund document.
	docTaken := false
	for _, p := range portions {
		suffix, refType := p.suffix, ReversalRestReferenceType
		if len(portions) == 1 {
			suffix = ""
		}
		if !docTaken && (p.channel == "" || p.channel == "offset_invoice") {
			refType, docTaken = "pos_return", true
		}
		var err error
		if p.channel == "" {
			err = postCash(suffix, p.amount, p.tax, p.cost)
		} else {
			err = post(suffix, refType, p.channel, p.amount, p.tax, p.cost)
		}
		if err != nil {
			if len(portions) > 1 {
				return "", "", false, fmt.Errorf("%s portion: %w", p.name, err)
			}
			return "", "", false, err
		}
	}

	detail := fmt.Sprintf("GL reversed %.2f (tax %.2f, cost %.2f): %s%s", rev.Amount, rev.TaxAmount, rev.CostAmount, strings.Join(details, " + "), folioNote)
	return strings.Join(ids, ","), detail, false, nil
}

// tenderSplit is how the reversed amount divides by what that part of the sale was paid with.
type tenderSplit struct {
	money       float64 // real money (cash, M-Pesa, card, bank, room charge): back through the refund channel
	storeCredit float64 // customer credit or exchange credit: back to the customer as store credit
	// complimentary: no money came in; reversed against the complimentary expense the sale debited.
	complimentary float64
	// wholeComplimentary: the sale as it now stands was paid wholly with complimentary, the same
	// test pos-api uses to send it as selling_scheme complimentary (booked without VAT).
	wholeComplimentary bool
	// points: paid with loyalty points; no money came in, so it goes back against the points
	// discount. pointsBefore is what points paid on the sale before this reversal.
	points, pointsBefore float64
}

// tenderSplitForReversal works out which tenders back THIS reversal. On-account rows are left out
// of every bucket: what no tender covers is the AR write-off.
//
//   - Partial scope: what stepPOSTotals actually netted back for this reversal (matched via the
//     reversal_number it stamps into each touched payment's PaymentData, see netPayments). This is
//     the ground truth independent of the order-level on_account flag, so it handles an order that
//     mixes real cash with edit-added AR value.
//   - Full scope: stepPOSTotals keeps the payment rows as they were, so there are no stamps and the
//     split is what the completed rows paid. Before 2026-11-13 a full void read 0 here and went to
//     treasury whole as an AR write-off, so a voided cash sale was booked Cr 1400, not Cr Cash.
//
// The payment rows are not changed by stepTreasuryGL, so a retry derives the same split.
//
// Non-money tenders (payments.IsNonMoneyTender) are never money: a complimentary part goes back
// against the complimentary expense, a customer or exchange credit part goes back as store credit,
// never cash, and a loyalty points part goes back against the points discount (treasury account
// 4420, since 2026-12-30).
// An on-account (credit) payment row is explicitly EXCLUDED even when netPayments touched it —
// its "netted_from - netted_to" delta is a shrinking treasury AR debt, not cash the till ever
// held, so counting it here misclassified the whole reversed amount as cash-backed and made
// stepTreasuryGL post it through the "cash" refund channel (Dr Revenue / Cr Cash) instead of
// "offset_invoice" (which alone calls ProjectInvoiceAR to actually reduce the customer's AR
// balance). Confirmed live: order POS-000155 (BOI Enterprises) reduced an on-account line by
// 1,400 — treasury booked a phantom Dr 4400 Sales Revenue / Cr 1000 Cash for money that was
// never collected, while the customer's treasury customer_balances row stayed permanently
// stuck at balance_due 1,400 for stock that had actually been returned/removed from the sale.
func (s *Service) tenderSplitForReversal(ctx context.Context, rev *ent.POSReversal) tenderSplit {
	var out tenderSplit
	pays, err := s.client.POSPayment.Query().Where(entpospayment.OrderID(rev.OrderID)).All(ctx)
	if err != nil {
		return out
	}
	compPaid := 0.0
	for _, p := range pays {
		method, _ := p.PaymentData["method"].(string)
		if strings.EqualFold(method, payments.TenderOnAccount) {
			continue
		}
		if strings.EqualFold(method, payments.TenderComplimentary) && p.Status == "completed" {
			compPaid += p.Amount
		}
		isPoints := payments.IsPointsPayment(p)
		amount := 0.0
		if rev.Scope == entposreversal.ScopeFull {
			if p.Status != "completed" {
				continue
			}
			amount = p.Amount
			if isPoints {
				out.pointsBefore += p.Amount
			}
		} else {
			rmeta, _ := p.PaymentData["reversal"].(map[string]any)
			if num, _ := rmeta["reversal_number"].(string); rmeta == nil || num != rev.ReversalNumber {
				if isPoints && p.Status == "completed" {
					out.pointsBefore += p.Amount
				}
				continue
			}
			from, _ := rmeta["netted_from"].(float64)
			to, _ := rmeta["netted_to"].(float64)
			amount = from - to
			if isPoints {
				out.pointsBefore += from
			}
		}
		switch {
		case isPoints:
			out.points += amount
		case payments.IsStoreCreditTender(method):
			out.storeCredit += amount
		case strings.EqualFold(method, payments.TenderComplimentary):
			out.complimentary += amount
		default:
			out.money += amount
		}
	}
	if out.pointsBefore > 0 {
		// Returns completed earlier gave part of the points back already (their payment rows stay as
		// they are). Points netted beyond what is left were money in fact.
		back, berr := salecorrection.PointsValueReturned(ctx, s.client, rev.TenantID, rev.OrderID)
		if berr != nil {
			s.log.Warn("reversal: earlier points returns not read", zap.String("reversal", rev.ReversalNumber), zap.Error(berr))
		}
		out.pointsBefore = math.Max(money.Round2(out.pointsBefore-back), 0)
		if over := money.Round2(out.points - out.pointsBefore); over > 0 {
			out.points -= over
			out.money += over
		}
	}
	if compPaid > 0 {
		if order, oerr := s.client.POSOrder.Get(ctx, rev.OrderID); oerr == nil {
			out.wholeComplimentary = compPaid >= order.TotalAmount-0.01
		}
	}
	return out
}

// stepEtimsCreditNote raises the credit note for the reversed lines of a fiscalised sale, so the
// reversal reaches KRA as a refund of exactly those lines on the sale's own branch. Sales that were
// never transmitted to KRA (most cash POS sales) are skipped, there is nothing to reverse there.
// Treasury keys the credit note on the reversal id, so re-running this step (the Retry endpoint)
// returns the same document.
func (s *Service) stepEtimsCreditNote(ctx context.Context, rev *ent.POSReversal, tenantSlug string) (string, string, bool, error) {
	if s.treasuryClient == nil {
		return "", "treasury client not configured", true, nil
	}
	stepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// An unreadable status is not "never transmitted": the credit note is raised anyway, and
	// treasury sends it to KRA only if the sale was transmitted. Skipping here would mark the step
	// done and the Retry endpoint would never raise it.
	fiscalized, _, ferr := orders.IsFiscalized(stepCtx, s.treasuryClient, tenantSlug, rev.OrderID)
	if ferr == nil && !fiscalized {
		return "", "sale was not transmitted to KRA, no eTIMS credit note needed", true, nil
	}
	order, err := s.client.POSOrder.Query().
		Where(entposorder.ID(rev.OrderID), entposorder.TenantID(rev.TenantID)).
		Only(stepCtx)
	if err != nil {
		return "", "", false, fmt.Errorf("load order: %w", err)
	}
	orderLines, err := s.client.POSOrderLine.Query().Where(entposorderline.OrderID(rev.OrderID)).All(stepCtx)
	if err != nil {
		return "", "", false, fmt.Errorf("load order lines: %w", err)
	}
	lines := orders.BuildRefundLines(orders.OrderDiscountRatio(order.TotalAmount, orderLines), reversalRefundInputs(rev.Lines, orderLines))
	if len(lines) == 0 {
		return "", "reversal has no priced lines to credit", true, nil
	}
	currency := order.Currency
	if currency == "" {
		currency = "KES"
	}
	crmContactID, customerName, customerIdentifier := orders.ResolveOrderCustomer(stepCtx, s.client, rev.TenantID, rev.OrderID)
	cn, err := s.treasuryClient.RaiseReturnCreditNote(stepCtx, tenantSlug, treasury.ReturnCreditNoteRequest{
		ReferenceID: rev.ID.String(), Reference: rev.ReversalNumber, OriginalOrderID: rev.OrderID.String(),
		OutletID: order.OutletID.String(), CustomerName: customerName, CustomerPhone: customerIdentifier,
		CrmContactID: crmContactID, Currency: currency, Reason: rev.Reason, Lines: lines,
	})
	if err != nil {
		return "", "", false, err
	}
	return cn.Number, "credit note raised for the reversed lines of " + rev.OrderNumber, false, nil
}

// reversalRefundInputs prices the reversed lines the way the sale was sent to KRA. A reversal line's
// amount is the gross of the reduced quantity (tax added on top for tax exclusive lines), while the
// sale was sent from the line's total price, so the added tax is taken back off for those lines.
func reversalRefundInputs(revLines []entschema.ReversalLineJSON, orderLines []*ent.POSOrderLine) []orders.RefundLineInput {
	byID := make(map[uuid.UUID]*ent.POSOrderLine, len(orderLines))
	for _, ol := range orderLines {
		byID[ol.ID] = ol
	}
	out := make([]orders.RefundLineInput, 0, len(revLines))
	for _, rl := range revLines {
		in := orders.RefundLineInput{SKU: rl.SKU, Name: rl.Name, Quantity: rl.Quantity, Gross: rl.Amount, Tax: rl.TaxAmount}
		if ol, ok := byID[rl.LineID]; ok {
			in.TaxCode = ol.TaxCodeID
			if !ol.PriceIncludesTax {
				in.Gross = rl.Amount - rl.TaxAmount
			}
		}
		out = append(out, in)
	}
	return out
}

// stepLoyaltyCommission claws back loyalty points and voids staff commission earned on the
// reversed portion of the sale, so a replacement/addendum sale (or the plain passage of time on
// a soft-voided-but-kept fiscalized order) never lets the customer/staff double-earn for the same
// underlying value. Prorated by rev.Amount / order.total_amount for a partial reversal; the full
// amount for a full reversal. Never fails the reversal — a lookup/write error just skips its half
// with a logged warning, since loyalty/commission are not money the business owes anyone.
func (s *Service) stepLoyaltyCommission(ctx context.Context, rev *ent.POSReversal) (string, string, bool, error) {
	order, err := s.client.POSOrder.Query().
		Where(entposorder.ID(rev.OrderID), entposorder.TenantID(rev.TenantID)).
		Only(ctx)
	if err != nil {
		return "", "", false, fmt.Errorf("load order: %w", err)
	}

	ratio := 1.0
	if rev.Scope == entposreversal.ScopePartial {
		if order.TotalAmount <= 0.009 {
			return "", "order has no total to prorate against", true, nil
		}
		ratio = rev.Amount / order.TotalAmount
		if ratio > 1 {
			ratio = 1
		}
	}

	// Skus scopes commission clawback to the reversed lines for a partial reversal; full scope
	// claws back every commission on the order regardless of which SKUs happen to be listed.
	skus := map[string]bool{}
	if rev.Scope == entposreversal.ScopePartial {
		for _, rl := range rev.Lines {
			if rl.SKU != "" {
				skus[rl.SKU] = true
			}
		}
	}

	parts := make([]string, 0, 3)
	// Points the customer paid with come back first, so the clawback below finds them in the balance.
	if split := s.tenderSplitForReversal(ctx, rev); split.points > 0.009 && split.pointsBefore > 0.009 {
		share := math.Min(split.points/split.pointsBefore, 1)
		d, rerr := salecorrection.ReturnRedeemedPoints(ctx, s.client, rev.TenantID, order.ID, share, "Reversal "+rev.ReversalNumber)
		if rerr != nil {
			// The sale is undone, so the customer must not be left without the points: fail the
			// step, which the Retry endpoint runs again.
			return "", "", false, fmt.Errorf("give the loyalty points back: %w", rerr)
		}
		if d != "" {
			parts = append(parts, d)
		}
	}
	if d := salecorrection.ReverseLoyalty(ctx, s.log, s.client, rev.TenantID, order.ID, ratio, "Reversal "+rev.ReversalNumber); d != "" {
		parts = append(parts, d)
	}
	if d := salecorrection.ReverseCommission(ctx, s.log, s.client, rev.TenantID, order.ID, skus, "reversal "+rev.ReversalNumber); d != "" {
		parts = append(parts, d)
	}
	if len(parts) == 0 {
		return "", "nothing to reverse (no loyalty earn / commission on this sale)", true, nil
	}
	return rev.ReversalNumber, strings.Join(parts, "; "), false, nil
}

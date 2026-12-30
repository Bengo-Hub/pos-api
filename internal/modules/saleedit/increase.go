package saleedit

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	enttender "github.com/bengobox/pos-service/internal/ent/tender"
	"github.com/bengobox/pos-service/internal/modules/inventory"
	"github.com/bengobox/pos-service/internal/modules/linechoices"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// applyInPlaceIncrease is the TRUE in-place path for a non-fiscalized order's added lines /
// qty increases: new POSOrderLine rows (or bumped quantities) are written directly onto the
// SAME order — no new order, no new receipt. Mints a fresh reference id (editID, already
// created by the caller as the POSSaleEdit row's own id) for the inventory/GL/AR calls, so
// they never collide with the original sale's own idempotency-guarded postings (which are
// keyed on the ORDER id, permanently).
//
// How the incremental value settles is resolved by resolveIncreaseSettlement — NEVER a
// hardcoded "always credit" default (the historical bug: a cash sale's top-up silently became
// AR debt against the customer's account regardless of how the original sale was actually
// paid — confirmed live, boi-enterprises order 001514, MR KIM KIMTEC MALABA, a 100%-cash sale
// whose Edit-Sale increase posted a real treasury credit_sale line). onAccount is the ORIGINAL
// order's on-account status BEFORE this edit (resolved once by the orchestrator via
// orders.SettledOnAccount, passed in rather than re-queried here).
func (s *Service) applyInPlaceIncrease(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, editID uuid.UUID, diff lineDiff, req EditSaleRequest, onAccount bool) error {
	// Dry-run the amount check before any write: if there's nothing of value to add, bail out
	// exactly like the real check below, before even resolving the customer.
	var dryRunAmount float64
	for _, a := range diff.added {
		dryRunAmount += money.Round2(a.UnitPrice * a.Quantity)
	}
	for _, inc := range diff.increased {
		dryRunAmount += money.Round2(inc.Req.UnitPrice * inc.ByQty)
	}
	if dryRunAmount <= 0.009 {
		return nil
	}

	crmContactID, customerName, customerIdentifier := orders.ResolveOrderCustomer(ctx, s.client, tenantID, order.ID)
	if req.CustomerName != "" {
		customerName = req.CustomerName
	}
	if req.CustomerIdentifier != "" {
		customerIdentifier = req.CustomerIdentifier
	}
	if req.CrmContactID != nil {
		crmContactID = req.CrmContactID.String()
	}

	settlement, err := s.resolveIncreaseSettlement(ctx, tenantID, req, onAccount)
	if err != nil {
		return err
	}

	if settlement.scheme == "credit" && crmContactID == "" {
		// Only a CREDIT settlement posts AR — refuse to create an uncollectable,
		// un-reconcilable debt against the shared "Walk-in Customer" ghost identity
		// (marketflow's own seeded per-tenant contact, phone "+000000000000" — NOT a legitimate
		// AR key; see orders.RequireIdentifiableCustomer's doc). Found live 2026-08-05: two true
		// walk-in orders (no name, no phone) got marked on_account via this path with a GL entry
		// treasury's PostSaleEditGL could never attribute to any customer balance. Checked
		// BEFORE any line/stock/GL mutation so a rejected increase never partially applies. A
		// "collect now" settlement never reaches this branch — it needs no customer at all.
		isStaffCredit := false
		var staffID uuid.UUID
		if sid, _ := order.Metadata["staff_member_id"].(string); sid != "" {
			if id, perr := uuid.Parse(sid); perr == nil {
				isStaffCredit, staffID = true, id
			}
		}
		if _, err := orders.RequireIdentifiableCustomer(customerName, customerIdentifier, isStaffCredit, staffID); err != nil {
			if settlement.noTenderFallback {
				return fmt.Errorf("cannot add value to this sale: no active %q tender is configured for this tenant, so this top-up would have to be billed on credit — %w. Configure an active %q tender in Payment Methods, or attach a customer to bill it on credit", settlement.method, err, settlement.method)
			}
			return fmt.Errorf("cannot add value to this sale: %w", err)
		}
	}

	var incrementalAmount, incrementalTax, incrementalCost float64
	consumptionItems := make([]inventory.ConsumptionItem, 0, len(diff.added)+len(diff.increased))

	// Per-unit cost by SKU (catalog cache, no network call) — COGS was previously never posted
	// for an in-place increase at all (incrementalCost declared, never assigned) even though
	// inventory WAS consumed, silently understating cost of goods sold on every such edit.
	costSKUs := make([]string, 0, len(diff.added)+len(diff.increased))
	for _, a := range diff.added {
		if a.SKU != "" {
			costSKUs = append(costSKUs, a.SKU)
		}
	}
	for _, inc := range diff.increased {
		if inc.Line.Sku != "" {
			costSKUs = append(costSKUs, inc.Line.Sku)
		}
	}
	// CatalogCacheBySKU (not the cost-only CatalogCostBySKU) so the SAME cached row also gives us
	// each item's stock UOM — the consumption call below can then carry it like the original
	// sale-finalize path's pos.sale.finalized event does, instead of always leaving it blank.
	catalogBySKU := orders.CatalogCacheBySKU(ctx, s.client, tenantID, costSKUs)

	// Resolve brand-new lines' tax the SAME way CreateOrder/AddOrderLines do (catalog tax code →
	// till-provided rate → the outlet's flat fallback VAT) instead of the narrower, client-rate-
	// only lineTaxAmount this used to call — that helper only ever saw a.TaxRate (whatever pos-ui
	// happened to send, nil for any item with no catalog tax_rate), so a fallback-VAT tenant's
	// added line was posted with ZERO tax from the moment it was created. See
	// orders.ResolveLineTaxes's own doc comment for the matching CreateOrder/AddOrderLines bug
	// this mirrors (confirmed live 2026-08-07).
	addedInputs := make([]orders.OrderLineInput, len(diff.added))
	for i, a := range diff.added {
		addedInputs[i] = orders.OrderLineInput{
			CatalogItemID: a.CatalogItemID, SKU: a.SKU, Name: a.Name,
			Quantity: a.Quantity, UnitPrice: a.UnitPrice,
			TaxCodeID: a.TaxCodeID, PriceIncludesTax: a.PriceIncludesTax, TaxRate: a.TaxRate,
		}
	}
	var addedTaxes []resolvedAddedLineTax
	if s.orderSvc != nil {
		// Same metadata.variant snapshot a new sale's lines get (variant children only).
		s.orderSvc.StampLineVariants(ctx, tenantID, addedInputs)
		// orders.ResolveLineTaxes returns an unexported element type (can't be named here), so
		// convert inline via field access — every field this copies is exported.
		raw := s.orderSvc.ResolveLineTaxes(ctx, tenantID, req.TenantSlug, addedInputs,
			s.orderSvc.OutletFallbackTax(ctx, order.OutletID))
		addedTaxes = make([]resolvedAddedLineTax, len(raw))
		for i, t := range raw {
			addedTaxes[i] = resolvedAddedLineTax{
				codeID: t.CodeID, kraCode: t.KRACode, rate: t.Rate, amount: t.Amount,
				inclusive: t.Inclusive, hasInfo: t.HasInfo,
			}
		}
	}

	for i, a := range diff.added {
		total := money.Round2(a.UnitPrice * a.Quantity)
		var lt resolvedAddedLineTax
		if i < len(addedTaxes) {
			lt = addedTaxes[i]
		} else {
			// s.orderSvc unwired (defensive only — always wired in production, see
			// orchestrator.go's SetOrderService): fall back to whatever rate the client sent
			// rather than fail the whole edit, matching pre-fix behavior exactly.
			if amt := lineTaxAmount(total, a.PriceIncludesTax, a.TaxRate); amt != nil {
				lt = resolvedAddedLineTax{rate: *a.TaxRate, amount: *amt, inclusive: a.PriceIncludesTax, hasInfo: true}
			}
		}
		inclusive := lt.inclusive || a.PriceIncludesTax
		lineMeta := map[string]any{"sale_edit_id": editID.String(), "edit_added": true}
		if v, ok := addedInputs[i].Metadata[orders.LineVariantKey]; ok {
			lineMeta[orders.LineVariantKey] = v
		}
		// Stamp the cost booked for these units now, so a later reversal or return of this line
		// backs out this same COGS instead of whatever the catalog says on that day.
		if c := catalogBySKU[a.SKU].CostPrice; a.SKU != "" && c > 0 {
			lineMeta[orders.LineUnitCostAtSaleKey] = c
		}
		create := s.client.POSOrderLine.Create().
			SetOrderID(order.ID).
			SetCatalogItemID(a.CatalogItemID).
			SetSku(a.SKU).
			SetName(a.Name).
			SetQuantity(a.Quantity).
			SetUnitPrice(a.UnitPrice).
			SetTotalPrice(total).
			SetPriceIncludesTax(inclusive).
			SetMetadata(lineMeta)
		if lt.codeID != "" {
			create = create.SetTaxCodeID(lt.codeID)
		} else if a.TaxCodeID != "" {
			create = create.SetTaxCodeID(a.TaxCodeID)
		}
		if lt.kraCode != "" {
			create = create.SetTaxKraCode(lt.kraCode)
		}
		if lt.rate > 0 {
			create = create.SetTaxRate(lt.rate)
		} else if a.TaxRate != nil {
			create = create.SetTaxRate(*a.TaxRate)
		}
		if lt.amount > 0 {
			create = create.SetTaxAmount(lt.amount)
		}
		if _, err := create.Save(ctx); err != nil {
			return fmt.Errorf("create line: %w", err)
		}
		incrementalAmount += total
		if lt.hasInfo && !inclusive && lt.amount > 0 {
			incrementalTax += lt.amount
		}
		if a.SKU != "" {
			consumptionItems = append(consumptionItems, inventory.ConsumptionItem{
				SKU: a.SKU, Quantity: a.Quantity, UOM: catalogBySKU[a.SKU].UOM,
			})
			incrementalCost += money.Round2(catalogBySKU[a.SKU].CostPrice * a.Quantity)
		}
	}

	// The extra units come with the same choices as the line, so their ingredients move too.
	bumped := make([]*ent.POSOrderLine, 0, len(diff.increased))
	for _, inc := range diff.increased {
		bumped = append(bumped, inc.Line)
	}
	chosen, err := linechoices.ForStock(ctx, s.client, bumped)
	if err != nil {
		s.log.Warn("sale edit: chosen options not loaded, only the dishes are taken from stock",
			zap.Stringer("order_id", order.ID), zap.Error(err))
	}

	for _, inc := range diff.increased {
		deltaTotal := money.Round2(inc.Req.UnitPrice * inc.ByQty)
		newQty := money.Round2(inc.Line.Quantity + inc.ByQty)
		newTotal := money.Round2(inc.Line.TotalPrice + deltaTotal)
		upd := inc.Line.Update().SetQuantity(newQty).SetTotalPrice(newTotal)
		if inc.Line.TaxAmount != nil && !inc.Line.PriceIncludesTax && inc.Line.Quantity > 0 {
			// Prorate the line's own existing tax rate onto the incremental quantity, and — so a
			// LATER edit's own totals-recompute-from-lines still sees the right figure — persist
			// the bumped line's own TaxAmount too, not just this edit's incrementalTax.
			perUnitTax := *inc.Line.TaxAmount / inc.Line.Quantity
			deltaTax := money.Round2(perUnitTax * inc.ByQty)
			incrementalTax += deltaTax
			upd = upd.SetTaxAmount(money.Round2(*inc.Line.TaxAmount + deltaTax))
		}
		// The new units are costed at today's catalog cost (booked below), while the line's
		// snapshot holds the original units' cost. Blend the two so the snapshot still equals the
		// total COGS booked for the line and a later reversal backs out exactly that.
		if old := orders.LineUnitCostAtSale(inc.Line); old != nil && inc.Line.Sku != "" {
			md := make(map[string]any, len(inc.Line.Metadata)+1)
			for k, v := range inc.Line.Metadata {
				md[k] = v
			}
			md[orders.LineUnitCostAtSaleKey] = orders.BlendedUnitCost(*old, inc.Line.Quantity,
				catalogBySKU[inc.Line.Sku].CostPrice, inc.ByQty)
			upd = upd.SetMetadata(md)
		}
		if _, err := upd.Save(ctx); err != nil {
			return fmt.Errorf("bump line %s: %w", inc.Line.ID, err)
		}
		incrementalAmount += deltaTotal
		if inc.Line.Sku != "" {
			consumptionItems = append(consumptionItems, inventory.ConsumptionItem{
				SKU: inc.Line.Sku, Quantity: inc.ByQty, UOM: catalogBySKU[inc.Line.Sku].UOM,
				Modifiers: linechoices.Consumption(chosen[inc.Line.ID]),
			})
			incrementalCost += money.Round2(catalogBySKU[inc.Line.Sku].CostPrice * inc.ByQty)
		}
	}

	if incrementalAmount <= 0.009 {
		return nil // nothing of value was actually added (e.g. a zero-price line)
	}

	if _, err := orders.RecomputeTotalsWithClient(ctx, s.client, tenantID, order.ID); err != nil {
		return fmt.Errorf("recompute totals: %w", err)
	}

	glScheme := "credit"
	glCredit := incrementalAmount
	if settlement.scheme == "roomCharge" {
		// The extra goes on the folio of the stay the sale was charged to, exactly as the till's
		// Charge to Room writes it (a source-marked folio line plus a completed room_charge
		// payment), under the order lock, then the stay lock. Keyed on this edit, so it is written
		// once. The GL posting below goes as selling scheme room_charge: treasury books Dr guest
		// receivable (1430) / Cr revenue, and checkout clears it as POS share.
		if err := payments.ChargeSaleEditToRoom(ctx, s.client, order, incrementalAmount, "sale_edit:"+editID.String(), settlement.tenderID); err != nil {
			return err
		}
		if err := s.recomputePaidTotal(ctx, order.ID); err != nil {
			return fmt.Errorf("recompute paid total: %w", err)
		}
		glScheme = payments.TenderRoomCharge
		glCredit = 0
	} else if settlement.scheme == "collectNow" {
		// Collected immediately — record it as a REAL payment (mirrors payments.
		// SettleCreditPayment's own creation shape) so paid_total/amount_due correctly show
		// this portion as settled, and post GL as a plain payment (Dr Cash-equivalent / Cr
		// Revenue) — NOT a receivable, and NOT stamped on_account. This is the "collect the
		// extra amount immediately" alternative the edit-sale error has always offered but
		// never actually implemented.
		if _, err := s.client.POSPayment.Create().
			SetOrderID(order.ID).
			SetTenderID(settlement.tenderID).
			SetAmount(incrementalAmount).
			SetCurrency(order.Currency).
			SetStatus("completed").
			SetOccurredAt(time.Now()).
			SetPaymentData(map[string]any{"method": settlement.method, "sale_edit_increase": true}).
			SetNillableExternalReference(nilIfEmpty(req.ExternalReference)).
			Save(ctx); err != nil {
			return fmt.Errorf("record collected amount: %w", err)
		}
		if err := s.recomputePaidTotal(ctx, order.ID); err != nil {
			return fmt.Errorf("recompute paid total: %w", err)
		}
		glScheme = settlement.method
		glCredit = 0
	} else {
		// Genuine credit — the incremental amount posts as a receivable, not collected cash.
		// Stamp on_account so orders.DerivePaymentStatus/ComputeSettlement, the sole source of
		// truth for "how much is still owed," stop reading this order as fully paid now that its
		// total exceeds what was actually collected at checkout. Found live during E2E
		// verification 2026-08-05: a cash sale bumped from 500->1500 via this path kept showing
		// payment_status "paid" with amount_due 1400, because "status==completed" was previously
		// read as an unconditional proxy for "fully paid," an invariant a genuine-credit increase
		// breaks by design.
		//
		// Also persist the customer identity this debt is actually attributed to (crmContactID/
		// customerName/customerIdentifier, resolved above and already forwarded to treasury's
		// PostSaleEditGL/RecordCreditSale) onto the order's own CustomerPhone/CustomerName columns
		// whenever they're still blank. A walk-in order that only gains a customer HERE (attached
		// via the edit request so this top-up could be billed at all — RequireIdentifiableCustomer
		// above already required one) otherwise has no durable record of who owes it: the debt
		// posts correctly to treasury in the moment, but order.CustomerPhone stays nil forever, so
		// any LATER settlement (credit_settlement.go's creditSettlementKey, which reads ONLY
		// order.CustomerPhone — it has no access to this request's resolved identity) can never
		// resolve a treasury customer key and silently skips the AR receipt when the customer pays
		// this off, even though the till correctly collects and records the cash locally. Confirmed
		// live 2026-09-09: boi-enterprises orders 002255/002358 (MR BOI GATUNGU, 650+760 collected
		// at the till, credit_settled_at stamped, zero ar_receipt ever reached treasury — his
		// balance_due stayed inflated by exactly that amount). Skip a synthetic "staff:<id>" value
		// (ResolveOrderCustomer's staff-credit convention, reusing the phone return slot) — that is
		// not a real phone number and downstream phone-matching code assumes this column holds one.
		needsBackfill := order.CustomerPhone == nil && customerIdentifier != "" && !strings.HasPrefix(customerIdentifier, "staff:")
		if !orders.IsOnAccount(order.Metadata) || needsBackfill {
			md := make(map[string]any, len(order.Metadata)+1)
			for k, v := range order.Metadata {
				md[k] = v
			}
			md["on_account"] = true
			upd := order.Update().SetMetadata(md)
			if needsBackfill {
				upd = upd.SetCustomerPhone(customerIdentifier)
				if customerName != "" {
					upd = upd.SetCustomerName(customerName)
				}
			}
			if _, err := upd.Save(ctx); err != nil {
				return fmt.Errorf("stamp on_account metadata: %w", err)
			}
		}

		// A genuine-credit increase must leave the SAME on-account marker POSPayment trail a
		// normal credit sale gets (payments.Service.recordCreditSale's SetPaymentData({"method":
		// "on_account"}) row — this package deliberately doesn't import payments, see
		// recomputePaidTotal's doc comment, so the literal is repeated rather than a shared
		// const). Without it, reversals.netPayments (see its own doc comment on on-account-first
		// netting) has no marker row to net first when this increment is later reduced/removed via
		// Edit Sale, and silently nets a REAL cash payment from the ORIGINAL sale instead —
		// corrupting paid_total (understating real cash collected) AND making stepTreasuryGL's
		// cashNettedForReversal see a "cash-netted" amount that was never actually cash, so it
		// posts a phantom cash refund instead of writing off the real AR debt via offset_invoice.
		// The customer's treasury balance_due then never drops even though the line was voided —
		// confirmed against the exact shape reported live: an item added via Edit Sale to an
		// already-settled cash sale, billed on credit, later removed — "Partial" status and the AR
		// balance both stuck forever. Excluded from paid_total by design (RecomputePaidTotal/
		// netPayments both skip method=="on_account"), so this never inflates what the till claims
		// to have collected.
		if _, err := s.client.POSPayment.Create().
			SetOrderID(order.ID).
			SetTenderID(uuid.Nil).
			SetAmount(incrementalAmount).
			SetCurrency(order.Currency).
			SetStatus("completed").
			SetOccurredAt(time.Now()).
			SetPaymentData(map[string]any{"method": "on_account", "sale_edit_increase": true}).
			Save(ctx); err != nil {
			return fmt.Errorf("record on-account marker payment: %w", err)
		}
	}

	// Both calls below are already best-effort by their own error handling (logged-and-continue,
	// documented as "non-fatal; can be reconciled") — the order's own totals/on_account/payment
	// state are already committed above, so the Edit-Sale save response the cashier sees doesn't
	// depend on either succeeding. Dispatched OFF the request path (same detached-context/panic-
	// recovery idiom as payments.dispatchPostFinalize) so a slow/unreachable inventory-api or
	// treasury-api never delays the save — mirrors the 2026-08-07 latency fix already applied to
	// the equally best-effort ApplyCustomerCreditToDebt call on the main payment-confirm path.
	if s.inventoryClient != nil && len(consumptionItems) > 0 {
		// Attribute this increment's consumption to the order's OWN operating outlet/warehouse —
		// the same resolution payments.Service's sale-finalize path uses for the original sale's
		// backflush (OutletSetting.DefaultWarehouseID) — instead of leaving both blank and letting
		// inventory-api silently fall back to the tenant-default warehouse, which shortfalls on a
		// multi-outlet tenant whose item has no balance there.
		warehouseID := ""
		if s.orderSvc != nil {
			warehouseID = s.orderSvc.ResolveOutletWarehouseID(ctx, order.OutletID)
		}
		s.dispatchEditIncreaseConsumption(tenantID, order.ID, editID, order.OutletID.String(), warehouseID, consumptionItems)
	}

	if s.treasuryClient != nil {
		// crmContactID/customerName/customerIdentifier already resolved (with the same request
		// overrides applied) by the identifiable-customer guard above — reuse instead of
		// re-querying. Empty for a "collect now" settlement is fine — PostSaleEditGL only needs
		// a customer key for the credit portion, which is 0 here.
		s.dispatchEditIncreaseGL(order.ID, editID, treasury.SaleEditGLRequest{
			ReferenceID: editID.String(), OrderID: order.ID.String(), OrderNumber: order.OrderNumber,
			OutletID: order.OutletID.String(), SellingScheme: glScheme,
			Amount: incrementalAmount, TaxAmount: incrementalTax, CreditAmount: glCredit, CostAmount: incrementalCost,
			Currency: order.Currency, CrmContactID: crmContactID, CustomerIdentifier: customerIdentifier, CustomerName: customerName,
			UserID: req.RequestedBy.String(), Description: "Edit Sale increase — " + order.OrderNumber,
		}, req.TenantSlug)
	}

	return nil
}

// increaseSettlement is resolveIncreaseSettlement's resolved decision.
type increaseSettlement struct {
	scheme   string // "credit" | "collectNow" | "roomCharge"
	method   string // tender type, set when scheme is "collectNow" or "roomCharge"
	tenderID uuid.UUID
	// noTenderFallback is true when scheme=="credit" was chosen only because no active
	// tender matching the silent "cash" default could be found for this tenant — NOT because
	// credit was explicitly requested or the original sale was already on-account. Lets the
	// caller surface the real, actionable cause (missing tender config) instead of a
	// misleading "attach a customer" message when a walk-in sale then also lacks one.
	noTenderFallback bool
}

// resolveIncreaseSettlement decides how an Edit-Sale increase's incremental value settles — see
// EditSaleRequest.IncreaseSettlement's doc comment for the full rule. Never returns an error for
// the silent-default (no explicit request field, order wasn't already on-account) case even if
// no active "cash" tender is configured for the tenant — falls back to "credit" so the edit
// still succeeds exactly as it always has, rather than failing on a config gap this fix didn't
// create. The fallback is flagged via noTenderFallback so a subsequent "no identifiable
// customer" failure (walk-in sale, no phone) can explain the real cause instead of just telling
// the cashier to attach a customer.
func (s *Service) resolveIncreaseSettlement(ctx context.Context, tenantID uuid.UUID, req EditSaleRequest, onAccount bool) (increaseSettlement, error) {
	if req.IncreaseSettlement == "credit" {
		return increaseSettlement{scheme: "credit"}, nil
	}
	if req.IncreaseSettlement == payments.TenderRoomCharge {
		// Charge to Room (review M-5, owner decision 2026-11-14): only for a sale charged to a
		// room whose stay is still open. Checked here, before any line is written, so a refusal
		// leaves the sale as it was; ChargeSaleEditToRoom checks again under the locks.
		stay, err := payments.RoomChargeStayOpen(ctx, s.client, tenantID, req.OrderID)
		if err != nil {
			return increaseSettlement{}, fmt.Errorf("find the sale's room stay: %w", err)
		}
		if stay == nil {
			return increaseSettlement{}, payments.ErrRoomStayClosed
		}
		var tenderID uuid.UUID
		if t, terr := s.client.Tender.Query().
			Where(enttender.TenantID(tenantID), enttender.TypeEQ(payments.TenderRoomCharge), enttender.IsActive(true)).
			First(ctx); terr == nil {
			tenderID = t.ID
		}
		return increaseSettlement{scheme: "roomCharge", method: payments.TenderRoomCharge, tenderID: tenderID}, nil
	}
	method := req.IncreaseSettlement
	explicit := method != ""
	if method == "" {
		if onAccount {
			return increaseSettlement{scheme: "credit"}, nil
		}
		method = "cash" // silent default when the original sale wasn't on-account
	}
	t, err := s.client.Tender.Query().
		Where(enttender.TenantID(tenantID), enttender.TypeEQ(method), enttender.IsActive(true)).
		First(ctx)
	if err != nil {
		if explicit {
			return increaseSettlement{}, fmt.Errorf("no active %q tender configured for this tenant", method)
		}
		// graceful fallback for the silent default — flagged so the caller can explain why.
		return increaseSettlement{scheme: "credit", method: method, noTenderFallback: true}, nil
	}
	return increaseSettlement{scheme: "collectNow", method: method, tenderID: t.ID}, nil
}

// recomputePaidTotal is payments.Service.RecomputePaidTotal's logic, inlined here because
// saleedit holds no payments.Service (it uses only the payments package's room charge helpers,
// and payments never imports saleedit). Sums completed, non-on_account payments and persists the
// total onto the order.
func (s *Service) recomputePaidTotal(ctx context.Context, orderID uuid.UUID) error {
	rows, err := s.client.POSPayment.Query().
		Where(pospayment.OrderID(orderID), pospayment.Status("completed")).
		All(ctx)
	if err != nil {
		return fmt.Errorf("sum completed payments: %w", err)
	}
	var collected float64
	for _, p := range rows {
		if method, _ := p.PaymentData["method"].(string); method != "on_account" {
			collected += p.Amount
		}
	}
	return s.client.POSOrder.UpdateOneID(orderID).SetPaidTotal(collected).Exec(ctx)
}

// nilIfEmpty is the ent SetNillableX-friendly form of an optional string field.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// dispatchEditIncreaseConsumption records the incremental inventory consumption for an Edit-Sale
// increase off the request path — see the comment at its call site in applyInPlaceIncrease.
// outletID/warehouseID attribute the deduction to the order's own operating outlet (warehouseID
// may be "" when the outlet has no configured default warehouse — inventory-api then falls back
// to outletID's own resolution, and ultimately the tenant-default, exactly as before this field
// existed).
func (s *Service) dispatchEditIncreaseConsumption(tenantID, orderID, editID uuid.UUID, outletID, warehouseID string, items []inventory.ConsumptionItem) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("edit-increase consumption dispatch panic recovered",
					zap.String("order_id", orderID.String()), zap.String("edit_id", editID.String()), zap.Any("panic", r))
			}
		}()
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := s.inventoryClient.RecordConsumption(dctx, tenantID.String(), inventory.ConsumptionRequest{
			OrderID: orderID.String(), Items: items, OutletID: outletID, WarehouseID: warehouseID,
			Reason: "sale_edit_increase", IdempotencyKey: "pos-edit-increase-" + editID.String(),
		}); err != nil {
			s.log.Warn("edit increase: inventory consumption failed (non-fatal; can be reconciled)",
				zap.String("order_id", orderID.String()), zap.String("edit_id", editID.String()), zap.Error(err))
		}
	}()
}

// dispatchEditIncreaseGL posts the incremental GL entry for an Edit-Sale increase off the
// request path — see the comment at its call site in applyInPlaceIncrease.
func (s *Service) dispatchEditIncreaseGL(orderID, editID uuid.UUID, req treasury.SaleEditGLRequest, tenantSlug string) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("edit-increase GL dispatch panic recovered",
					zap.String("order_id", orderID.String()), zap.String("edit_id", editID.String()), zap.Any("panic", r))
			}
		}()
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := s.treasuryClient.PostSaleEditGL(dctx, tenantSlug, req); err != nil {
			s.log.Warn("edit increase: treasury GL post failed (non-fatal; can be reconciled)",
				zap.String("order_id", orderID.String()), zap.String("edit_id", editID.String()), zap.Error(err))
		}
	}()
}

// resolvedAddedLineTax is a package-local carrier for orders.Service.ResolveLineTaxes' per-line
// result — that function's element type is unexported (orders.resolvedLineTax), so it can only
// be consumed via field access at the call site, never named directly in this package; this type
// just gives applyInPlaceIncrease's added-lines loop something concrete to declare a slice of.
type resolvedAddedLineTax struct {
	codeID    string
	kraCode   string
	rate      float64
	amount    float64
	inclusive bool
	hasInfo   bool
}

// lineTaxAmount computes a line's tax amount from its rate, mirroring
// orders.Service.EditOrderLine's own formula (rate× total, or the inclusive-price backout).
// Used ONLY as applyInPlaceIncrease's defensive fallback for the (never-expected-in-production)
// case where orderSvc isn't wired — orders.ResolveLineTaxes (catalog code → till rate → outlet
// fallback VAT) is the real, centralized resolution every other path uses.
func lineTaxAmount(total float64, priceIncludesTax bool, taxRate *float64) *float64 {
	if taxRate == nil || *taxRate <= 0 {
		return nil
	}
	rate := *taxRate / 100
	amt := total * rate
	if priceIncludesTax {
		amt = total - total/(1+rate)
	}
	v := money.Round2(amt)
	return &v
}

// createAddendumOrder is the fiscalized-increase path — UNCHANGED behavior from before this
// rework: a linked sub-order with its own docket/receipt, tagged metadata.related_order_id for
// lineage.
//
// KNOWN GAP (not fixed in this pass — see the 2026-08-30 remediation plan, Batch 3): despite the
// name, this does NOT run a create→finalize pipeline. orders.CreateOrder leaves a `retail`
// subtype order in `draft` status (no payment, no pos.sale.finalized) — so until a human
// separately opens and pays this addendum, it has posted NO inventory consumption, NO GL, and NO
// AR/KRA invoice at all, contradicting what this comment used to claim. pos-ui opens a payment
// modal immediately after a successful edit that returns a linked_addendum_order_id, but if that
// modal is dismissed the addendum silently sits unpaid and unconsumed. Fixing this for real means
// wiring a payments.Service dependency into saleedit (an import this package doesn't currently
// take) to auto-finalize+settle using the same resolveIncreaseSettlement resolution the
// non-fiscalized branch already uses — deliberately deferred rather than rushed, since it touches
// the core checkout/finalization pipeline for every fiscalized tenant, not just Edit-Sale.
func (s *Service) createAddendumOrder(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, diff lineDiff, req EditSaleRequest) (uuid.UUID, error) {
	if s.orderSvc == nil {
		return uuid.Nil, fmt.Errorf("addendum order creation is not available (order service unwired)")
	}
	lines := make([]orders.OrderLineInput, 0, len(diff.added)+len(diff.increased))
	for _, a := range diff.added {
		lines = append(lines, orders.OrderLineInput{
			CatalogItemID: a.CatalogItemID, SKU: a.SKU, Name: a.Name, Quantity: a.Quantity,
			UnitPrice: a.UnitPrice, TotalPrice: money.Round2(a.UnitPrice * a.Quantity),
			TaxCodeID: a.TaxCodeID, PriceIncludesTax: a.PriceIncludesTax, TaxRate: a.TaxRate,
		})
	}
	for _, inc := range diff.increased {
		lines = append(lines, orders.OrderLineInput{
			CatalogItemID: inc.Line.CatalogItemID, SKU: inc.Line.Sku, Name: inc.Line.Name, Quantity: inc.ByQty,
			UnitPrice: inc.Req.UnitPrice, TotalPrice: money.Round2(inc.Req.UnitPrice * inc.ByQty),
			TaxCodeID: inc.Req.TaxCodeID, PriceIncludesTax: inc.Req.PriceIncludesTax, TaxRate: inc.Req.TaxRate,
		})
	}
	if len(lines) == 0 {
		return uuid.Nil, nil
	}

	customerName, customerPhone := "", ""
	if order.CustomerName != nil {
		customerName = *order.CustomerName
	}
	if order.CustomerPhone != nil {
		customerPhone = *order.CustomerPhone
	}
	if req.CustomerName != "" {
		customerName = req.CustomerName
	}
	if req.CustomerIdentifier != "" {
		customerPhone = req.CustomerIdentifier
	}

	addendum, err := s.orderSvc.CreateOrder(ctx, orders.CreateOrderRequest{
		TenantID: tenantID, TenantSlug: req.TenantSlug, OutletID: order.OutletID, UserID: req.RequestedBy,
		// An addendum sub-order must always match its parent's currency, not the outlet's
		// currently-configured one (which could theoretically have changed since the sale).
		Currency: order.Currency, Lines: lines, OrderSubtype: "retail", Source: "back_office",
		CustomerName: customerName, CustomerPhone: customerPhone,
		Metadata: map[string]any{
			"related_order_id": order.ID.String(),
			"edit_addendum":    true,
			"edit_reason":      req.Reason,
		},
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("create addendum order: %w", err)
	}
	return addendum.ID, nil
}

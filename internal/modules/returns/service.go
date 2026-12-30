// Package returns implements the POS sell-return/exchange lifecycle (initiate → approve →
// complete) as a callable service — extracted out of internal/http/handlers so other
// business modules (saleedit's fiscalized-reduction path) can reuse the exact same
// settlement logic (treasury refund, eTIMS credit note, inventory restock event) the
// customer-facing three-stage flow uses, instead of re-implementing it a second time.
// handlers.ReturnHandler is now a thin HTTP adapter over this package.
package returns

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	entoutletsetting "github.com/bengobox/pos-service/internal/ent/outletsetting"
	entoverride "github.com/bengobox/pos-service/internal/ent/poscatalogoverride"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
	entposorderline "github.com/bengobox/pos-service/internal/ent/posorderline"
	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/ent/posreturnline"
	"github.com/bengobox/pos-service/internal/modules/customers"
	"github.com/bengobox/pos-service/internal/modules/documents"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/salecorrection"
	"github.com/bengobox/pos-service/internal/modules/treasury"
	"github.com/bengobox/pos-service/internal/platform/events"
)

// Service orchestrates the return/exchange lifecycle.
type Service struct {
	log            *zap.Logger
	client         *ent.Client
	treasuryClient *treasury.Client
	publisher      *events.Publisher
	auditSvc       *audit.Service
	// orderSvc creates exchange replacement orders through the normal sale pipeline.
	orderSvc *orders.Service
	// completion closes a fully paid exchange replacement order the way a till payment does
	// (payments.Service.RecheckCompletion), which publishes pos.sale.finalized so the sale reaches
	// treasury, KRA eTIMS and inventory. A bare status change publishes none of that.
	completion OrderCompletion
	// seq, when wired, mints return numbers through the tenant-configurable document sequence
	// (numeric by default), falling back to the legacy RET-<epoch-ms> format.
	seq *documents.SequenceService
}

// NewService wires the returns orchestrator.
func NewService(log *zap.Logger, client *ent.Client, treasuryClient *treasury.Client, publisher *events.Publisher) *Service {
	return &Service{log: log.Named("returns"), client: client, treasuryClient: treasuryClient, publisher: publisher}
}

// SetAuditService wires the centralized audit trail for refunds/returns.
func (s *Service) SetAuditService(a *audit.Service) { s.auditSvc = a }

// WithSequence wires the document-sequence service so return numbers are minted through the
// tenant's pos_return sequence (numeric by default), falling back to the legacy format.
func (s *Service) WithSequence(seq *documents.SequenceService) *Service {
	s.seq = seq
	return s
}

// SetOrderService wires the orders service used to create exchange replacement orders.
func (s *Service) SetOrderService(svc *orders.Service) { s.orderSvc = svc }

// OrderCompletion completes an order whose payments cover its total. Satisfied by *payments.Service.
type OrderCompletion interface {
	RecheckCompletion(ctx context.Context, tenantID, orderID uuid.UUID) error
}

// SetOrderCompletion wires the payment-completion path used to finish exchange replacement orders.
func (s *Service) SetOrderCompletion(c OrderCompletion) { s.completion = c }

// Client exposes the ent client for read-only list/detail queries in the HTTP layer.
func (s *Service) Client() *ent.Client { return s.client }

// CreateReturn initiates a return/exchange against a finalized order. Unless
// req.BypassGuards is set (the admin Edit-Sale caller only), it enforces the outlet's
// return-window age limit and the per-item is_returnable flag — the same guards the
// customer-facing lifecycle has always enforced.
func (s *Service) CreateReturn(ctx context.Context, tenantID uuid.UUID, req CreateReturnRequest) (*ent.POSReturn, error) {
	if len(req.Lines) == 0 {
		return nil, fmt.Errorf("at least one return line is required")
	}

	order, err := s.client.POSOrder.Query().
		Where(entposorder.ID(req.OrderID), entposorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("order not found")
		}
		return nil, fmt.Errorf("load order: %w", err)
	}

	// A return belongs to the outlet that made the sale. The UI does not send outlet_id and the
	// X-Outlet-ID fallback is sometimes absent, which stored a nil outlet and lost the location
	// the goods should go back to.
	if req.OutletID == uuid.Nil {
		req.OutletID = order.OutletID
	}

	if !req.BypassGuards {
		if outletSetting, settingErr := s.client.OutletSetting.Query().
			Where(entoutletsetting.OutletID(order.OutletID)).
			Only(ctx); settingErr == nil {
			windowDays := outletSetting.ReturnWindowDays
			if windowDays > 0 && time.Since(order.CreatedAt) > time.Duration(windowDays)*24*time.Hour {
				return nil, fmt.Errorf("return window has expired")
			}
		}
	}

	// Lines are checked against the sale inside a transaction that locks the order row, so two
	// returns submitted at once cannot both claim the same remaining quantity.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("create return: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockOrder(ctx, tx, order.ID); err != nil {
		return nil, fmt.Errorf("load order: lock: %w", err)
	}
	txSvc := &Service{log: s.log, client: tx.Client()}
	lines, err := txSvc.resolveReturnLines(ctx, order.ID, req.Lines, req.BypassGuards)
	if err != nil {
		return nil, err
	}
	req.Lines = lines

	if !req.BypassGuards {
		skus := make([]string, 0, len(req.Lines))
		for _, l := range req.Lines {
			if l.SKU != "" {
				skus = append(skus, l.SKU)
			}
		}
		if len(skus) > 0 {
			nonReturnableOverrides, _ := s.client.POSCatalogOverride.Query().
				Where(
					entoverride.TenantID(tenantID),
					entoverride.InventorySkuIn(skus...),
					entoverride.IsReturnableEQ(false),
				).
				All(ctx)
			if len(nonReturnableOverrides) > 0 {
				names := make([]string, 0, len(nonReturnableOverrides))
				for _, it := range nonReturnableOverrides {
					names = append(names, it.InventorySku)
				}
				return nil, fmt.Errorf("return not allowed for: %s", strings.Join(names, ", "))
			}
		}
	}

	returnType := req.ReturnType
	if returnType == "" {
		returnType = "refund"
	}

	onAccount := orders.SettledOnAccount(ctx, s.client, tenantID, req.OrderID)
	restrictOnAccount := s.creditSaleRefundRestricted(ctx, tenantID, req.OrderID)
	if perr := validateRefundChannel(reasonCodePtr(req.ReasonCode), posreturn.ReturnType(returnType), req.RefundChannel, onAccount, restrictOnAccount); perr != nil {
		return nil, perr
	}
	// A refund with no channel chosen goes back the way the sale was paid (owner decision
	// 2026-11-12), so treasury books it against the account the money went to. Store credit,
	// exchanges and on-account sales keep their own defaults.
	if req.RefundChannel == "" && returnType == string(posreturn.ReturnTypeRefund) && !onAccount {
		req.RefundChannel = payments.OriginalRefundChannel(ctx, s.client, tenantID, req.OrderID)
	}

	returnNumber := documents.FallbackNumber("RET")
	if s.seq != nil {
		if n, err := s.seq.GenerateNumber(ctx, tenantID, documents.DocTypePosReturn); err == nil && n != "" {
			returnNumber = n
		}
	}

	var refundAmount float64
	for _, l := range req.Lines {
		refundAmount += l.TotalPrice
	}

	md := map[string]any{"on_account_sale": onAccount}
	if req.BypassGuards {
		// BypassGuards is the admin Edit-Sale signal — tag the return's SOURCE too (distinct
		// from the guard bypass itself) so pos-ui's Returns list can badge it "Edited" instead
		// of a customer-initiated return, even though the underlying settlement is identical.
		md["source"] = "edit_sale"
	}

	ret, err := tx.POSReturn.Create().
		SetTenantID(tenantID).
		SetOutletID(req.OutletID).
		SetOrderID(req.OrderID).
		SetReturnNumber(returnNumber).
		SetReturnType(posreturn.ReturnType(returnType)).
		SetStatus(posreturn.StatusPending).
		SetReason(req.Reason).
		SetNillableReasonCode(reasonCodePtr(req.ReasonCode)).
		SetNillableRefundChannel(refundChannelPtr(req.RefundChannel)).
		SetRefundAmount(refundAmount).
		SetRequestedBy(req.RequestedBy).
		SetMetadata(md).
		SetNillableCreatedAt(req.ReturnDate).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create return: %w", err)
	}

	// Lines are written in the same transaction as the return: a return whose lines failed to
	// save used to be kept anyway, and completing it then restocked nothing.
	for _, l := range req.Lines {
		if _, lerr := tx.POSReturnLine.Create().
			SetReturnID(ret.ID).
			SetOrderLineID(l.OrderLineID).
			SetSku(l.SKU).
			SetName(l.Name).
			SetQuantity(l.Quantity).
			SetUnitPrice(l.UnitPrice).
			SetTotalPrice(l.TotalPrice).
			SetReason(l.Reason).
			Save(ctx); lerr != nil {
			return nil, fmt.Errorf("create return: line %s: %w", l.SKU, lerr)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create return: commit: %w", err)
	}

	if s.auditSvc != nil {
		amt := refundAmount
		oid := req.OutletID
		s.auditSvc.Record(ctx, audit.Entry{
			TenantID:    tenantID,
			OutletID:    &oid,
			ActorUserID: req.RequestedBy,
			Action:      "return.refund",
			EntityType:  "pos_return",
			EntityID:    ret.ID.String(),
			Reason:      req.Reason,
			Amount:      &amt,
			After:       map[string]any{"return_type": returnType, "order_id": req.OrderID.String(), "return_number": returnNumber},
		})
	}

	if s.publisher != nil {
		linesSummary := make([]map[string]any, 0, len(req.Lines))
		for _, l := range req.Lines {
			linesSummary = append(linesSummary, map[string]any{
				"sku": l.SKU, "name": l.Name, "quantity": l.Quantity, "total_price": l.TotalPrice,
			})
		}
		_ = s.publisher.PublishReturnInitiated(ctx, tenantID, map[string]any{
			"return_id":     ret.ID,
			"order_id":      req.OrderID,
			"outlet_id":     req.OutletID,
			"return_type":   returnType,
			"refund_amount": refundAmount,
			"lines":         linesSummary,
		})
	}

	return ret, nil
}

// ApproveReturn is the decision-only approve/reject step — no money movement here (see
// CompleteReturn's doc comment for why that split exists).
func (s *Service) ApproveReturn(ctx context.Context, tenantID uuid.UUID, returnID uuid.UUID, req ApproveReturnRequest) (*ent.POSReturn, error) {
	ret, err := s.client.POSReturn.Get(ctx, returnID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("return not found")
		}
		return nil, fmt.Errorf("get return: %w", err)
	}
	if ret.TenantID != tenantID {
		return nil, fmt.Errorf("return not found")
	}
	if ret.Status != posreturn.StatusPending {
		return nil, fmt.Errorf("return is not pending")
	}

	newStatus := posreturn.StatusApproved
	if req.Action == "reject" {
		newStatus = posreturn.StatusRejected
	}

	update := s.client.POSReturn.UpdateOne(ret).SetStatus(newStatus)
	if req.ApproverID != uuid.Nil {
		update = update.SetApprovedBy(req.ApproverID)
	}

	if rc := refundChannelPtr(req.RefundChannel); rc != nil {
		onAccount := orders.SettledOnAccount(ctx, s.client, tenantID, ret.OrderID)
		restrictOnAccount := s.creditSaleRefundRestricted(ctx, tenantID, ret.OrderID)
		if perr := validateRefundChannel(ret.ReasonCode, ret.ReturnType, string(*rc), onAccount, restrictOnAccount); perr != nil {
			return nil, perr
		}
		update = update.SetNillableRefundChannel(rc)
	}

	if strings.TrimSpace(req.Notes) != "" {
		md := cloneReturnMetadata(ret.Metadata)
		if newStatus == posreturn.StatusRejected {
			md["rejection_notes"] = req.Notes
		} else {
			md["approval_notes"] = req.Notes
		}
		update = update.SetMetadata(md)
	}

	updated, err := update.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("update return: %w", err)
	}

	if s.auditSvc != nil {
		action := "return.approved"
		if newStatus == posreturn.StatusRejected {
			action = "return.rejected"
		}
		oid := ret.OutletID
		s.auditSvc.Record(ctx, audit.Entry{
			TenantID:    tenantID,
			OutletID:    &oid,
			ActorUserID: req.ApproverID,
			Action:      action,
			EntityType:  "pos_return",
			EntityID:    returnID.String(),
			Reason:      req.Notes,
			After:       map[string]any{"status": string(newStatus), "return_number": ret.ReturnNumber},
		})
	}

	return updated, nil
}

// CompleteReturn is the final fulfilment step. Only an APPROVED return can be completed; it
// settles the money (treasury refund + eTIMS credit note) and publishes
// return.completed/exchange.completed (inventory restock + treasury settlement), then marks
// the return completed.
func (s *Service) CompleteReturn(ctx context.Context, tenantID uuid.UUID, tenantSlug string, returnID uuid.UUID, req CompleteReturnRequest) (*ent.POSReturn, *ExchangeResult, error) {
	// The return row stays locked until it is marked completed. A second completion of the same
	// return (a double click, two tills) waits, then finds it completed and stops, instead of
	// creating a second exchange order, a second refund and a second restock.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("complete return: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ret, err := lockReturn(ctx, tx, posreturn.ID(returnID))
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil, fmt.Errorf("return not found")
		}
		return nil, nil, fmt.Errorf("get return: %w", err)
	}
	if ret.TenantID != tenantID {
		return nil, nil, fmt.Errorf("return not found")
	}
	if ret.Status != posreturn.StatusApproved {
		return nil, nil, fmt.Errorf("only an approved return can be completed")
	}

	lines, err := s.client.POSReturnLine.Query().
		Where(posreturnline.ReturnID(returnID)).
		All(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("get return: lines: %w", err)
	}

	update := tx.POSReturn.UpdateOne(ret).SetStatus(posreturn.StatusCompleted)

	// Restock or write off: the manager's explicit choice wins, otherwise the outlet's policy
	// (damaged/defective/expired are written off by default).
	restock := s.restockByPolicy(ctx, ret.OutletID, ret.ReasonCode)
	if req.Restock != nil {
		restock = *req.Restock
	}

	onAccount := orders.SettledOnAccount(ctx, s.client, tenantID, ret.OrderID)
	refundChannel := ""
	if ret.RefundChannel != nil {
		refundChannel = string(*ret.RefundChannel)
	}
	if rc := refundChannelPtr(req.RefundChannel); rc != nil {
		refundChannel = string(*rc)
		update = update.SetNillableRefundChannel(rc)
	}
	if refundChannel == "" && ret.ReturnType != posreturn.ReturnTypeStoreCredit && !onAccount {
		// A return created before the original-method default (or an exchange leftover) still
		// goes back the way the sale was paid.
		refundChannel = payments.OriginalRefundChannel(ctx, s.client, tenantID, ret.OrderID)
		if rc := refundChannelPtr(refundChannel); rc != nil {
			update = update.SetNillableRefundChannel(rc)
		}
	}
	if refundChannel == "" {
		refundChannel = defaultRefundChannel(ret.ReturnType, onAccount)
		if rc := refundChannelPtr(refundChannel); rc != nil {
			update = update.SetNillableRefundChannel(rc)
		}
	}
	// A room-charged sale is credited back to the stay's folio while the stay is open (owner
	// decision 2026-11-12), whatever money channel was picked. Once the stay is checked out the
	// refund goes through the chosen channel, and a stored room_folio falls back to cash.
	// restChannel is that chosen channel: it also carries any part of the refund the folio no
	// longer owes (see the folio credit below).
	restChannel := refundChannel
	if restChannel == "" || restChannel == payments.RefundChannelRoomFolio {
		restChannel = string(posreturn.RefundChannelCash)
	}
	var folioStay *ent.RoomGuest
	if !onAccount && ret.ReturnType != posreturn.ReturnTypeStoreCredit &&
		refundChannel != "store_credit" && refundChannel != "offset_invoice" &&
		payments.OriginalRefundChannel(ctx, s.client, tenantID, ret.OrderID) == payments.RefundChannelRoomFolio {
		stay, serr := payments.OpenRoomStayForOrder(ctx, s.client, tenantID, ret.OrderID)
		if serr != nil {
			// Never "no stay" on a failed lookup: that would refund the room charge as money.
			return nil, nil, fmt.Errorf("complete return: room stay: %w", serr)
		}
		folioStay = stay
	}
	switch {
	case folioStay != nil && refundChannel != payments.RefundChannelRoomFolio:
		refundChannel = payments.RefundChannelRoomFolio
		update = update.SetNillableRefundChannel(refundChannelPtr(refundChannel))
	case folioStay == nil && refundChannel == payments.RefundChannelRoomFolio:
		refundChannel = string(posreturn.RefundChannelCash)
		update = update.SetNillableRefundChannel(refundChannelPtr(refundChannel))
	}
	restrictOnAccount := s.creditSaleRefundRestricted(ctx, tenantID, ret.OrderID)
	if perr := validateRefundChannel(ret.ReasonCode, ret.ReturnType, refundChannel, onAccount, restrictOnAccount); perr != nil {
		return nil, nil, perr
	}

	// Exchange fulfilment: create the replacement order and net the price difference —
	// dearer replacement → the delta is collected as a normal payment on the new order;
	// cheaper → the leftover is refunded through the (policy-validated) channel below.
	exchange, exErr := s.fulfilExchange(ctx, tenantID, ret, req)
	if exErr != nil {
		return nil, nil, exErr
	}
	if exchange != nil {
		update = update.SetExchangeOrderID(exchange.OrderID)
	}

	// Money movement: settle in treasury for a cash/mpesa/bank refund, a store-credit return,
	// an offset_invoice (credit-sale) return and an exchange. A store-credit return type with no
	// channel persisted yet defaults to the store_credit channel, but ONLY when the original
	// sale was NOT on account (see the on-account guard above).
	//
	// An exchange settles its full returned value too: the return is a real refund (KRA gets the
	// credit note, the books reverse the sale), of which exchangeCredit pays for the replacement
	// order (treasury parks it in exchange clearing) and only the leftover goes to the customer.
	settleAmount := ret.RefundAmount
	exchangeCredit := 0.0
	if exchange != nil {
		exchangeCredit = exchange.ExchangeCredit
	}
	paidOut := settleAmount - exchangeCredit
	// The part the customer paid with loyalty points comes back as points, in this transaction, and
	// only the rest is refunded. A return with nothing else to settle goes to treasury wholly on the
	// loyalty channel; otherwise the points part is a second treasury portion (pointsRest).
	pointsValue, pointsBack, perr := s.returnPoints(ctx, tx, ret, paidOut)
	if perr != nil {
		return nil, nil, fmt.Errorf("complete return: loyalty points: %w", perr)
	}
	paidOut -= pointsValue
	if exchange != nil {
		exchange.PointsValue = pointsValue
	}
	onlyPoints := pointsValue > 0 && settleAmount-pointsValue <= 0.009
	if onlyPoints {
		folioStay, refundChannel = nil, payments.RefundChannelLoyalty
		update = update.SetRefundChannel(posreturn.RefundChannelLoyalty)
	}
	// The folio is credited at most what it still owes, so a folio the guest already settled is
	// never driven negative; the rest (restAmount) is refunded through restChannel as a second
	// treasury portion. The credit is written in the same transaction as the completion, so a
	// failed credit leaves the return approved; CreditRoomFolio is idempotent on the return number.
	folioCredit, restAmount := 0.0, 0.0
	if folioStay != nil && paidOut > 0.009 {
		// Capped at what the folio owes and at the sale's room-charged part (S2-20 review I-1):
		// a mixed cash and room sale credits the folio only for its room part.
		// A failed lookup fails the completion (the return stays approved and can be completed
		// again), never reads as "owes nothing", which would refund money the folio still bills.
		limit, lerr := payments.FolioCreditLimit(ctx, tx.Client(), folioStay, ret.OrderID, ret.ReturnNumber)
		if lerr != nil {
			return nil, nil, fmt.Errorf("complete return: room folio credit limit: %w", lerr)
		}
		folioCredit, restAmount = payments.SplitFolioCredit(paidOut, limit)
		if folioCredit == 0 {
			// Nothing left to credit: the whole refund goes through the chosen channel.
			folioStay, restAmount = nil, 0
			refundChannel = restChannel
			update = update.SetNillableRefundChannel(refundChannelPtr(refundChannel))
		} else if _, ferr := payments.CreditRoomFolio(ctx, tx.Client(), folioStay, folioCredit, ret.ReturnNumber, ret.ID, req.CompletedBy); ferr != nil {
			return nil, nil, fmt.Errorf("complete return: credit the room folio: %w", ferr)
		}
		if restAmount <= 0.009 {
			restAmount = 0
		}
	}
	rests := map[restKind]*restRefund{}
	if restAmount > 0 {
		rests[folioRest] = &restRefund{Amount: restAmount, Channel: restChannel}
	}
	if pointsValue > 0 && !onlyPoints {
		rests[pointsRest] = &restRefund{Amount: pointsValue, Channel: payments.RefundChannelLoyalty}
	}
	restPending := map[restKind]bool{}
	// A return of a fiscalised sale must reach KRA as a refund of the returned lines. The lines go
	// with the refund below when money is settled; otherwise the credit note is raised on its own.
	fiscal := s.fiscalRefundFor(ctx, tenantSlug, ret, lines)
	refundSent := false
	var treasuryRefundRef string
	var pendingRefund *mainRefund
	if settleAmount > 0.009 && s.treasuryClient != nil {
		if ret.ReturnType == posreturn.ReturnTypeStoreCredit && !onAccount && !onlyPoints {
			refundChannel = "store_credit"
			// Stored, so pos.return.completed tells treasury's GL backstop the same channel.
			update = update.SetNillableRefundChannel(refundChannelPtr(refundChannel))
		}

		// Sum the returned lines' VAT and COGS so treasury can reverse the exact tax + cost-of-goods.
		taxAmount := s.resolveReturnTax(ctx, ret.OrderID, lines)
		costAmount := s.resolveReturnCost(ctx, tenantID, ret.OrderID, lines)
		// Written-off goods never come back as an inventory asset, so their cost stays expensed:
		// no COGS reversal.
		if !restock {
			costAmount = 0
		}

		crmContactID, customerName, customerIdentifier := orders.ResolveOrderCustomer(ctx, s.client, tenantID, ret.OrderID)

		// A refund must settle in the ORIGINAL sale's currency, not a hardcoded assumption.
		currency := "KES"
		if origOrder, oerr := s.client.POSOrder.Get(ctx, ret.OrderID); oerr == nil && origOrder.Currency != "" {
			currency = origOrder.Currency
		}

		// A rest (what a folio no longer owed, or the points part) goes to treasury as its own
		// portion under a deterministic reference id, with its share of tax and cost; the first
		// portion keeps the lines and the exchange credit.
		firstAmount, firstTax, firstCost := settleAmount, taxAmount, costAmount
		for _, rest := range rests {
			ratio := rest.Amount / settleAmount
			rest.Tax, rest.Cost = money.Round2(taxAmount*ratio), money.Round2(costAmount*ratio)
			firstAmount, firstTax, firstCost = firstAmount-rest.Amount, firstTax-rest.Tax, firstCost-rest.Cost
		}
		refundResp, refundErr := s.treasuryClient.CreateRefund(ctx, tenantSlug, returnID.String(), treasury.RefundRequest{
			SourceService:      "pos",
			ReferenceID:        returnID.String(),
			ReferenceType:      "pos_return",
			Reference:          ret.ReturnNumber,
			Amount:             firstAmount,
			TaxAmount:          firstTax,
			Cost:               firstCost,
			Currency:           currency,
			Reason:             ret.Reason,
			RefundChannel:      payments.TreasuryRefundChannel(refundChannel),
			CrmContactID:       crmContactID,
			CustomerIdentifier: customerIdentifier,
			CustomerName:       customerName,
			OutletID:           returnOutlet(ret),
			OriginalOrderID:    fiscal.orderID,
			Lines:              fiscal.lines,
			ExchangeCredit:     exchangeCredit,
		})
		if refundErr != nil {
			s.log.Error("treasury refund call failed (non-fatal; RetryPendingRefunds sends it again)",
				zap.Error(refundErr), zap.String("return_id", returnID.String()),
				zap.String("refund_channel", refundChannel), zap.Float64("amount", settleAmount),
				zap.Float64("tax_amount", taxAmount), zap.Float64("cost", costAmount))
			// Kept on the return so the retry sends the same refund (S2-8 review I-1); treasury
			// books it once under the return id even when the GL backstop got there first.
			pendingRefund = &mainRefund{
				Amount: firstAmount, Tax: firstTax, Cost: firstCost, ExchangeCredit: exchangeCredit,
				Channel: payments.TreasuryRefundChannel(refundChannel), Currency: currency,
			}
		} else {
			treasuryRefundRef = refundResp.ID
			update = update.SetTreasuryRefundRef(treasuryRefundRef)
			refundSent = true
		}
		// A rest goes only after the main refund went through, under its own reference type (no
		// second credit note). Otherwise it waits as pending for RetryPendingRests; the
		// return.completed backstop books only the main part (ledger_refund_amount), so a rest is
		// never reversed twice.
		for _, kind := range restKinds {
			rest := rests[kind]
			if rest == nil {
				continue
			}
			restPending[kind] = true
			if refundSent {
				if rerr := s.postRest(ctx, tenantSlug, ret, kind, *rest); rerr != nil {
					s.log.Error("treasury rest refund failed (non-fatal; retried later)",
						zap.Error(rerr), zap.String("kind", kind.prefix), zap.String("return_id", returnID.String()),
						zap.String("refund_channel", rest.Channel), zap.Float64("amount", rest.Amount))
				} else {
					restPending[kind] = false
				}
			}
		}
	}

	creditNoteState := ""
	if len(fiscal.lines) > 0 && s.treasuryClient != nil {
		creditNoteState = creditNoteDone
		if !refundSent && !s.raiseFiscalCreditNote(ctx, tenantSlug, ret, fiscal) {
			creditNoteState = creditNotePending // StartCreditNoteRetry raises it later
		}
	}

	md := cloneReturnMetadata(ret.Metadata)
	if creditNoteState != "" {
		md[mdFiscalCreditNote] = creditNoteState
	}
	if pendingRefund != nil {
		pendingRefund.toMetadata(md)
	}
	md["completed_at"] = time.Now().UTC().Format(time.RFC3339)
	if req.CompletedBy != uuid.Nil {
		md["completed_by"] = req.CompletedBy.String()
	}
	if strings.TrimSpace(req.Notes) != "" {
		md["completion_notes"] = req.Notes
	}
	// Cash leaves the drawer whenever the channel is cash, whether or not the treasury call
	// above succeeded (that only books the ledger side).
	if refundChannel == string(posreturn.RefundChannelCash) && paidOut > 0.009 {
		md[MetaCashPaidOut] = paidOut
	}
	// A folio credit moves no cash; only the part beyond what the folio owed, when it goes back
	// in cash, leaves the drawer.
	if folioCredit > 0 {
		md[MetaFolioCredit] = folioCredit
		if restAmount > 0 && restChannel == string(posreturn.RefundChannelCash) {
			md[MetaCashPaidOut] = restAmount
		}
	}
	for kind, rest := range rests {
		kind.toMetadata(md, *rest, restPending[kind])
	}
	if pointsValue > 0 {
		md[MetaPointsValue] = pointsValue
		md[MetaPointsReturned] = pointsBack
	}
	// Inventory confirms the restock (and where the goods went) via inventory.return.restocked;
	// until then the return reads "restock pending". A write-off is final here: nothing goes
	// back to stock, so there is nothing for inventory to confirm.
	if restock {
		md[mdRestockDecision] = decisionRestock
		if s.publisher != nil && len(lines) > 0 {
			md[mdRestockStatus] = restockPending
		}
	} else {
		md[mdRestockDecision] = decisionWriteOff
		md[mdRestockStatus] = restockNotRestocked
		md[mdRestockUpdatedAt] = time.Now().UTC().Format(time.RFC3339)
	}
	update = update.SetMetadata(md)

	updated, err := update.Save(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("complete return: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("complete return: commit: %w", err)
	}

	if s.auditSvc != nil {
		amt := ret.RefundAmount
		oid := ret.OutletID
		s.auditSvc.Record(ctx, audit.Entry{
			TenantID:    tenantID,
			OutletID:    &oid,
			ActorUserID: req.CompletedBy,
			Action:      "return.completed",
			EntityType:  "pos_return",
			EntityID:    returnID.String(),
			Reason:      ret.Reason,
			Amount:      &amt,
			After:       map[string]any{"return_number": ret.ReturnNumber, "refund_channel": refundChannel, "treasury_refund_ref": treasuryRefundRef},
		})
	}

	var exchangeData map[string]any
	if ret.ReturnType == posreturn.ReturnTypeExchange && exchange != nil {
		exchangeData = map[string]any{
			"exchange_order_id": exchange.OrderID,
			"exchange_credit":   exchange.ExchangeCredit,
			"amount_payable":    exchange.AmountPayable,
		}
	}
	if err := s.publishCompleted(ctx, updated, lines, treasuryRefundRef, exchangeData); err != nil {
		s.log.Error("return completed but restock event was not written; use restock resync to retry",
			zap.String("return_id", returnID.String()), zap.Error(err))
	}

	return updated, exchange, nil
}

// publishCompleted writes return.completed / exchange.completed, the event inventory restocks
// from and treasury settles from. Shared by CompleteReturn and the restock resync so both send
// the identical payload. tenant_id is duplicated into the payload for consumers that read it
// there; the shared-events envelope carries it too.
func (s *Service) publishCompleted(ctx context.Context, ret *ent.POSReturn, lines []*ent.POSReturnLine, treasuryRefundRef string, exchangeData map[string]any) error {
	if s.publisher == nil {
		return nil
	}
	eventData := s.completedPayload(ctx, ret, lines, treasuryRefundRef)
	if ret.ReturnType == posreturn.ReturnTypeExchange {
		for k, v := range exchangeData {
			eventData[k] = v
		}
		return s.publisher.PublishExchangeCompleted(ctx, ret.TenantID, eventData)
	}
	return s.publisher.PublishReturnCompleted(ctx, ret.TenantID, eventData)
}

// completedPayload builds the return.completed payload inventory restocks from.
func (s *Service) completedPayload(ctx context.Context, ret *ent.POSReturn, lines []*ent.POSReturnLine, treasuryRefundRef string) map[string]any {
	sold := s.soldQtyBySKU(ctx, ret.OrderID)
	linesSummary := make([]map[string]any, 0, len(lines))
	for _, l := range lines {
		linesSummary = append(linesSummary, map[string]any{
			"order_line_id": l.OrderLineID,
			"sku":           l.Sku,
			"name":          l.Name,
			"quantity":      l.Quantity,
			"of_quantity":   sold[l.Sku],
			"unit_price":    l.UnitPrice,
		})
	}
	orderNumber, customerName, customerPhone := "", "", ""
	var crmContactID *uuid.UUID
	if o, err := s.client.POSOrder.Query().
		Where(entposorder.ID(ret.OrderID), entposorder.TenantID(ret.TenantID)).
		Select(entposorder.FieldOrderNumber, entposorder.FieldCustomerName, entposorder.FieldCustomerPhone).
		Only(ctx); err == nil {
		orderNumber = o.OrderNumber
		if o.CustomerName != nil {
			customerName = *o.CustomerName
		}
		if o.CustomerPhone != nil {
			customerPhone = *o.CustomerPhone
		}
		// The CRM link is the one the server made for the buyer's loyalty account; a phone
		// with no linked account stays unlinked.
		if customerPhone != "" {
			if acc, aerr := customers.FindAccountIn(ctx, s.client, ret.TenantID, customerPhone); aerr == nil && acc != nil {
				crmContactID = acc.CrmContactID
			}
		}
	}
	// Ids only for a CRM-linked customer (notifications-api looks the person up in the CRM);
	// an unlinked one keeps customer_name and customer_phone so the refund notice still reaches
	// them. See events.WithRecipient.
	payload := map[string]any{
		"tenant_id":           ret.TenantID.String(),
		"return_id":           ret.ID,
		"return_number":       ret.ReturnNumber,
		"order_id":            ret.OrderID,
		"order_number":        orderNumber,
		"outlet_id":           ret.OutletID,
		"return_type":         string(ret.ReturnType),
		"refund_amount":       ret.RefundAmount,
		"treasury_refund_ref": treasuryRefundRef,
		"lines":               linesSummary,
		// restock=false tells inventory to leave stock alone (goods written off). Returns from
		// before the restock policy carry no decision and restock as before.
		"restock": ret.Metadata[mdRestockDecision] != decisionWriteOff,
	}
	// The part beyond a folio credit and the points part are their own treasury refunds
	// (RestRefundReferenceType). ledger_refund_amount is what is booked under the return id, so
	// treasury's GL backstop reverses only that; refund_amount stays the return's whole value.
	rest, restTax := 0.0, 0.0
	for _, kind := range restKinds {
		if r, ok := kind.fromMetadata(ret.Metadata); ok {
			rest += r.Amount
			restTax += r.Tax
		}
	}
	if rest > 0.009 {
		payload["ledger_refund_amount"] = ret.RefundAmount - rest
	}
	// The returned lines' VAT, so the GL backstop reverses output VAT with the revenue when it
	// books the return before the S2S refund does (RR3-M2). Less the rest's share when a rest was
	// refunded under its own reference.
	if tax := s.resolveReturnTax(ctx, ret.OrderID, lines); tax > 0.009 {
		if tax -= restTax; tax > 0.009 {
			payload["tax_amount"] = money.Round2(tax)
		}
	}
	// The channel CompleteReturn settled through, on every return (S2-8 review I-1). When the S2S
	// refund failed, treasury's GL backstop books the return first and credits the account this
	// channel names, the same one the refund would: M-Pesa and the other mobile money tenders
	// their float, on account AR, store credit 2300, a folio credit the guest receivable (S2-20).
	if ret.RefundChannel != nil && *ret.RefundChannel != "" {
		payload["refund_channel"] = payments.TreasuryRefundChannel(string(*ret.RefundChannel))
	}
	return events.WithRecipient(payload, "customer", events.Recipient{CrmContactID: crmContactID, Name: customerName, Phone: customerPhone})
}

// CreateAndAutoComplete runs create → approve → complete back-to-back in one call, for an
// already-authorized admin caller (saleedit's fiscalized-reduction path) rather than the
// customer-facing three-stage UI flow. Always bypasses the return-window/returnable guards
// (see CreateRequest.BypassGuards) — an admin correcting a data-entry error is not a
// customer physically returning goods. Never an exchange (Edit-Sale reductions have no
// replacement items).
func (s *Service) CreateAndAutoComplete(ctx context.Context, tenantID uuid.UUID, tenantSlug string, req AutoCompleteRequest) (*ent.POSReturn, error) {
	ret, err := s.CreateReturn(ctx, tenantID, CreateReturnRequest{
		OrderID:      req.OrderID,
		OutletID:     req.OutletID,
		ReturnType:   "refund",
		Reason:       req.Reason,
		ReasonCode:   req.ReasonCode,
		Lines:        req.Lines,
		RequestedBy:  req.RequestedBy,
		BypassGuards: true,
	})
	if err != nil {
		return nil, fmt.Errorf("create: %w", err)
	}
	if _, err := s.ApproveReturn(ctx, tenantID, ret.ID, ApproveReturnRequest{
		Action:     "approve",
		ApproverID: req.RequestedBy,
	}); err != nil {
		return nil, fmt.Errorf("approve: %w", err)
	}
	completed, _, err := s.CompleteReturn(ctx, tenantID, tenantSlug, ret.ID, CompleteReturnRequest{
		CompletedBy: req.RequestedBy,
	})
	if err != nil {
		return nil, fmt.Errorf("complete: %w", err)
	}

	// Loyalty/commission clawback: CompleteReturn itself never does this (a plain customer
	// return doesn't automatically claw back points/commission today — a separate, existing
	// product behavior this method deliberately does not change). But routing a fiscalized
	// Edit-Sale reduction through this auto-complete path must NOT silently regress what the
	// non-fiscalized reversals-based path already did (reversals.stepLoyaltyCommission) — so
	// this admin-driven path claws back explicitly, using the same shared logic.
	s.clawbackLoyaltyAndCommission(ctx, tenantID, req.OrderID, completed, req.Lines)

	return completed, nil
}

// clawbackLoyaltyAndCommission prorates the clawback by the completed return's refund amount
// against the original order's total (1.0 if the order has no total to prorate against —
// matches reversals' own "no total, skip proration" guard by simply capping at 1). Best-effort:
// a lookup/write error here never fails the already-completed return.
func (s *Service) clawbackLoyaltyAndCommission(ctx context.Context, tenantID, orderID uuid.UUID, ret *ent.POSReturn, lines []LineInput) {
	order, err := s.client.POSOrder.Query().Where(entposorder.ID(orderID), entposorder.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return
	}
	ratio := 1.0
	if order.TotalAmount > 0.009 {
		ratio = ret.RefundAmount / order.TotalAmount
		if ratio > 1 {
			ratio = 1
		}
	}
	skus := map[string]bool{}
	for _, l := range lines {
		if l.SKU != "" {
			skus[l.SKU] = true
		}
	}
	reasonRef := ret.ReturnNumber
	if d := salecorrection.ReverseLoyalty(ctx, s.log, s.client, tenantID, orderID, ratio, reasonRef); d != "" {
		s.log.Info("edit-sale return: loyalty clawed back", zap.String("return_number", reasonRef), zap.String("detail", d))
	}
	if d := salecorrection.ReverseCommission(ctx, s.log, s.client, tenantID, orderID, skus, reasonRef); d != "" {
		s.log.Info("edit-sale return: commission voided", zap.String("return_number", reasonRef), zap.String("detail", d))
	}
}

// resolveReturnTax sums the VAT to reverse for the returned lines. The return line stores no tax, so
// we prorate the original POSOrderLine's tax_amount by the returned quantity (tax × returnedQty/lineQty).
// Lines without a matching priced order line or with no tax contribute 0. Errors => 0 (never blocks).
func (s *Service) resolveReturnTax(ctx context.Context, orderID uuid.UUID, lines []*ent.POSReturnLine) float64 {
	if len(lines) == 0 {
		return 0
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.OrderLineID != uuid.Nil {
			ids = append(ids, l.OrderLineID)
		}
	}
	if len(ids) == 0 {
		return 0
	}
	orderLines, err := s.client.POSOrderLine.Query().
		Where(entposorderline.OrderID(orderID), entposorderline.IDIn(ids...)).
		All(ctx)
	if err != nil {
		s.log.Warn("return refund: failed to resolve line tax (defaulting to 0)", zap.Error(err))
		return 0
	}
	byID := make(map[uuid.UUID]*ent.POSOrderLine, len(orderLines))
	for _, ol := range orderLines {
		byID[ol.ID] = ol
	}
	var total float64
	for _, l := range lines {
		ol, ok := byID[l.OrderLineID]
		if !ok || ol.TaxAmount == nil || *ol.TaxAmount == 0 || ol.Quantity <= 0 {
			continue
		}
		ratio := l.Quantity / ol.Quantity
		if ratio > 1 {
			ratio = 1
		}
		total += *ol.TaxAmount * ratio
	}
	return total
}

// resolveReturnCost sums the COGS of the returned goods so treasury can reverse Cost-of-Goods-Sold and
// trigger the restock reversal. Each returned line is costed at its original sale line's own unit
// cost (orders.LineUnitCosts), so the return backs out what the sale booked rather than whatever the
// catalog says today. A return line not tied to a sale line, or a sale line with no recorded cost,
// uses the current catalog cost. Missing cost => 0.
func (s *Service) resolveReturnCost(ctx context.Context, tenantID, orderID uuid.UUID, lines []*ent.POSReturnLine) float64 {
	if len(lines) == 0 {
		return 0
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.OrderLineID != uuid.Nil {
			ids = append(ids, l.OrderLineID)
		}
	}
	unitByLine := map[uuid.UUID]float64{}
	if len(ids) > 0 {
		orderLines, err := s.client.POSOrderLine.Query().
			Where(entposorderline.OrderID(orderID), entposorderline.IDIn(ids...)).
			All(ctx)
		if err != nil {
			s.log.Warn("return refund: failed to load sale lines for cost (using catalog cost)", zap.Error(err))
		} else {
			unitByLine = orders.LineUnitCosts(ctx, s.client, tenantID, orderLines)
		}
	}
	// Whatever is still unpriced (no sale line, or the sale lines failed to load) uses the catalog.
	var catalogSKUs []string
	for _, l := range lines {
		if _, ok := unitByLine[l.OrderLineID]; !ok && l.Sku != "" {
			catalogSKUs = append(catalogSKUs, l.Sku)
		}
	}
	var costBySKU map[string]float64
	if len(catalogSKUs) > 0 {
		costBySKU = orders.CatalogCostBySKU(ctx, s.client, tenantID, catalogSKUs)
	}
	var total float64
	for _, l := range lines {
		if c, ok := unitByLine[l.OrderLineID]; ok {
			total += c * l.Quantity
			continue
		}
		total += costBySKU[l.Sku] * l.Quantity
	}
	return total
}

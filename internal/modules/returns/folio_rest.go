package returns

import (
	"context"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// restRefund is a part of a return that goes to treasury as its own refund (see restKind): what an
// open stay's folio no longer owed, or the part that came back as loyalty points.
type restRefund struct {
	Amount, Tax, Cost float64
	Channel           string
}

// postRest sends a rest refund to treasury under RestRefundReferenceType (no credit-note document)
// and its deterministic id, with the return's outlet for GL attribution. It is sent only after the
// main refund went through: the main refund's credit note carries every returned line, and the
// return.completed GL backstop books only the main part (ledger_refund_amount).
func (s *Service) postRest(ctx context.Context, tenantRef string, ret *ent.POSReturn, kind restKind, rest restRefund) error {
	crmContactID, customerName, customerIdentifier := orders.ResolveOrderCustomer(ctx, s.client, ret.TenantID, ret.OrderID)
	currency := "KES"
	if o, err := s.client.POSOrder.Query().
		Where(entposorder.ID(ret.OrderID), entposorder.TenantID(ret.TenantID)).
		Only(ctx); err == nil && o.Currency != "" {
		currency = o.Currency
	}
	id := kind.refundID(ret.ID)
	_, err := s.treasuryClient.CreateRefund(ctx, tenantRef, id.String(), treasury.RefundRequest{
		SourceService: "pos", ReferenceID: id.String(), ReferenceType: RestRefundReferenceType,
		Reference: ret.ReturnNumber, Amount: rest.Amount, TaxAmount: rest.Tax, Cost: rest.Cost,
		Currency: currency, Reason: ret.Reason, RefundChannel: payments.TreasuryRefundChannel(rest.Channel),
		CrmContactID: crmContactID, CustomerIdentifier: customerIdentifier, CustomerName: customerName,
		OutletID: returnOutlet(ret),
	})
	return err
}

// toMetadata keeps a rest refund on the return, for the retry and for what the return shows.
func (k restKind) toMetadata(md map[string]any, r restRefund, pending bool) {
	md[k.key("amount")] = r.Amount
	md[k.key("channel")] = r.Channel
	md[k.key("tax")] = r.Tax
	md[k.key("cost")] = r.Cost
	if pending {
		md[k.key("pending")] = true
	}
}

// fromMetadata reads a rest refund back from the return's metadata.
func (k restKind) fromMetadata(md map[string]any) (restRefund, bool) {
	amount, _ := md[k.key("amount")].(float64)
	if amount <= 0.009 {
		return restRefund{}, false
	}
	r := restRefund{Amount: amount}
	r.Tax, _ = md[k.key("tax")].(float64)
	r.Cost, _ = md[k.key("cost")].(float64)
	r.Channel, _ = md[k.key("channel")].(string)
	if r.Channel == "" {
		r.Channel = string(posreturn.RefundChannelCash)
	}
	return r, true
}

// RetryPendingRests sends the rest refunds still marked pending and returns how many went through.
// It runs with the credit-note retry (StartCreditNoteRetry). Treasury dedupes on the rest's
// deterministic id, so a retry that races another pod still books it once.
//
// Oldest returns go first, restRetryBatch of each kind at a time. A rest treasury keeps refusing is
// tried maxRestAttempts times (about an hour at the 5 minute tick), then marked failed with one
// error log carrying ids only, and leaves the queue so it never starves newer ones.
func (s *Service) RetryPendingRests(ctx context.Context) int {
	if s.treasuryClient == nil {
		return 0
	}
	sent := 0
	for _, kind := range restKinds {
		sent += s.retryPendingRests(ctx, kind)
	}
	return sent
}

func (s *Service) retryPendingRests(ctx context.Context, kind restKind) int {
	rets, err := s.client.POSReturn.Query().
		Where(posreturn.StatusEQ(posreturn.StatusCompleted), func(sel *sql.Selector) {
			sel.Where(sqljson.ValueEQ(sel.C(posreturn.FieldMetadata), true, sqljson.Path(kind.key("pending"))))
		}).
		Order(ent.Asc(posreturn.FieldCreatedAt), ent.Asc(posreturn.FieldID)).
		Limit(restRetryBatch).
		All(ctx)
	if err != nil {
		s.log.Warn("rest refund retry: query failed", zap.String("kind", kind.prefix), zap.Error(err))
		return 0
	}
	sent := 0
	for _, ret := range rets {
		// The rest goes only after the main refund went through (RetryPendingRefunds).
		if refundPending(ret.Metadata) {
			continue
		}
		rest, ok := kind.fromMetadata(ret.Metadata)
		if ok {
			// Treasury resolves a tenant id in place of the slug on its S2S routes.
			if err := s.postRest(ctx, ret.TenantID.String(), ret, kind, rest); err != nil {
				s.recordRestFailure(ctx, ret.ID, kind)
				continue
			}
			sent++
		}
		s.updateReturnMeta(ctx, ret.ID, func(md map[string]any) {
			delete(md, kind.key("pending"))
			delete(md, kind.key("attempts"))
		})
	}
	return sent
}

// maxRestAttempts and restRetryBatch bound the rest retry (variables so tests can shrink the batch).
const maxRestAttempts = 12

var restRetryBatch = creditNoteRetryBatch

// recordRestFailure counts a failed retry and, at the cap, takes the rest out of the queue.
func (s *Service) recordRestFailure(ctx context.Context, returnID uuid.UUID, kind restKind) {
	s.updateReturnMeta(ctx, returnID, func(md map[string]any) {
		attempts, _ := md[kind.key("attempts")].(float64)
		attempts++
		md[kind.key("attempts")] = attempts
		if attempts >= maxRestAttempts {
			delete(md, kind.key("pending"))
			md[kind.key("failed")] = true
			s.log.Error("rest refund gave up after repeated treasury failures; settle it by hand",
				zap.String("kind", kind.prefix), zap.String("return_id", returnID.String()), zap.Int("attempts", int(attempts)))
		}
	})
}

// updateReturnMeta changes the return's metadata under its row lock.
func (s *Service) updateReturnMeta(ctx context.Context, returnID uuid.UUID, change func(map[string]any)) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	locked, err := lockReturn(ctx, tx, posreturn.ID(returnID))
	if err != nil {
		return
	}
	md := cloneReturnMetadata(locked.Metadata)
	change(md)
	if _, err := tx.POSReturn.UpdateOne(locked).SetMetadata(md).Save(ctx); err != nil {
		return
	}
	_ = tx.Commit()
}

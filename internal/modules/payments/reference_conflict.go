package payments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/syncfailure"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// referenceConflictKey marks, in payment_data and in the order's metadata, a sale whose manual
// code treasury refused because the code already paid something else (an invoice, an ordering
// order). The till recorded it while treasury could not be asked; a person has to decide.
const referenceConflictKey = "reference_conflict"

// referenceConflictEntityType files the same case in the SyncFailure review queue, next to the AR
// drift flags.
const referenceConflictEntityType = "payment_reference_conflict"

// duplicateReferenceCode is the code treasury answers a used manual code with (409).
const duplicateReferenceCode = "DUPLICATE_PAYMENT_REFERENCE"

// duplicateReferenceMessage reports whether err is treasury's 409 DUPLICATE_PAYMENT_REFERENCE and
// returns treasury's message. Retrying it can never succeed.
func duplicateReferenceMessage(err error) (string, bool) {
	var httpErr *treasury.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusConflict {
		return "", false
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if jerr := json.Unmarshal([]byte(httpErr.Body), &body); jerr != nil || body.Code != duplicateReferenceCode {
		return "", false
	}
	return body.Error, true
}

// hasReferenceConflict reports whether a payment was already flagged.
func hasReferenceConflict(p *ent.POSPayment) bool {
	if p == nil {
		return false
	}
	_, ok := p.PaymentData[referenceConflictKey]
	return ok
}

// flagReferenceConflict ends the treasury intent retries for a payment whose code treasury refused:
// it drops the pending mark (so the reconciler never picks it up again), stores reference_conflict
// on the payment and on the sale, and files a SyncFailure for review. Logged at Error once; a
// payment already flagged is left alone.
func (s *Service) flagReferenceConflict(ctx context.Context, paymentID, orderID uuid.UUID, message string) {
	p, err := s.client.POSPayment.Get(ctx, paymentID)
	if err != nil {
		s.log.Warn("reference conflict: could not load payment to flag it",
			zap.String("payment_id", paymentID.String()), zap.Error(err))
		return
	}
	if hasReferenceConflict(p) {
		return
	}
	if strings.TrimSpace(message) == "" {
		message = "this code was already used on another payment in treasury"
	}
	at := time.Now().UTC().Format(time.RFC3339)
	conflict := map[string]any{"message": message, "at": at}

	data := make(map[string]any, len(p.PaymentData)+1)
	for k, v := range p.PaymentData {
		data[k] = v
	}
	delete(data, intentPendingKey)
	data[referenceConflictKey] = conflict
	if err := s.client.POSPayment.UpdateOneID(paymentID).SetPaymentData(data).Exec(ctx); err != nil {
		s.log.Warn("reference conflict: could not flag payment", zap.String("payment_id", paymentID.String()), zap.Error(err))
		return
	}

	var tenantID uuid.UUID
	if order, oerr := s.client.POSOrder.Get(ctx, orderID); oerr == nil {
		tenantID = order.TenantID
		meta := make(map[string]any, len(order.Metadata)+1)
		for k, v := range order.Metadata {
			meta[k] = v
		}
		meta[referenceConflictKey] = map[string]any{"message": message, "at": at, "payment_id": paymentID.String()}
		if merr := s.client.POSOrder.UpdateOneID(orderID).SetMetadata(meta).Exec(ctx); merr != nil {
			s.log.Warn("reference conflict: could not flag sale", zap.String("order_id", orderID.String()), zap.Error(merr))
		}
	} else {
		s.log.Warn("reference conflict: could not load sale to flag it", zap.String("order_id", orderID.String()), zap.Error(oerr))
	}

	if tenantID != uuid.Nil {
		exists, _ := s.client.SyncFailure.Query().
			Where(syncfailure.TenantID(tenantID), syncfailure.EntityType(referenceConflictEntityType),
				syncfailure.ExternalID(paymentID.String()), syncfailure.IsResolved(false)).
			Exist(ctx)
		if !exists {
			if cerr := s.client.SyncFailure.Create().
				SetTenantID(tenantID).SetEntityType(referenceConflictEntityType).SetExternalID(paymentID.String()).
				SetErrorMessage(message).
				SetPayload(map[string]any{"order_id": orderID.String(), "payment_id": paymentID.String(),
					"reference": p.ExternalReference, "at": at}).
				Exec(ctx); cerr != nil {
				s.log.Warn("reference conflict: could not file review item", zap.String("payment_id", paymentID.String()), zap.Error(cerr))
			}
		}
	}

	s.log.Error("treasury refused a manual code already used elsewhere; sale flagged for review, no more retries",
		zap.String("order_id", orderID.String()), zap.String("payment_id", paymentID.String()),
		zap.String("reference", p.ExternalReference), zap.String("treasury_message", message))
}

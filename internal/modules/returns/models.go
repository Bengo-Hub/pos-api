package returns

import (
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/modules/salecorrection"
)

// MetaCashPaidOut is the cash handed back over the counter when a return completes on the cash
// channel: the refund amount for a refund, the leftover for a cheaper exchange. Shift cash-up
// (shifts.Summarize) subtracts it from the completing user's expected cash.
const MetaCashPaidOut = "cash_paid_out"

// Room-charged returns (payments.RefundChannelRoomFolio): MetaFolioCredit is what was credited
// to the open stay's folio; MetaFolioRestAmount and MetaFolioRestChannel are the part beyond
// what the folio still owed and the channel it was refunded through.
// MetaFolioRestPending marks a rest not yet sent to treasury (the main refund failed, or the
// rest call did); MetaFolioRestTax and MetaFolioRestCost keep its share for the retry.
const (
	MetaFolioCredit      = "folio_credit"
	MetaFolioRestAmount  = "folio_rest_amount"
	MetaFolioRestChannel = "folio_rest_channel"
	MetaFolioRestTax     = "folio_rest_tax"
	MetaFolioRestCost    = "folio_rest_cost"
	MetaFolioRestPending = "folio_rest_pending"
	// MetaFolioRestAttempts counts failed retries; after maxRestAttempts the rest is marked
	// MetaFolioRestFailed and left for staff to settle by hand.
	MetaFolioRestAttempts = "folio_rest_attempts"
	MetaFolioRestFailed   = "folio_rest_failed"
)

// Returns of a sale paid with loyalty points: MetaPointsValue is the part, in money, that came back
// as points and MetaPointsReturned the number of points. When the return also refunds money, the
// points part goes to treasury as its own refund, kept under the points_rest_ keys (pointsRest).
const (
	MetaPointsValue    = salecorrection.MetaPointsValue
	MetaPointsReturned = "points_returned"
)

// RestRefundReferenceType is the treasury reference type of a rest refund. Treasury raises a
// credit-note document only for "pos_return" refunds, and the main refund's credit note already
// carries every returned line, so a rest must not raise a second one.
const RestRefundReferenceType = "pos_return_rest"

// restKind is a part of a return that treasury books as its own refund beside the main one. Its
// metadata keys are the prefix plus _amount, _channel, _tax, _cost, _pending, _attempts and _failed.
type restKind struct{ prefix, idSuffix string }

var (
	// folioRest is the part of a room-charged return the open stay's folio no longer owed.
	folioRest = restKind{prefix: "folio_rest", idSuffix: "folio-rest"}
	// pointsRest is the part of a return that came back as loyalty points.
	pointsRest = restKind{prefix: "points_rest", idSuffix: "loyalty"}

	restKinds = []restKind{folioRest, pointsRest}
)

func (k restKind) key(part string) string { return k.prefix + "_" + part }

// refundID is the rest refund's deterministic treasury reference id, so a retry is idempotent in
// treasury.
func (k restKind) refundID(returnID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(returnID, []byte(k.idSuffix))
}

// LineInput is one line of a return/exchange request.
type LineInput struct {
	OrderLineID uuid.UUID `json:"order_line_id"`
	// CatalogItemID identifies a replacement item on an EXCHANGE (exchange_lines) — return
	// lines reference the original order line instead.
	CatalogItemID uuid.UUID `json:"catalog_item_id,omitempty"`
	SKU           string    `json:"sku"`
	Name          string    `json:"name"`
	Quantity      float64   `json:"quantity"`
	UnitPrice     float64   `json:"unit_price"`
	TotalPrice    float64   `json:"total_price"`
	Reason        string    `json:"reason"`
	// Per-line tax for EXCHANGE replacement lines (as priced in the catalog), so the
	// replacement order's payable equals the delta the cashier quoted.
	TaxCodeID        string   `json:"tax_code_id,omitempty"`
	PriceIncludesTax bool     `json:"price_includes_tax,omitempty"`
	TaxRate          *float64 `json:"tax_rate,omitempty"`
}

// CreateReturnRequest describes a new return/exchange to initiate against an order.
type CreateReturnRequest struct {
	OrderID    uuid.UUID
	OutletID   uuid.UUID
	ReturnType string // refund | exchange | store_credit
	Reason     string
	ReasonCode string // changed_mind | defective | damaged | wrong_item | expired | other
	// RefundChannel: cash | mpesa | mtn_momo_manual | airtel_money_manual | other_manual |
	// card_manual | bank | cheque | store_credit | offset_invoice. Empty refunds a refund return
	// to the sale's original payment method.
	RefundChannel string
	Lines         []LineInput
	RequestedBy   uuid.UUID
	// ReturnDate optionally backdates the return's recorded date (e.g. paperwork processed a
	// day after the customer actually brought the item back). Nil defaults to now, same as
	// before this field existed.
	ReturnDate *time.Time
	// BypassGuards skips the return-window-age check and the per-item is_returnable check —
	// for the admin Edit-Sale caller only (an authorized correction of a data-entry error is
	// not a customer physically returning goods). Never true for the customer-facing HTTP path.
	BypassGuards bool
}

// ApproveReturnRequest is the decision-only approve/reject step.
type ApproveReturnRequest struct {
	Action        string // approve | reject
	Notes         string
	RefundChannel string // optional override
	ApproverID    uuid.UUID
}

// CompleteReturnRequest is the final fulfilment step.
type CompleteReturnRequest struct {
	Notes         string
	RefundChannel string
	ExchangeLines []LineInput
	CompletedBy   uuid.UUID
	// Restock overrides the outlet's restock policy for this return: true puts the goods back
	// into sellable stock, false writes them off. Nil follows the policy (see restockByPolicy).
	Restock *bool
}

// ExchangeResult reports the replacement order + money split back to the caller.
type ExchangeResult struct {
	OrderID          uuid.UUID `json:"order_id"`
	OrderNumber      string    `json:"order_number"`
	ReplacementTotal float64   `json:"replacement_total"`
	ExchangeCredit   float64   `json:"exchange_credit"`
	// AmountPayable is what the customer still owes on the replacement order (dearer swap);
	// the till collects it through the normal payment flow.
	AmountPayable float64 `json:"amount_payable"`
	// Leftover is the value still owed TO the customer (cheaper swap); CompleteReturn
	// settles it in treasury via the chosen refund channel.
	Leftover float64 `json:"leftover_refund"`
	// PointsValue is the part of Leftover that came back as loyalty points, so the till tells the
	// cashier to hand over only the rest.
	PointsValue float64 `json:"points_value,omitempty"`
}

// AutoCompleteRequest is CreateAndAutoComplete's input — a reduction/removal on a fiscalized
// order, expressed as a return the caller wants created, approved and completed in one shot.
type AutoCompleteRequest struct {
	OrderID     uuid.UUID
	OutletID    uuid.UUID
	Reason      string
	ReasonCode  string
	Lines       []LineInput
	RequestedBy uuid.UUID
	// Source is stamped into the return's metadata (e.g. "edit_sale") so pos-ui can badge it
	// distinctly from a customer-initiated return in the Returns list.
	Source string
}

// refundChannelPtr converts a refund_channel string to a *posreturn.RefundChannel for the
// Nillable setter. Returns nil for empty/invalid input so an unset channel stays NULL. "loyalty" is
// not accepted here: only CompleteReturn sets it, for a return wholly paid with points.
func refundChannelPtr(s string) *posreturn.RefundChannel {
	switch posreturn.RefundChannel(s) {
	case posreturn.RefundChannelCash, posreturn.RefundChannelMpesa,
		posreturn.RefundChannelBank, posreturn.RefundChannelCheque,
		posreturn.RefundChannelStoreCredit, posreturn.RefundChannelOffsetInvoice,
		posreturn.RefundChannelMtnMomoManual, posreturn.RefundChannelAirtelMoneyManual,
		posreturn.RefundChannelOtherManual, posreturn.RefundChannelCardManual,
		posreturn.RefundChannelMpesaManual, posreturn.RefundChannelRoomFolio:
		rc := posreturn.RefundChannel(s)
		return &rc
	}
	return nil
}

// reasonCodePtr converts a reason_code string to a *posreturn.ReasonCode for SetNillableReasonCode.
// Returns nil if the string is empty or not a valid enum value.
func reasonCodePtr(s string) *posreturn.ReasonCode {
	switch posreturn.ReasonCode(s) {
	case posreturn.ReasonCodeChangedMind, posreturn.ReasonCodeDefective,
		posreturn.ReasonCodeDamaged, posreturn.ReasonCodeWrongItem,
		posreturn.ReasonCodeExpired, posreturn.ReasonCodeOther:
		rc := posreturn.ReasonCode(s)
		return &rc
	}
	return nil
}

// cloneReturnMetadata returns a shallow copy of a return's metadata map so callers can add keys
// without mutating the loaded entity's map in place.
func cloneReturnMetadata(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src)+2)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

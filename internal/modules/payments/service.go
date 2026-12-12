// Package payments provides the payment service layer for POS operations.
package payments

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entcommissionrule "github.com/bengobox/pos-service/internal/ent/commissionrule"
	outletsettingpredicate "github.com/bengobox/pos-service/internal/ent/outletsetting"
	entcatalogoverride "github.com/bengobox/pos-service/internal/ent/poscatalogoverride"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posorderline"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	staffmemberent "github.com/bengobox/pos-service/internal/ent/staffmember"
	"github.com/bengobox/pos-service/internal/ent/tender"
	entuser "github.com/bengobox/pos-service/internal/ent/user"
	"github.com/bengobox/pos-service/internal/modules/customers"
	"github.com/bengobox/pos-service/internal/modules/inventory"
	"github.com/bengobox/pos-service/internal/modules/notifications"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/printing"
	"github.com/bengobox/pos-service/internal/modules/saletax"
	"github.com/bengobox/pos-service/internal/modules/staffcredit"
	"github.com/bengobox/pos-service/internal/modules/tableseat"
	"github.com/bengobox/pos-service/internal/modules/treasury"
	"github.com/bengobox/pos-service/internal/payref"
	"github.com/bengobox/pos-service/internal/platform/events"
)

// Shared "Walk-in" customer used to attribute transactions that need a customer but have none
// (e.g. an on-account sale rung up without selecting a customer). marketflow CRM is the source of
// truth; the contact is upserted there and treasury keys the AR balance on this identifier.
const (
	walkInPhone = "+000000000000"
	walkInName  = "Walk-in Customer"
)

// PaymentStatus defines valid payment states.
const (
	StatusPending   = "pending"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusRefunded  = "refunded"
)

// canonicalTenderMethod folds legacy/alias tender strings onto their canonical method so
// payment_data.method (which every method filter/breakdown reads) is always one of the
// advertised payment choices. The only rewrite today: the bare "manual" that older tills and
// queued offline payments send for the "M-Pesa Code" tender becomes "mpesa_manual" — reports
// used to surface those KES as an unexplained "manual (unspecified)" bucket even though the
// cashier explicitly picked M-Pesa Code (urban-loft 12 Jul audit: 84,250 of 112,180 affected).
func canonicalTenderMethod(method string) string {
	m := strings.ToLower(strings.TrimSpace(method))
	if m == "manual" {
		return "mpesa_manual"
	}
	return m
}

// isCashMethod returns true for tender types that settle immediately without a treasury gateway
// round-trip: cash, manual M-Pesa code entry (mpesa_manual, legacy "manual"), and external
// card-terminal/PDQ swipes (the standalone machine has already approved the card, so there is no
// online gateway step). A room charge is not one of them: it takes no money at the till (see
// recordRoomCharge), so it never gets a cash intent.
func isCashMethod(method string) bool {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "cash", "manual", "mpesa_manual", "card_manual", "pdq", "card_terminal",
		TenderMTNMoMoManual, TenderAirtelMoneyManual, TenderOtherManual:
		return true
	default:
		return false
	}
}

// treasuryMethodForImmediate maps an immediate-settle POS tender onto the payment_method treasury
// records. Cash is recorded as "cash"; external card-terminal swipes as "card_manual";
// a sighted M-Pesa Paybill/Till code as "mpesa_manual" (treasury settles it immediately but keeps
// it distinct from both "cash" and gateway "mpesa" so money-by-method reconciliation works —
// before 2026-07-13 these were lumped into "cash").
func treasuryMethodForImmediate(method string) string {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "card_manual", "pdq", "card_terminal":
		return "card_manual"
	case "manual", "mpesa_manual":
		return "mpesa_manual"
	case TenderMTNMoMoManual, TenderAirtelMoneyManual, TenderOtherManual:
		// Treasury knows these codes and settles them immediately as themselves.
		return strings.ToLower(strings.TrimSpace(method))
	default:
		return "cash"
	}
}

// TenderOnAccount is the credit-sale ("sell on account") tender: no money is taken at the till;
// the amount is posted to the customer's AR balance in treasury instead.
const TenderOnAccount = "on_account"

// TenderCustomerCredit draws down a customer's EXISTING stored credit (a negative treasury AR
// balance) against this sale — the inverse-direction sibling of TenderOnAccount, which only ever
// CREATES a debt. Settles immediately like cash (no deferred settlement), usable on any sale type
// alongside other tenders in a split payment, not only on a fully-credit sale.
const TenderCustomerCredit = "customer_credit"

// TenderExchangeCredit pays (part of) an exchange's replacement order with the value of the goods
// returned (returns.fulfilExchange). No money moves: the replacement is a sale at full price, so
// KRA sees the returned goods refunded and the replacement sold, and treasury books this tender
// against exchange clearing, which the return credited.
const TenderExchangeCredit = "exchange_credit"

// TenderComplimentary is the "no-charge" tender: no money is taken and no debt is created —
// the bill is closed as a complimentary/goodwill gesture (staff meals, director's order,
// goodwill for a visiting team). Requires a mandatory reason and manager approval, enforced by
// the HTTP handler layer (see handlers/payments.go CreatePaymentIntent). Inventory still
// deducts (BOM backflush is price-agnostic); treasury posts the retail value to a
// Complimentary & Goodwill Expense account instead of Cash, so the cost stays visible on the P&L.
const TenderComplimentary = "complimentary"

// TenderRoomCharge charges the sale to a guest's room (S2-20, owner decision 2026-11-12). Like
// TenderOnAccount it takes no money at the till: the server posts the folio line and the
// completed payment in one transaction (recordRoomCharge), pos.sale.finalized carries
// selling_scheme room_charge, and treasury books Dr guest receivable / Cr revenue. The folio
// payment at checkout clears the receivable.
const TenderRoomCharge = "room_charge"

// RecordPaymentRequest holds input for recording a POS payment.
type RecordPaymentRequest struct {
	TenantID     uuid.UUID
	TenantSlug   string
	OrderID      uuid.UUID
	TenderID     uuid.UUID
	TenderMethod string // cash | card | mpesa | manual | room_charge | etc.
	Amount       float64
	// AmountTendered is the raw cash physically handed over by the customer, when it exceeds
	// Amount (the amount actually applied to the sale — always capped to the outstanding
	// balance, see the clamp below). Optional; only meaningful for a cash-family tender, and
	// only stored (as PaymentData "amount_tendered"/"change_due") when it genuinely exceeds
	// Amount, so a cashier's or client's stale/short value never fabricates a change line.
	// Zero (the default for every non-cash tender and every pre-existing caller) changes
	// nothing — Amount alone is recorded exactly as before this field existed.
	AmountTendered float64
	Currency       string
	Reference      string // external reference (optional; set by treasury callback for digital)
	ExternalRef    string // cashier-entered ref for manual/paybill payments (stored on local payment)
	IntentID       string // treasury payment_intent_id (set for digital payments)
	PublicBaseURL  string // used to construct initiateUrl for digital payments
	// Credit-sale (on_account) extras from the credit-sale details modal: an explicit due
	// date (wins over the customer's treasury credit period, which wins over +30 days) and
	// free-text notes stamped into order metadata.
	PaymentDueDate *time.Time
	CreditNotes    string
	// Complimentary (no-charge) extras — enforced (reason required, approval verified) by the
	// HTTP handler layer before RecordPaymentRequest is built; ApprovedByUserID is the manager
	// who authorized it (via PIN/card step-up or a one-time approval code).
	ComplimentaryReason string
	ApprovedByUserID    *uuid.UUID
	// ApplyStoreCredit, when true on a credit-sale (on_account) tender, nets the customer's
	// EXISTING store credit (money the business already owed them) into the fresh debt this
	// sale creates — e.g. owed 5,000 + a 10,000 credit sale nets to only 5,000 owed, not
	// 15,000. Best-effort: a netting failure never fails the (already-recorded) sale, it just
	// leaves the debt un-netted for a later manual reconcile.
	ApplyStoreCredit bool
	// PaymentLabel names how the customer paid for the "other_manual" tender (for example
	// "Equity cheque"). Stored in payment_data and sent to treasury in the intent metadata.
	PaymentLabel string
	// RoomID is the occupied room a room_charge tender charges; required for that tender only.
	RoomID uuid.UUID
	// RoomChargeKey is the client's idempotency key for one room charge (pos-ui sends one per
	// Charge to Room confirmation). A retry with the same key returns the first result; without a
	// key the server matches the order, room and amount (see findRoomCharge).
	RoomChargeKey string
}

// CreateIntentResult is returned to the caller when a digital payment intent is created.
type CreateIntentResult struct {
	PaymentIntentID string
	InitiateURL     string // proxy URL that treasury-ui calls when user selects gateway
	IsCash          bool   // true → payment is already settled, no further modal needed
}

// Service provides payment business logic.
type Service struct {
	// settleRoutedOverride replaces SettleCreditPayment in SettleRoutedC2BPayment; tests only
	// (SQLite has no SELECT ... FOR UPDATE). Nil in production.
	settleRoutedOverride func(ctx context.Context, req SettleCreditRequest) (*SettleCreditResult, error)
	client               *ent.Client
	orderSvc             *orders.Service
	treasuryClient       *treasury.Client
	inventoryClient      *inventory.Client
	publisher            *events.Publisher
	customers            *customers.Resolver
	staffCredit          *staffcredit.Service
	log                  *zap.Logger
	defaultCurrency      string
	// printQueue enqueues the final customer receipt for the on-site Local Print Agent.
	printQueue *printing.Queue
	// receiptLink builds the order's public receipt link for the sale event (nil: no link).
	receiptLink func(*ent.POSOrder) string
	// notifHub pushes the KRA eTIMS fiscal block to the selling cashier's terminal the instant
	// a sale is signed — so the receipt's TIMS details appear via WS PUSH instead of the terminal
	// polling the receipt endpoint for ~30-50s waiting for the async fiscalisation to land.
	notifHub *notifications.Hub
}

// NewService creates a new payment service.
func NewService(client *ent.Client, orderSvc *orders.Service, defaultCurrency string, log *zap.Logger) *Service {
	if defaultCurrency == "" {
		defaultCurrency = "KES"
	}
	return &Service{
		client:          client,
		orderSvc:        orderSvc,
		log:             log.Named("payments.service"),
		defaultCurrency: defaultCurrency,
	}
}

// SetNotifHub injects the notification WebSocket hub used to PUSH the eTIMS fiscal block to the
// selling cashier's terminal the instant a sale is signed (replaces the terminal's receipt poll).
func (s *Service) SetNotifHub(h *notifications.Hub) {
	s.notifHub = h
}

// pushEtimsFiscalized pushes the order's KRA eTIMS fiscal identity to the selling cashier's
// terminal over the notification WebSocket, so the open receipt merges the "KRA TIMS Details"
// block immediately instead of polling the receipt endpoint. Best-effort + idempotent: a no-op
// when the hub is unset, the order carries no cashier, or the sale isn't fiscalised yet; the
// terminal keeps a short fallback poll for the case where its socket is momentarily down. Called
// from BOTH sign paths — the synchronous checkout sign (signEtimsSync) and the async
// treasury.etims.invoice_transmitted subscriber — so whichever lands first delivers the block.
func (s *Service) pushEtimsFiscalized(order *ent.POSOrder) {
	if s.notifHub == nil || order == nil || order.UserID == uuid.Nil {
		return
	}
	inv := derefStr(order.EtimsInvoiceNumber)
	cu := derefStr(order.EtimsCuInvNo)
	if inv == "" && cu == "" {
		return // nothing fiscalised yet — no block to push
	}
	s.notifHub.BroadcastToUser(order.TenantID, order.UserID, notifications.Message{
		Type: "etims_fiscalized",
		Payload: map[string]any{
			"order_id":       order.ID.String(),
			"order_number":   order.OrderNumber,
			"invoice_number": inv,
			"cu_invoice_no":  cu,
			"scu_id":         derefStr(order.EtimsScuID),
			"rcpt_sign":      derefStr(order.EtimsRcptSign),
			"qr_code_url":    derefStr(order.EtimsQrCodeURL),
			"kra_pin":        derefStr(order.EtimsKraPin),
		},
	})
}

// derefStr safely dereferences an optional string field.
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SetTreasuryClient injects the treasury S2S client after construction (avoids circular init).
func (s *Service) SetTreasuryClient(c *treasury.Client) {
	s.treasuryClient = c
}

// SetInventoryClient injects the inventory S2S client for consumption backflush.
func (s *Service) SetInventoryClient(c *inventory.Client) {
	s.inventoryClient = c
}

// SetPublisher injects the event publisher for pos.sale.finalized and related events.
func (s *Service) SetPublisher(p *events.Publisher) {
	s.publisher = p
}

// SetStaffCredit injects the staff fund-from-salary provisioner so a staff credit sale routes the
// debt to ERP payroll instead of customer AR. Optional; nil = staff credit sales fall back to AR.
func (s *Service) SetStaffCredit(sc *staffcredit.Service) {
	s.staffCredit = sc
}

// SetCustomerResolver injects the CRM customer resolver, used to link a credit customer (or the
// shared "Walk-in" customer) to a CRM contact when no loyalty account carries the link yet.
func (s *Service) SetCustomerResolver(r *customers.Resolver) {
	s.customers = r
}

// SetPrintQueue wires the background print-job queue (final receipt on full payment).
func (s *Service) SetPrintQueue(q *printing.Queue) {
	s.printQueue = q
}

// SetReceiptLink wires the public receipt link builder (orders.Service.ReceiptLink). The
// automatic receipt email after a sale needs it for its "Download receipt" button.
func (s *Service) SetReceiptLink(f func(*ent.POSOrder) string) {
	s.receiptLink = f
}

// CreatePaymentIntent creates a treasury payment intent and returns the intent ID + initiateUrl.
//
// Cash/manual: creates a "cash" intent → treasury settles it immediately → records the local
// payment as completed and returns IsCash=true. Room charge: no intent; the folio line and the
// payment are written together and the order completes (recordRoomCharge), IsCash=true.
//
// Digital (card, mpesa, etc.): creates a "pending" intent → returns intent ID + initiateUrl for
// the pos-ui to open TreasuryPaymentModal. The local payment is recorded as pending and will be
// completed by the treasury.payment.success NATS subscriber.
func (s *Service) CreatePaymentIntent(ctx context.Context, req RecordPaymentRequest) (*CreateIntentResult, error) {
	// Canonicalize the tender before anything reads it: payment_data.method must always be one of
	// the advertised payment choices (legacy "manual" → "mpesa_manual"), for both online captures
	// and queued offline replays from older tills.
	req.TenderMethod = canonicalTenderMethod(req.TenderMethod)
	roomCharge := req.TenderMethod == TenderRoomCharge
	// A room charge never calls treasury from here (its GL comes from pos.sale.finalized).
	if s.treasuryClient == nil && !roomCharge {
		return nil, fmt.Errorf("payments: treasury client not configured")
	}
	if err := normalizeManualTender(&req); err != nil {
		return nil, err
	}

	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(req.OrderID), posorder.TenantID(req.TenantID)).
		WithPayments().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments: order not found: %w", err)
	}

	// A retried room charge (double tap, a lost response) finds the folio line it wrote and
	// answers as the first call did, even though the first call already completed the order. The
	// match is on the request, so a second room charge on the same order still posts.
	if roomCharge {
		prior, perr := findRoomCharge(ctx, s.client.RoomFolioItem, req)
		if perr == nil && prior == nil && req.RoomChargeKey == "" && order.Status == orders.StatusCompleted {
			// A keyless retry whose first call clamped the amount to the balance: the order is
			// settled, so a room charge already on this room for it is that first call.
			loose := req
			loose.Amount = 0
			prior, perr = findRoomCharge(ctx, s.client.RoomFolioItem, loose)
		}
		if perr != nil {
			return nil, fmt.Errorf("payments: check room charge: %w", perr)
		}
		if prior != nil {
			s.completeOrderIfFullyPaid(ctx, order)
			return &CreateIntentResult{IsCash: true}, nil
		}
	}

	if order.Status == orders.StatusCancelled || order.Status == orders.StatusVoided {
		return nil, fmt.Errorf("payments: cannot pay %s order", order.Status)
	}
	// Settle gate: a completed/refunded order is already finalized (GL posted, stock
	// deducted, receipt issued) — recording another payment against it would double-post
	// the sale downstream.
	if order.Status == orders.StatusCompleted || order.Status == orders.StatusRefunded {
		return nil, fmt.Errorf("payments: order %s is already settled and cannot be paid again", order.OrderNumber)
	}

	// Never trust the client amount: settling a bill from a list (e.g. "Settle Bill" in
	// My Bills, or a resumed back-office sale) can pass amount=0 — or a STALE total when
	// the client's in-memory order diverged from the server (2026-07-14: a resumed sale
	// charged the pre-discount 10,180 against a 9,180 order). Derive the charge from the
	// order's outstanding balance when missing, and cap it there so a sale can never
	// collect more than the order is worth.
	outstanding := s.outstandingBalance(ctx, order)
	if outstanding <= 0 {
		return nil, fmt.Errorf("payments: order has no outstanding balance to charge")
	}
	if req.Amount <= 0 {
		req.Amount = outstanding
	}
	if req.Amount > outstanding+0.01 {
		s.log.Warn("payment amount exceeds outstanding balance — clamping to outstanding",
			zap.String("order_id", order.ID.String()),
			zap.Float64("requested", req.Amount),
			zap.Float64("outstanding", outstanding))
		req.Amount = outstanding
	}

	currency := req.Currency
	if currency == "" {
		currency = s.defaultCurrency
	}

	// Credit sale (sell on account): no payment is taken now. Post the amount to the customer's AR
	// balance in treasury (which enforces the credit limit), then settle the order on account.
	if strings.EqualFold(req.TenderMethod, TenderOnAccount) {
		return s.recordCreditSale(ctx, order, req, currency)
	}

	// Room charge: the folio line and the completed payment are written in one transaction and
	// the order completes; the guest pays the folio at checkout.
	if roomCharge {
		return s.recordRoomCharge(ctx, order, req, currency)
	}

	// Complimentary (no-charge): close the bill without collecting cash or creating a debt.
	// Reason + manager approval are already enforced by the HTTP handler before this is called.
	if strings.EqualFold(req.TenderMethod, TenderComplimentary) {
		return s.recordComplimentarySale(ctx, order, req, currency)
	}

	// Apply existing stored credit: settle (part of) the sale from the customer's treasury credit
	// balance instead of collecting cash. Treasury enforces the available-credit cap.
	if strings.EqualFold(req.TenderMethod, TenderCustomerCredit) {
		return s.applyCustomerCreditTender(ctx, order, req, currency)
	}

	cash := isCashMethod(req.TenderMethod)

	paymentMethod := "pending"
	if cash {
		paymentMethod = treasuryMethodForImmediate(req.TenderMethod)
	}

	intentReq := treasury.CreateIntentRequest{
		SourceService: "pos",
		ReferenceID:   payref.Build("POS", req.TenantSlug, req.TenantID, req.OrderID),
		ReferenceType: "pos_order",
		Amount:        req.Amount,
		Currency:      currency,
		PaymentMethod: paymentMethod,
		Description:   fmt.Sprintf("POS order %s", order.OrderNumber),
		OutletID:      order.OutletID.String(),
		// entity_id lets consumers recover the order UUID now that reference_id is a prefixed,
		// service-identifiable string rather than the bare order UUID.
		Metadata: map[string]any{"service": "pos", "entity_id": req.OrderID.String()},
	}
	// Customer snapshot (loyalty lookup or manual entry at checkout) — treasury-ui's Transactions
	// page reads metadata["customer_name"] for the Customer column (REQ-005; previously this was
	// always blank for every POS-sourced transaction, cash or digital, since neither dedicated
	// CreateIntentRequest.CustomerName/CustomerPhone field was ever populated here). Written into
	// Metadata directly rather than the dedicated CustomerPhone field: that field serializes as
	// "customer_phone" but treasury-api's server-side DTO expects "phone_number" — a mismatch that
	// would silently drop it, whereas Metadata passes through verbatim (see "external_ref" below).
	if order.CustomerName != nil && *order.CustomerName != "" {
		intentReq.Metadata["customer_name"] = *order.CustomerName
	}
	if order.CustomerPhone != nil && *order.CustomerPhone != "" {
		intentReq.Metadata["customer_phone"] = *order.CustomerPhone
	}
	// Carry the cashier-entered external reference (card terminal approval code / M-Pesa code) so
	// treasury records it on the immediate-settle PaymentTransaction instead of a synthetic ref.
	if cash && req.ExternalRef != "" {
		intentReq.Metadata["external_ref"] = req.ExternalRef
	}
	if cash && req.PaymentLabel != "" {
		intentReq.Metadata["payment_label"] = req.PaymentLabel
	}

	if !cash {
		// The intent is created before the local row, so the row's id is chosen up front.
		paymentID := uuid.New()
		intentReq.ReferenceID = s.intentReference(ctx, req.TenantSlug, req.TenantID, req.OrderID, paymentID, time.Now())
		intent, err := s.treasuryClient.CreateIntent(ctx, req.TenantSlug, req.OrderID.String(), intentReq)
		if err != nil {
			return nil, fmt.Errorf("payments: create treasury intent: %w", err)
		}

		result := &CreateIntentResult{
			PaymentIntentID: intent.ResolvedID(),
			IsCash:          false,
		}
		// Prefer treasury's returned initiate_url (public, no auth required).
		// Fall back to the pos-api proxy only when treasury doesn't return one.
		if intent.InitiateURL != "" {
			result.InitiateURL = intent.InitiateURL
		} else {
			result.InitiateURL = fmt.Sprintf("%s/api/v1/%s/pos/payments/initiate", req.PublicBaseURL, req.TenantSlug)
		}

		// Record local payment as pending — will be completed by treasury NATS subscriber
		_, err = s.client.POSPayment.Create().
			SetID(paymentID).
			SetOrderID(req.OrderID).
			SetTenderID(req.TenderID).
			SetAmount(req.Amount).
			SetCurrency(currency).
			SetStatus(StatusPending).
			SetPaymentData(map[string]any{"method": req.TenderMethod}).
			SetNillableExternalReference(nilIfEmpty(intent.ResolvedID())).
			Save(ctx)
		if err != nil {
			// Must NOT swallow this: without the local pending POSPayment row, treasury's
			// payment.succeeded callback can't match the intent back to an order (it looks the order up
			// by this row's external_reference), leaving the order stuck unpaid. Fail loudly so the
			// caller can retry — each retry creates a fresh intent, and the unconfirmed one expires.
			return nil, fmt.Errorf("payments: record pending payment: %w", err)
		}
		return result, nil
	}

	// Cash / manual: record as completed immediately WITHOUT waiting on treasury's CreateIntent
	// round-trip first — the money is already in the till, and treasury doesn't need to know about
	// it before the cashier's screen shows "paid" (unlike digital tenders, nothing here needs an
	// initiate_url back). The intent is created in the background by dispatchTreasuryIntent below,
	// once the payment/order rows are already committed; TreasuryIntentReconciler retries it if the
	// goroutine itself is ever lost (process restart/panic). Safe because treasury's CreateIntent
	// dedups on intentReq.ReferenceID, which is deterministic (payref.Build) regardless of when it's
	// called.
	// For manual payments use the cashier-entered ref; otherwise leave it unset — it's backfilled
	// with the treasury intent id once that call completes.
	cashRef := req.ExternalRef
	// Treasury knows codes used outside POS (an invoice, an ordering order). Asked before the
	// transaction opens so no row or advisory lock is held across the network call.
	if isCodeCheckedManualTender(req.TenderMethod) && cashRef != "" && s.treasuryCodeUsed(ctx, req.TenantSlug, req.TenderMethod, cashRef) {
		return nil, manualCodeUsedErr(req.TenderMethod, cashRef)
	}
	// Lock the order row for a fresh outstanding-balance check + payment insert: two concurrent
	// cash submissions for the same order (double-tap "Pay", or two tenders racing in a fast
	// split-payment flow) previously both used the outstanding balance computed once at the top
	// of this function and both created a completed payment against it — overpaying the order
	// (both rows land, sum exceeds the total) and potentially double-firing completeOrderIfFullyPaid's
	// one-time side effects. ForUpdate() blocks a second racing request until the first commits,
	// so its re-check below sees the first payment already landed and clamps/rejects accordingly.
	completedReturns, _ := s.completedReturnsTotal(ctx, order.ID)
	tx, txErr := s.client.Tx(ctx)
	if txErr != nil {
		return nil, fmt.Errorf("payments: start transaction: %w", txErr)
	}
	if err = lockOrderRow(ctx, tx, req.TenantID, order.ID); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: lock order: %w", err)
	}
	completedRows, err := tx.POSPayment.Query().
		Where(pospayment.OrderID(order.ID), pospayment.Status(StatusCompleted)).
		All(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: re-check outstanding: %w", err)
	}
	var collected float64
	for _, p := range completedRows {
		method, _ := p.PaymentData["method"].(string)
		if !strings.EqualFold(method, TenderOnAccount) {
			collected += p.Amount
		}
	}
	freshOutstanding := order.TotalAmount - collected - completedReturns - onlinePrepaidCredit(order)
	if freshOutstanding < 0 {
		freshOutstanding = 0
	}
	if freshOutstanding <= 0 {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: order %s is already fully paid", order.OrderNumber)
	}
	if req.Amount > freshOutstanding+0.01 {
		req.Amount = freshOutstanding
	}

	// M-Pesa "Code" entry is trust-based (the cashier sights the SMS, nothing here calls Safaricom
	// to verify it) — with no check, the SAME code could be typed against a SECOND, unrelated sale
	// and settle it too, since nothing else ties a manual code to the one real payment it came
	// from. Reject a code that's already settled another completed payment for this tenant.
	// MTN MoMo and Airtel Money codes get the same check, each scoped to its own method.
	if isCodeCheckedManualTender(req.TenderMethod) && cashRef != "" {
		// Serialise every payment carrying this code in this tenant until this one commits, so a
		// second till cannot pass the check below before this row lands.
		if lerr := lockManualCode(ctx, tx, req.TenantID, order.ID, cashRef); lerr != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("payments: lock %s code: %w", manualTenderName(req.TenderMethod), lerr)
		}
		reused, rerr := ManualCodeUsed(ctx, tx.Client(), req.TenantID, req.TenderMethod, cashRef)
		if rerr != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("payments: check %s code reuse: %w", manualTenderName(req.TenderMethod), rerr)
		}
		if reused {
			_ = tx.Rollback()
			return nil, manualCodeUsedErr(req.TenderMethod, cashRef)
		}
	}

	payment, err := tx.POSPayment.Create().
		SetOrderID(req.OrderID).
		SetTenderID(req.TenderID).
		SetAmount(req.Amount).
		SetCurrency(currency).
		SetStatus(StatusCompleted).
		SetPaymentData(withIntentPendingMark(withPaymentLabel(cashPaymentData(req.TenderMethod, req.Amount, req.AmountTendered), req.PaymentLabel), cashRef)).
		SetNillableExternalReference(nilIfEmpty(cashRef)).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: record cash payment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("payments: commit cash payment: %w", err)
	}

	s.completeOrderIfFullyPaid(ctx, order)
	// Off the request path: create the treasury intent now that the till already shows "paid".
	intentReq.ReferenceID = s.intentReference(ctx, req.TenantSlug, req.TenantID, req.OrderID, payment.ID, payment.OccurredAt)
	s.dispatchTreasuryIntent(payment.ID, req.TenantSlug, req.OrderID, intentReq)
	return &CreateIntentResult{IsCash: true}, nil
}

// cashPaymentData builds the PaymentData JSON for a completed cash-family payment. Amount is
// what was actually applied to the sale (always capped to the outstanding balance — see the
// clamps above CreatePaymentIntent's cash branch), so any genuine surplus the customer handed
// over only survives in PaymentData's "amount_tendered"/"change_due" keys — the same pattern
// already used for "payer_name"/"external_ref" (see receipt.go's payerNameFromPayment) rather
// than a new schema column. Keys are omitted entirely (not zero-written) when tendered doesn't
// exceed amount, so an exact-cash sale or a non-cash tender stores byte-for-byte what it always
// did: {"method": "..."}.
func cashPaymentData(method string, amount, tendered float64) map[string]any {
	data := map[string]any{"method": method}
	if tendered > amount+0.005 {
		data["amount_tendered"] = tendered
		data["change_due"] = tendered - amount
	}
	return data
}

// withPaymentLabel adds the "other_manual" label to payment data when there is one.
// intentPendingKey marks, in payment_data, a payment that carries a cashier-entered reference
// (an M-Pesa, MTN or Airtel transaction ID, a card approval code) and whose treasury intent has
// not been confirmed yet. Payments without a reference are found by their empty
// external_reference instead; these need the mark because the reference is never empty.
const intentPendingKey = "treasury_intent_pending"

// withIntentPendingMark sets the mark when the payment is saved with a reference, in the same
// write, so a lost dispatch goroutine still leaves the row for the reconciler.
func withIntentPendingMark(data map[string]any, ref string) map[string]any {
	if ref != "" {
		data[intentPendingKey] = true
	}
	return data
}

func withPaymentLabel(data map[string]any, label string) map[string]any {
	if label != "" {
		data["payment_label"] = label
	}
	return data
}

// isMpesaManualCodeReused reports whether an M-Pesa confirmation code has already settled a
// completed M-Pesa Code payment for this tenant.
func (s *Service) isMpesaManualCodeReused(ctx context.Context, tenantID uuid.UUID, code string) (bool, error) {
	return s.isManualCodeReused(ctx, tenantID, "mpesa_manual", code)
}

// treasuryRefCheckTimeout bounds the treasury reference check. Fixed by the owner's rule: a sale
// never waits on another service for longer than this.
const treasuryRefCheckTimeout = 1500 * time.Millisecond

// treasuryCodeUsed asks treasury whether a manual code already settled a payment outside POS. It
// fails open: no client, no tenant slug, a timeout or any error lets the sale go on with a Warn
// log, because the local check still runs and a sale never stalls on a dependency. Not retried:
// one bounded attempt is the whole budget.
func (s *Service) treasuryCodeUsed(ctx context.Context, tenantSlug, method, code string) bool {
	return TreasuryCodeUsed(ctx, s.treasuryClient, s.log, tenantSlug, method, code)
}

// TreasuryCodeUsed is the till's treasury reference check, shared with the hotel desk. Only the
// M-Pesa, MTN MoMo and Airtel Money codes are asked about; it fails open as treasuryCodeUsed says.
func TreasuryCodeUsed(ctx context.Context, tc *treasury.Client, log *zap.Logger, tenantSlug, method, code string) bool {
	method = canonicalTenderMethod(method)
	if !isCodeCheckedManualTender(method) || strings.TrimSpace(code) == "" {
		return false
	}
	if tc == nil || tenantSlug == "" {
		log.Warn("payments: treasury reference check skipped, failing open",
			zap.Bool("no_client", tc == nil), zap.String("method", method))
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, treasuryRefCheckTimeout)
	defer cancel()
	res, err := tc.CheckPaymentReference(cctx, tenantSlug, code, method)
	if err != nil {
		log.Warn("payments: treasury reference check failed, failing open (code not checked against invoices and orders)",
			zap.String("tenant", tenantSlug), zap.String("method", method), zap.Error(err))
		return false
	}
	if res.Used {
		log.Info("payments: manual code refused, treasury already holds it",
			zap.String("tenant", tenantSlug), zap.String("method", method), zap.String("treasury_message", res.Message))
	}
	return res.Used
}

// isManualCodeReused reports whether a manual tender code has already settled a completed
// payment of the same network for this tenant, at the till or at the hotel desk: the till and the
// desk share ManualCodeUsed, so one code cannot settle a sale and a room folio both. The till's
// own payment path does not use this; it checks inside its transaction under lockManualCode.
func (s *Service) isManualCodeReused(ctx context.Context, tenantID uuid.UUID, method, code string) (bool, error) {
	return ManualCodeUsed(ctx, s.client, tenantID, method, code)
}

// recordCreditSale settles an order "on account" (credit sale). It posts the amount to the
// customer's AR balance in treasury FIRST — treasury enforces the customer credit limit and
// rejects over-limit sales — and only on success records a completed on-account payment and
// completes the order (so goods never leave without the debt being recorded). Requires a customer.
func (s *Service) recordCreditSale(ctx context.Context, order *ent.POSOrder, req RecordPaymentRequest, currency string) (*CreateIntentResult, error) {
	// Staff fund-from-salary: when the order metadata flags a staff-funded credit sale, route the
	// debt to ERP payroll (a StaffPurchaseDeduction) instead of customer AR. Still records the
	// on-account payment + completes the order so goods never leave without the debt recorded.
	if staffID, months, ok := staffCreditFromOrder(order); ok && s.staffCredit != nil && s.staffCredit.Entitled(ctx, req.TenantID) {
		if months < 1 {
			months = 1
		}
		principal := decimal.NewFromFloat(req.Amount)
		install := principal.Div(decimal.NewFromInt(int64(months)))
		orderID := order.ID
		outletID := order.OutletID
		if _, perr := s.staffCredit.Provision(ctx, req.TenantID, staffcredit.ProvisionInput{
			OutletID:          &outletID,
			StaffMemberID:     staffID,
			Origin:            "credit_sale",
			POSOrderID:        &orderID,
			Principal:         principal,
			InstallmentAmount: install,
			InstallmentsTotal: months,
		}); perr != nil {
			s.log.Warn("staff-credit provision failed (credit sale)", zap.Error(perr))
		} else {
			if _, err := s.client.POSPayment.Create().
				SetOrderID(req.OrderID).SetTenderID(req.TenderID).SetAmount(req.Amount).
				SetCurrency(currency).SetStatus(StatusCompleted).
				SetPaymentData(map[string]any{"method": TenderOnAccount, "fund_from_salary": true}).
				SetNillableExternalReference(nilIfEmpty(order.OrderNumber)).
				Save(ctx); err != nil {
				return nil, fmt.Errorf("payments: record staff on-account payment: %w", err)
			}
			s.completeOrderIfFullyPaid(ctx, order)
			return &CreateIntentResult{IsCash: true}, nil
		}
	}

	if s.treasuryClient == nil {
		return nil, fmt.Errorf("payments: treasury client not configured")
	}
	phone := ""
	if order.CustomerPhone != nil {
		phone = *order.CustomerPhone
	}
	name := ""
	if order.CustomerName != nil {
		name = *order.CustomerName
	}
	// A credit sale MUST be booked against a real customer account — never the shared "Walk-in" ghost
	// (it commingles unrelated debts onto one row that can never be collected or reconciled).
	// A STAFF credit sale that falls through to AR (fund-from-salary off or not entitled) has no
	// customer phone — key the treasury debtor on the staff member id so each staff member gets a
	// distinct, reconcilable AR row instead of an empty identifier.
	staffID, _, isStaff := staffCreditFromOrderParty(order)
	if isStaff && strings.TrimSpace(phone) == "" {
		phone = "staff:" + staffID.String()
	}
	// Non-staff: require a PHONE (the AR/CRM key) — a bare or "Walk-in Customer" name can't be
	// collected or netted against returns/payments. The pos-ui blocks this too; this is the
	// server-side backstop for direct API calls.
	if !isStaff {
		trimmedName := strings.TrimSpace(name)
		if strings.TrimSpace(phone) == "" ||
			strings.EqualFold(trimmedName, "walk-in customer") || strings.EqualFold(trimmedName, "walk in customer") {
			return nil, fmt.Errorf("payments: credit sale requires a selected customer with a phone number")
		}
	}
	// Resolve the canonical AR key — the selected customer's marketflow CRM contact (the SAME source
	// the return path uses). Sending both the CRM id and the phone lets treasury net the credit
	// sale, its returns and its opening balance on ONE customer row. Resolve-OR-CREATE (not just
	// resolve): a customer who never separately enrolled in loyalty must still get a real CRM link
	// on their very first credit sale, or this charge lands on a phone-only treasury row that a
	// later CRM-linked flow (opening balance, an invoice) can never be merged with (treasury's own
	// dedup correctly refuses to merge across two distinct crm_contact_id values). "staff:"-keyed
	// fallback debtors (fund-from-salary off/not entitled) have no real phone — never mistake that
	// synthetic key for one to upsert into the CRM.
	crmContactID := ""
	if isStaff {
		crmContactID = s.ResolveCrmContactID(ctx, req.TenantID, phone)
	} else {
		crmContactID = s.ResolveOrCreateCrmContactID(ctx, req.TenantID, phone, name)
	}

	creditResp, err := s.treasuryClient.RecordCreditSale(ctx, req.TenantSlug, treasury.CreditSaleRequest{
		CrmContactID:       crmContactID,
		CustomerIdentifier: phone,
		CustomerName:       name,
		POSOrderID:         order.ID.String(),
		OutletID:           order.OutletID.String(),
		Reference:          order.OrderNumber,
		Amount:             req.Amount,
		Currency:           currency,
		UserID:             order.UserID.String(),
		// order.Status is read BEFORE this call completes the order. Not yet completed → this call
		// is part of finalizing the sale, so pos.sale.finalized (selling_scheme=credit/mixed) will
		// post Dr AR/Cr Revenue itself once completeOrderIfFullyPaid runs below — skip the legacy
		// reclass to avoid double-posting AR. Already completed (a prior cash sale now having its
		// remainder put on account) → no new sale.finalized fires, so the reclass IS the only AR
		// posting for this amount — keep it.
		SkipARReclass: order.Status != orders.StatusCompleted,
	})
	if err != nil {
		return nil, fmt.Errorf("payments: credit sale rejected: %w", err)
	}

	// Mark the order as an on-account sale and stamp when the credit falls due, so the
	// All-Sales "Overdue" filter/badge can surface late credit sales. Precedence: the
	// cashier's explicit due date (credit-sale details modal) → the customer's treasury
	// payment period → a 30-day default (every credit sale MUST fall due eventually).
	// Best-effort: a metadata write failure never fails the sale. Stamped BEFORE the store-credit
	// offset dispatch below so that dispatch's own read-modify-write (which reloads the order to
	// merge onto whatever is latest) always sees this write already committed, never races it.
	meta := order.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	meta["on_account"] = true
	switch {
	case req.PaymentDueDate != nil:
		meta["payment_due_date"] = req.PaymentDueDate.Format(time.RFC3339)
	case creditResp != nil && creditResp.CreditPeriodDays != nil && *creditResp.CreditPeriodDays > 0:
		meta["payment_due_date"] = time.Now().AddDate(0, 0, *creditResp.CreditPeriodDays).Format(time.RFC3339)
	default:
		meta["payment_due_date"] = time.Now().AddDate(0, 0, 30).Format(time.RFC3339)
	}
	if req.CreditNotes != "" {
		meta["credit_notes"] = req.CreditNotes
	}
	// Paybill account reference (C12): when the tenant enabled it, the receipt shows the reference
	// and a paybill payment carrying it settles this sale automatically.
	paybillRef, paybillCfg, paybillOn := s.paybillAccountRef(ctx, order)
	if paybillOn {
		meta[PaybillRefMetaKey] = paybillRef
	}
	if merr := s.client.POSOrder.UpdateOneID(order.ID).SetMetadata(meta).Exec(ctx); merr != nil {
		s.log.Warn("payments: failed to stamp on-account metadata", zap.Error(merr))
	}

	// Offset AR workflow: if the business already owes this customer store credit and the
	// cashier opted in, net it into the debt RecordCreditSale just posted — e.g. owed 5,000 +
	// a 10,000 credit sale nets to 5,000 owed, not 15,000. Composes two existing treasury
	// primitives (the debt must exist before it can be netted): RecordCreditSale above posted
	// the FULL amount; ApplyCustomerCreditToDebt nets min(available, amount) back off, reducing
	// both the fresh debt and the store credit in one journal entry (Dr Refunds Payable / Cr AR).
	// Already documented as best-effort — dispatched OFF the request path (same detached-context/
	// panic-recovery idiom as dispatchPostFinalize) so a slow/unreachable treasury never delays
	// the cashier's Confirm; store_credit_applied is stamped onto the order's metadata from
	// inside the dispatch, only once the offset actually succeeds, so it never claims a netting
	// that didn't happen.
	if req.ApplyStoreCredit {
		available, _ := strconv.ParseFloat(creditResp.StoreCreditBalance, 64)
		offset := math.Min(available, req.Amount)
		if offset > 0.005 {
			// identifierFallback mirrors creditSettlementKey (credit_settlement.go): only send the
			// phone alongside a resolved crm_contact_id, never when key already IS the phone/staff
			// fallback — a customer's first credit sale can post phone-only before a CRM contact
			// gets linked later, so a crm-only lookup here can miss that same balance row exactly
			// like the settle-credit path did (boi-enterprises, KELVIN PORT, 2026-09-14).
			key := crmContactID
			identifierFallback := phone
			if key == "" {
				key = phone
				identifierFallback = ""
			}
			s.dispatchStoreCreditOffset(order.ID, req.TenantSlug, key, identifierFallback, offset, order.OrderNumber, order.UserID)
		}
	}

	if _, err := s.client.POSPayment.Create().
		SetOrderID(req.OrderID).
		SetTenderID(req.TenderID).
		SetAmount(req.Amount).
		SetCurrency(currency).
		SetStatus(StatusCompleted).
		SetPaymentData(map[string]any{"method": TenderOnAccount}).
		SetNillableExternalReference(nilIfEmpty(order.OrderNumber)).
		Save(ctx); err != nil {
		return nil, fmt.Errorf("payments: record on-account payment: %w", err)
	}

	s.completeOrderIfFullyPaid(ctx, order)
	if paybillOn {
		s.registerPaybillRoute(req.TenantSlug, order.ID, paybillRef, paybillCfg.Shortcode, "")
	}
	return &CreateIntentResult{IsCash: true}, nil
}

// recordComplimentarySale closes a bill as "complimentary" (no-charge): no money is taken and no
// debt is created — unlike recordCreditSale, this never touches treasury AR/credit-limit checks.
// A reason is mandatory (the HTTP handler already enforces this alongside manager approval; this
// is the defense-in-depth backstop for direct API callers). Records a completed payment for the
// FULL order amount (not zero) so completeOrderIfFullyPaid closes the order normally and the
// pos.sale.finalized event carries a non-zero total_amount — treasury's zero-amount guard would
// otherwise also skip the still-required COGS/inventory-relief posting.
func (s *Service) recordComplimentarySale(ctx context.Context, order *ent.POSOrder, req RecordPaymentRequest, currency string) (*CreateIntentResult, error) {
	if strings.TrimSpace(req.ComplimentaryReason) == "" {
		return nil, fmt.Errorf("payments: complimentary sale requires a reason")
	}
	// A sale already partly charged to a room cannot be closed as complimentary (S2-20 review
	// I-3): the room part sits on the guest receivable and the mixed posting would count it as cash.
	// The check and the payment are written under the same order row lock recordRoomCharge takes
	// (re-review R-3), so a room charge and a complimentary close sent at once from two tills
	// cannot both pass.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments: start transaction: %w", err)
	}
	if err := lockOrderRow(ctx, tx, order.TenantID, order.ID); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: lock order: %w", err)
	}
	if room, rerr := hasCompletedTender(ctx, tx.POSPayment, order.ID, TenderRoomCharge); rerr != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: check room charge: %w", rerr)
	} else if room {
		_ = tx.Rollback()
		return nil, ErrRoomChargeWithComplimentary
	}
	if _, err := tx.POSPayment.Create().
		SetOrderID(req.OrderID).
		SetTenderID(req.TenderID).
		SetAmount(req.Amount).
		SetCurrency(currency).
		SetStatus(StatusCompleted).
		SetPaymentData(map[string]any{"method": TenderComplimentary, "reason": req.ComplimentaryReason}).
		SetNillableExternalReference(nilIfEmpty(order.OrderNumber)).
		Save(ctx); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("payments: record complimentary payment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("payments: commit complimentary payment: %w", err)
	}

	meta := order.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	meta["complimentary"] = true
	meta["complimentary_reason"] = req.ComplimentaryReason
	if req.ApprovedByUserID != nil {
		meta["complimentary_approved_by"] = req.ApprovedByUserID.String()
	}
	if merr := s.client.POSOrder.UpdateOneID(order.ID).SetMetadata(meta).Exec(ctx); merr != nil {
		s.log.Warn("payments: failed to stamp complimentary metadata", zap.Error(merr))
	}

	s.completeOrderIfFullyPaid(ctx, order)
	return &CreateIntentResult{IsCash: true}, nil
}

// ResolveCrmContactID returns the marketflow CRM contact id for a customer phone (via the loyalty
// account), or "" when none is linked. This is the canonical treasury AR key — the same resolution
// the return path uses — so a credit sale, its returns and its opening balance all land on one row.
// Read-only by design (no marketflow round-trip, no side effects) — safe for display/validation
// call sites (receipt rendering, quotation crm-link lookups). For a WRITE path that needs an
// authoritative CRM link even for a customer who never enrolled in loyalty, use
// ResolveOrCreateCrmContactID instead.
func (s *Service) ResolveCrmContactID(ctx context.Context, tenantID uuid.UUID, phone string) string {
	if strings.TrimSpace(phone) == "" {
		return ""
	}
	acc, err := customers.FindAccountIn(ctx, s.client, tenantID, phone)
	if err != nil || acc == nil || acc.CrmContactID == nil {
		return ""
	}
	return acc.CrmContactID.String()
}

// ResolveOrCreateCrmContactID is ResolveCrmContactID's write-path counterpart: when no cached
// LoyaltyAccount link exists (the customer never separately enrolled in the loyalty program — the
// common case for a first-time or infrequent credit customer), it resolves/creates the customer's
// marketflow CRM contact directly via S2S upsert (dedup-safe: marketflow's Contact.Create is now
// atomic against concurrent duplicates) instead of leaving the caller with an empty id.
//
// This closes the actual root cause behind the "split customer" bug (boi-enterprises, 2026-08-11):
// recordCreditSale used to post to treasury with an empty CRM id whenever the customer had no
// LoyaltyAccount, landing on a phone-only CustomerBalance row permanently disconnected from
// whatever CRM contact a LATER flow (opening balance, an invoice, "Add New Client") creates for
// the exact same person — treasury's own dedup then correctly refuses to merge across two
// distinct crm_contact_id values, so the split became permanent. Best-effort: if marketflow is
// unreachable or disabled, degrades to the same phone-only behaviour as before (never fails the
// sale over a CRM sync issue).
func (s *Service) ResolveOrCreateCrmContactID(ctx context.Context, tenantID uuid.UUID, phone, name string) string {
	if crmID := s.ResolveCrmContactID(ctx, tenantID, phone); crmID != "" {
		return crmID
	}
	if strings.TrimSpace(phone) == "" || s.customers == nil {
		return ""
	}
	ident, err := s.customers.Link(ctx, tenantID, phone, "", name)
	if err != nil {
		s.log.Warn("payments: crm refused the credit customer, using phone only", zap.Error(err))
		return ""
	}
	if ident.CrmContactID == nil {
		return ""
	}
	return ident.CrmContactID.String()
}

// staffCreditFromOrderParty extracts the staff BILL-TO party from an order's metadata
// (party_type=staff + staff_member_id), regardless of the fund-from-salary flag. Used to key the
// treasury AR debtor when a staff credit sale falls through to AR.
func staffCreditFromOrderParty(order *ent.POSOrder) (staffID uuid.UUID, fund bool, ok bool) {
	if order == nil || order.Metadata == nil {
		return uuid.Nil, false, false
	}
	sid, _ := order.Metadata["staff_member_id"].(string)
	if sid == "" {
		return uuid.Nil, false, false
	}
	id, err := uuid.Parse(sid)
	if err != nil {
		return uuid.Nil, false, false
	}
	fund, _ = order.Metadata["fund_from_salary"].(bool)
	return id, fund, true
}

// staffCreditFromOrder extracts the staff fund-from-salary intent from an order's metadata
// (fund_from_salary + staff_member_id [+ installment_months]), set by the credit-sale UI.
func staffCreditFromOrder(order *ent.POSOrder) (staffID uuid.UUID, months int, ok bool) {
	id, fund, ok := staffCreditFromOrderParty(order)
	if !ok || !fund {
		return uuid.Nil, 0, false
	}
	switch v := order.Metadata["installment_months"].(type) {
	case float64:
		months = int(v)
	case int:
		months = v
	}
	return id, months, true
}

// ConfirmPaymentByIntentID is called by the treasury.payment.succeeded NATS subscriber.
// It finds the pending local payment for the given treasury intent ID and marks it completed,
// then completes the order if fully paid. settledAmount is the amount treasury ACTUALLY
// captured (0 = unknown): when it differs from the pending row's opening amount, the row is
// corrected so paid_total only ever counts money that was really collected — an intent
// opened for the full total but partially captured must not flip the order to paid.
func (s *Service) ConfirmPaymentByIntentID(ctx context.Context, tenantID uuid.UUID, intentID string, settledAmount float64, payerName, paymentRef string) error {
	// A hotel desk payment (SettleFolio) carries the intent on its folio payment, not on a till
	// payment row.
	folio, ferr := resolveFolioPaymentsByIntent(ctx, s.client, intentID, StatusCompleted, settledAmount)
	if ferr != nil {
		return fmt.Errorf("payments: confirm folio payment: %w", ferr)
	}
	payments, err := s.client.POSPayment.Query().
		Where(pospayment.ExternalReference(intentID)).
		WithOrder().
		All(ctx)
	if err == nil && len(payments) == 0 && folio {
		return nil
	}
	if err != nil || len(payments) == 0 {
		return fmt.Errorf("payments: no pending payment found for intent %s", intentID)
	}

	for _, p := range payments {
		if p.Status == StatusCompleted {
			continue
		}
		upd := s.client.POSPayment.UpdateOne(p).SetStatus(StatusCompleted)
		if settledAmount > 0 && settledAmount != p.Amount {
			s.log.Warn("treasury settled amount differs from pending payment — correcting local row",
				zap.String("payment_id", p.ID.String()),
				zap.Float64("pending_amount", p.Amount),
				zap.Float64("settled_amount", settledAmount))
			upd = upd.SetAmount(settledAmount)
		}
		// Mark the row gateway-settled so it can never be edited/voided at the till —
		// reversing gateway money must go through the refund flow.
		data := p.PaymentData
		if data == nil {
			data = map[string]any{}
		}
		data["settled_via"] = "treasury_gateway"
		// Payer name resolved by the gateway (e.g. Paystack customer) so the receipt can show
		// "Paid by: <name>" for online payments when no customer was keyed in at the till.
		if payerName != "" {
			data["payer_name"] = payerName
		}
		// The reference a person recognises (M-PESA receipt, gateway reference), shown as the
		// payment's Reference No instead of the treasury intent id kept in external_reference.
		if paymentRef != "" {
			data["payment_reference"] = paymentRef
		}
		upd = upd.SetPaymentData(data)
		if _, err := upd.Save(ctx); err != nil {
			return fmt.Errorf("payments: confirm payment %s: %w", p.ID, err)
		}
		if p.Edges.Order != nil {
			s.completeOrderIfFullyPaid(ctx, p.Edges.Order)
		}
	}
	return nil
}

// FailPaymentByIntentID marks a pending payment as failed (called by treasury.payment.failed subscriber).
func (s *Service) FailPaymentByIntentID(ctx context.Context, intentID string) error {
	if _, err := resolveFolioPaymentsByIntent(ctx, s.client, intentID, StatusFailed, 0); err != nil {
		return fmt.Errorf("payments: fail folio payment: %w", err)
	}
	payments, err := s.client.POSPayment.Query().
		Where(pospayment.ExternalReference(intentID)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("payments: query by intent: %w", err)
	}
	for _, p := range payments {
		if p.Status != StatusPending {
			continue
		}
		if _, err := s.client.POSPayment.UpdateOne(p).SetStatus(StatusFailed).Save(ctx); err != nil {
			return fmt.Errorf("payments: fail payment %s: %w", p.ID, err)
		}
	}
	return nil
}

// RecordPayment is the legacy direct-record path (cash tender with no treasury intent).
// Kept for internal use and backward compatibility with existing POS terminal flows.
func (s *Service) RecordPayment(ctx context.Context, req RecordPaymentRequest) (*ent.POSPayment, error) {
	// Same canonicalization as CreatePaymentIntent: payment_data.method must always be one of
	// the advertised payment choices (legacy "manual" → "mpesa_manual").
	req.TenderMethod = canonicalTenderMethod(req.TenderMethod)

	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(req.OrderID), posorder.TenantID(req.TenantID)).
		WithPayments().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments: order not found: %w", err)
	}

	if order.Status == orders.StatusCancelled || order.Status == orders.StatusVoided {
		return nil, fmt.Errorf("payments: cannot pay %s order", order.Status)
	}
	// Same settle gate as CreatePaymentIntent: an already-finalized order must never take
	// another payment, and the charge is derived from / capped at the outstanding balance.
	if order.Status == orders.StatusCompleted || order.Status == orders.StatusRefunded {
		return nil, fmt.Errorf("payments: order %s is already settled and cannot be paid again", order.OrderNumber)
	}

	outstanding := s.outstandingBalance(ctx, order)
	if outstanding <= 0 {
		return nil, fmt.Errorf("payments: order has no outstanding balance to charge")
	}
	if req.Amount <= 0 {
		req.Amount = outstanding
	}
	if req.Amount > outstanding+0.01 {
		s.log.Warn("payment amount exceeds outstanding balance — clamping to outstanding",
			zap.String("order_id", order.ID.String()),
			zap.Float64("requested", req.Amount),
			zap.Float64("outstanding", outstanding))
		req.Amount = outstanding
	}

	currency := req.Currency
	if currency == "" {
		currency = s.defaultCurrency
	}

	payment, err := s.client.POSPayment.Create().
		SetOrderID(req.OrderID).
		SetTenderID(req.TenderID).
		SetAmount(req.Amount).
		SetCurrency(currency).
		SetStatus(StatusCompleted).
		SetNillableExternalReference(nilIfEmpty(req.Reference)).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments: record failed: %w", err)
	}

	s.completeOrderIfFullyPaid(ctx, order)
	return payment, nil
}

// ListOrderPayments returns all payments for an order.
func (s *Service) ListOrderPayments(ctx context.Context, tenantID, orderID uuid.UUID) ([]*ent.POSPayment, error) {
	exists, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Exist(ctx)
	if err != nil || !exists {
		return nil, fmt.Errorf("payments: order not found")
	}

	return s.client.POSPayment.Query().
		Where(pospayment.OrderID(orderID)).
		All(ctx)
}

// outstandingBalance returns the order total minus money actually collected minus settled
// returns (>= 0). Deliberately does NOT go through orders.ComputeSettlement/NonCommittedStatus:
// that status-based zeroing (draft/voided/cancelled → 0) is correct for READ/reporting views,
// where "draft" means a parked, never-committed sale — but WRONG here. outstandingBalance is
// called mid-CHECKOUT (CreatePaymentIntent, both tender branches, and CloseOnAccount), where
// draft/open/pending_payment are the everyday pre-payment states of a real, in-progress sale
// (see completeOrderIfFullyPaid's own status list). Routing through ComputeSettlement zeroed the
// outstanding balance for every brand-new order still in draft status, breaking EVERY tender
// (cash/card/credit) with "order has no outstanding balance to charge" — a live regression,
// fixed same-day it shipped (2026-07-25).
func (s *Service) outstandingBalance(ctx context.Context, order *ent.POSOrder) float64 {
	collected, _, err := s.RecomputePaidTotal(ctx, order.ID)
	if err != nil {
		return order.TotalAmount
	}
	completedReturns, _ := s.completedReturnsTotal(ctx, order.ID)
	remaining := order.TotalAmount - collected - completedReturns - onlinePrepaidCredit(order)
	if remaining > 0 {
		return remaining
	}
	return 0
}

// RecomputePaidTotal recalculates an order's paid_total from its COMPLETED payments and
// persists it on the order. It is the single write path for paid_total — called after every
// payment mutation (record, confirm, void/edit) — so the payment-status filter, the row
// badge, and completeOrderIfFullyPaid all read one consistent value.
//
// paid_total counts only money ACTUALLY COLLECTED: on-account (credit-sale) tender rows are
// excluded — credit is a debt in treasury AR, not cash banked, so a credit sale must read
// due/overdue on every sales surface instead of "paid". The second return value (settled)
// additionally includes on-account rows — it is what order COMPLETION keys on, because a
// credit sale still closes the order (goods leave; stock/GL/AR fire via pos.sale.finalized).
func (s *Service) RecomputePaidTotal(ctx context.Context, orderID uuid.UUID) (collected float64, settled float64, err error) {
	rows, err := s.client.POSPayment.Query().
		Where(pospayment.OrderID(orderID), pospayment.Status(StatusCompleted)).
		All(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("payments: sum completed payments: %w", err)
	}
	for _, p := range rows {
		settled += p.Amount
		method, _ := p.PaymentData["method"].(string)
		if !strings.EqualFold(method, TenderOnAccount) {
			collected += p.Amount
		}
	}
	if err := s.client.POSOrder.UpdateOneID(orderID).SetPaidTotal(collected).Exec(ctx); err != nil {
		return collected, settled, fmt.Errorf("payments: store paid_total: %w", err)
	}
	return collected, settled, nil
}

// RecheckCompletion re-evaluates a single order's payment-completion status through the exact
// same path a normal payment submission uses (RecomputePaidTotal + completeOrderIfFullyPaid —
// which, if satisfied, transitions status, publishes pos.sale.finalized for treasury GL/inventory
// backflush/eTIMS, enqueues the receipt, calculates commissions, and releases the table).
//
// This exists as a manual recovery tool for orders whose totals were corrected out-of-band (e.g. a
// direct DB fix for a stuck order) after the completion check had already failed once against a
// wrong total — normal payment submission never re-checks a $0-outstanding order, so nothing else
// re-triggers this. Reachable two ways: the S2S recheck-completion endpoint (internal ops tool,
// INTERNAL_SERVICE_KEY-gated) for manual data-fix follow-up, and in-process from
// POSOrderHandler.recheckCompletionAfterTotalsChange, called after VoidOrderLine/EditOrderLine
// reduce a still-open order's total — the everyday way this same stuck state arises (a line voided
// or shrunk after a partial payment already closed the gap).
func (s *Service) RecheckCompletion(ctx context.Context, tenantID, orderID uuid.UUID) error {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return fmt.Errorf("payments: order not found: %w", err)
	}
	s.completeOrderIfFullyPaid(ctx, order)
	return nil
}

// completeOrderIfFullyPaid recomputes the order's paid_total and marks the order completed
// when its completed payments cover the total.
//
// NOTE: this used to take an additionalAmount that was ADDED ON TOP of the queried sum —
// but every caller had already persisted the payment row before calling, so the amount was
// double-counted and any partial payment >= half the total wrongly completed the order
// (root cause of "PAID badge with a positive Sell Due" / broken Partial filtering).
func (s *Service) completeOrderIfFullyPaid(ctx context.Context, order *ent.POSOrder) {
	// Completion keys on SETTLED (collected + on-account credit): a credit sale closes the
	// order even though paid_total (collected cash only) stays below the total.
	_, settled, err := s.RecomputePaidTotal(ctx, order.ID)
	if err != nil {
		s.log.Warn("recompute paid_total failed", zap.String("order_id", order.ID.String()), zap.Error(err))
		return
	}

	if settled+0.01 >= order.TotalAmount {
		// Atomically CLAIM the completion transition: the conditional UPDATE flips the order
		// to completed only while it is still in a settleable state, so exactly ONE of any
		// concurrent payment confirmations wins the transition. The in-memory
		// ValidateStatusTransition check this replaces was a TOCTOU race — two near-simultaneous
		// full payments could both pass it and publish pos.sale.finalized twice, double-posting
		// the sale to treasury GL and inventory backflush (same family as the 2026-07-14
		// duplicate-settle incident).
		n, updateErr := s.client.POSOrder.Update().
			Where(
				posorder.ID(order.ID),
				posorder.StatusIn(orders.StatusDraft, orders.StatusOpen, orders.StatusPendingPayment),
			).
			SetStatus(orders.StatusCompleted).
			Save(ctx)
		if updateErr != nil {
			s.log.Warn("failed to complete order after full payment",
				zap.String("order_id", order.ID.String()),
				zap.Error(updateErr))
			return
		}
		if n == 0 {
			// Already completed by another path/event (e.g. a second payment confirmation, or a
			// flow that completed the order directly), or in a state that can't complete: still
			// sweep any open tickets — idempotent, only pending/in_progress/ready tickets are
			// touched — so a settled bill can never leave food sitting on the live KDS board.
			// A services job is the exception: paid up front, it is still in production.
			if !orders.IsServiceJob(string(order.OrderSubtype)) {
				s.orderSvc.AutoClearKDSTicketsForOrder(ctx, order.TenantID, order.ID)
			}
			return
		}
		updated, gerr := s.client.POSOrder.Get(ctx, order.ID)
		if gerr != nil {
			// Publishing must not be skipped once the transition is claimed — fall back to the
			// pre-update snapshot (its totals are what the settlement check validated).
			s.log.Warn("reload completed order failed — publishing from pre-update snapshot",
				zap.String("order_id", order.ID.String()), zap.Error(gerr))
			updated = order
			updated.Status = orders.StatusCompleted
		}
		// Hand the post-settlement fan-out (eTIMS sign + receipt print, event publish, commissions,
		// table release, KDS clear) to a background worker so the cashier's "Confirm" returns the
		// moment the sale is claimed completed — none of this needs to block the response, INCLUDING
		// the KRA eTIMS sign (its sandbox latency was hanging Confirm ~30s). The single-winner UPDATE
		// above already ran, so exactly one dispatch happens per order.
		s.dispatchPostFinalize(updated)
	}
}

// dispatchPostFinalize runs the post-settlement fan-out OFF the payment request path so a cash
// (or async digital) confirmation returns as soon as the sale is claimed completed, instead of
// waiting on the event publish, receipt enqueue, commission calc, table release and KDS sweep.
//
// Safe because the atomic single-winner completion UPDATE in completeOrderIfFullyPaid has already
// committed before this is called: exactly one dispatch happens per order, so nothing here can
// double-post the sale to treasury GL / inventory backflush. Runs on a DETACHED, timeout-bounded
// context (never the request context — that is cancelled the instant the handler responds; see
// feedback_background_notifications_scope) with panic recovery so a fan-out error can never crash
// the process or unwind a settled sale.
// FinalizeExternalOrder runs the post-finalize fan-out (GL posting, inventory stock backflush, and
// eTIMS fiscalisation) for an already-completed order created OUTSIDE the payment-intent flow — the
// layaway completion path, where installments accrued on the plan rather than as POSPayments. It
// reuses the exact same detached, panic-guarded fan-out as a normal sale so a fully-paid layaway is
// synced identically to any other completed sale. Idempotency is the subscribers' responsibility
// (all keyed on order id).
func (s *Service) FinalizeExternalOrder(order *ent.POSOrder) {
	s.dispatchPostFinalize(order)
}

func (s *Service) dispatchPostFinalize(order *ent.POSOrder) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("post-finalize panic recovered",
					zap.String("order_id", order.ID.String()), zap.Any("panic", r))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.runPostFinalize(ctx, order)
	}()
}

// intentReference is the treasury reference for one payment on a POS order. The first payment keeps
// the order reference (single-tender sales and their retries are unchanged); a later tender of a
// split sale gets its own payref.Portion reference. Treasury keeps one intent per reference, so
// before this every split portion after the first was answered with the first portion's intent:
// treasury recorded only part of the money, and a digital portion was handed an intent that had
// already succeeded. A payment is "later" when another pending or completed payment on the order
// occurred before it, which the live path and the reconciler both evaluate the same way.
func (s *Service) intentReference(ctx context.Context, tenantSlug string, tenantID, orderID, paymentID uuid.UUID, at time.Time) string {
	base := payref.Build("POS", tenantSlug, tenantID, orderID)
	earlier, err := s.client.POSPayment.Query().
		Where(
			pospayment.OrderID(orderID),
			pospayment.IDNEQ(paymentID),
			pospayment.StatusIn(StatusPending, StatusCompleted),
			pospayment.OccurredAtLT(at),
		).
		Exist(ctx)
	if err != nil {
		s.log.Warn("payments: split-portion check failed, using the order reference",
			zap.String("order_id", orderID.String()), zap.Error(err))
		return base
	}
	if earlier {
		return payref.Portion(base, paymentID)
	}
	return base
}

// dispatchTreasuryIntent creates the treasury payment intent for a cash/manual tender OFF the
// payment-confirm request path (see the comment in CreatePaymentIntent's cash branch). Follows the
// same detached-context/panic-recovery idiom as dispatchPostFinalize, so a slow or unreachable
// treasury never delays — or crashes — the response the cashier already received.
func (s *Service) dispatchTreasuryIntent(paymentID uuid.UUID, tenantSlug string, orderID uuid.UUID, intentReq treasury.CreateIntentRequest) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("treasury intent dispatch panic recovered",
					zap.String("order_id", orderID.String()), zap.Any("panic", r))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.runTreasuryIntentCreate(ctx, paymentID, tenantSlug, orderID, intentReq)
	}()
}

// dispatchStoreCreditOffset nets a customer's existing store credit into a fresh credit-sale debt
// OFF the payment-confirm request path — see the comment at its call site in recordCreditSale.
// Follows the same detached-context/panic-recovery idiom as dispatchPostFinalize.
//
// identifierFallback mirrors creditSettlementKey's own identifierFallback (credit_settlement.go):
// only meaningful when key is itself a resolved crm_contact_id, never when key already IS the
// phone/"staff:" fallback — see the call site.
func (s *Service) dispatchStoreCreditOffset(orderID uuid.UUID, tenantSlug, key, identifierFallback string, offset float64, reference string, userID uuid.UUID) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("store-credit offset dispatch panic recovered",
					zap.String("order_id", orderID.String()), zap.Any("panic", r))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.runStoreCreditOffset(ctx, orderID, tenantSlug, key, identifierFallback, offset, reference, userID)
	}()
}

// runStoreCreditOffset performs the actual treasury S2S call and, only on success, stamps
// store_credit_applied onto the order's metadata (reloading it fresh first, so this merges onto
// whatever the synchronous on-account stamp already wrote instead of clobbering it). Best-effort,
// matching the original synchronous behavior: never fails an already-recorded sale — failures are
// logged and simply leave the debt un-netted for a later manual reconcile.
func (s *Service) runStoreCreditOffset(ctx context.Context, orderID uuid.UUID, tenantSlug, key, identifierFallback string, offset float64, reference string, userID uuid.UUID) {
	if s.treasuryClient == nil {
		return
	}
	if _, err := s.treasuryClient.ApplyCustomerCreditToDebt(ctx, tenantSlug, key, treasury.ApplyToDebtRequest{
		Amount:             offset,
		Reference:          reference,
		UserID:             userID.String(),
		CustomerIdentifier: identifierFallback,
	}); err != nil {
		s.log.Warn("payments: store-credit offset failed — debt left un-netted",
			zap.Error(err), zap.String("order_id", orderID.String()))
		return
	}
	order, gerr := s.client.POSOrder.Get(ctx, orderID)
	if gerr != nil {
		s.log.Warn("payments: store-credit offset applied but failed to reload order for metadata stamp",
			zap.Error(gerr), zap.String("order_id", orderID.String()))
		return
	}
	meta := order.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	meta["store_credit_applied"] = offset
	if merr := s.client.POSOrder.UpdateOneID(orderID).SetMetadata(meta).Exec(ctx); merr != nil {
		s.log.Warn("payments: failed to stamp store-credit-applied metadata",
			zap.Error(merr), zap.String("order_id", orderID.String()))
	}
}

// runTreasuryIntentCreate performs the actual treasury S2S call for a cash/manual payment intent
// and best-effort backfills the resulting intent id onto the POSPayment row it belongs to. Called
// both from dispatchTreasuryIntent (the normal, immediate path) and TreasuryIntentReconciler (the
// retry path if the goroutine above is ever lost to a process restart/panic before it completes).
// Never returns an error to a caller — there is none left to receive it; failures are logged and
// left for the reconciler to pick up on its next pass.
func (s *Service) runTreasuryIntentCreate(ctx context.Context, paymentID uuid.UUID, tenantSlug string, orderID uuid.UUID, intentReq treasury.CreateIntentRequest) {
	if s.treasuryClient == nil {
		return
	}
	intent, err := s.treasuryClient.CreateIntent(ctx, tenantSlug, orderID.String(), intentReq)
	if msg, dup := duplicateReferenceMessage(err); dup {
		// Terminal: the code already paid something else in treasury. Retrying can never succeed.
		s.flagReferenceConflict(ctx, paymentID, orderID, msg)
		return
	}
	if err != nil {
		s.log.Warn("treasury intent create deferred — awaiting reconciler",
			zap.String("order_id", orderID.String()), zap.String("payment_id", paymentID.String()), zap.Error(err))
		return
	}
	resolved := intent.ResolvedID()
	if resolved == "" {
		return
	}
	// Guard on ExternalReferenceIsNil so this never clobbers a cashier-entered ref (card terminal
	// approval code / M-Pesa manual code) and so a racing reconciler retry is a harmless no-op.
	n, uerr := s.client.POSPayment.Update().
		Where(pospayment.ID(paymentID), pospayment.ExternalReferenceIsNil()).
		SetExternalReference(resolved).
		Save(ctx)
	if uerr != nil {
		s.log.Warn("treasury intent backfill failed",
			zap.String("order_id", orderID.String()), zap.String("payment_id", paymentID.String()), zap.Error(uerr))
		return
	}
	if n == 0 {
		s.log.Debug("treasury intent backfill skipped — payment already had a reference",
			zap.String("payment_id", paymentID.String()))
		s.clearIntentPending(ctx, paymentID, resolved)
	}
}

// clearIntentPending removes the pending mark from a payment that kept its cashier-entered
// reference, and records the treasury intent id next to it, once treasury has the intent.
func (s *Service) clearIntentPending(ctx context.Context, paymentID uuid.UUID, intentID string) {
	p, err := s.client.POSPayment.Get(ctx, paymentID)
	if err != nil {
		s.log.Warn("treasury intent: could not load payment to clear the pending mark",
			zap.String("payment_id", paymentID.String()), zap.Error(err))
		return
	}
	if _, pending := p.PaymentData[intentPendingKey]; !pending {
		return
	}
	data := make(map[string]any, len(p.PaymentData)+1)
	for k, v := range p.PaymentData {
		data[k] = v
	}
	delete(data, intentPendingKey)
	data["treasury_intent_id"] = intentID
	if err := s.client.POSPayment.UpdateOneID(paymentID).SetPaymentData(data).Exec(ctx); err != nil {
		s.log.Warn("treasury intent: could not clear the pending mark (the reconciler will retry, treasury dedupes by reference)",
			zap.String("payment_id", paymentID.String()), zap.Error(err))
	}
}

// runPostFinalize performs the best-effort downstream work after an order settles. It runs OFF the
// payment request path (dispatchPostFinalize spawns it on a detached, timeout-bounded context), so
// none of it delays the cashier's Confirm. The independent steps fan out concurrently to minimise
// total settle time; only the eTIMS sign → receipt-print chain runs in sequence, because the printed
// bill must carry the fiscal block. Each step logs its own errors and is individually panic-guarded.
func (s *Service) runPostFinalize(ctx context.Context, order *ent.POSOrder) {
	var wg sync.WaitGroup
	// pos.sale.finalized → treasury GL posting + inventory stock backflush (async NATS consumers,
	// via the durable outbox). Independent of the rest.
	s.goSafe(&wg, order, "publish", func() { s.publishSaleFinalized(ctx, order) })
	s.goSafe(&wg, order, "commissions", func() { s.calcCommissions(ctx, order) })
	// Free the table once the bill is settled, regardless of which flow (waiter My Bills, cashier
	// orders page, or async digital confirmation) closed it — mirrors the manual ReleaseTable endpoint.
	s.goSafe(&wg, order, "release-table", func() {
		if err := tableseat.ReleaseOrder(ctx, s.client, order.TenantID, order.ID); err != nil {
			s.log.Warn("release table failed", zap.Error(err), zap.String("order_id", order.ID.String()))
		}
	})
	// A settled order is done in the kitchen/bar regardless of whether staff ever bumped its tickets
	// on the KDS board (quick-service counter sales skip the board entirely) — force-serve any that
	// are still open so the live board doesn't show food for an order that's already been paid for.
	// A services job paid in full before it is finished stays on the production board; its tickets
	// clear when the job reaches its final stage (orders.UpdateJob).
	if !orders.IsServiceJob(string(order.OrderSubtype)) {
		s.goSafe(&wg, order, "kds-clear", func() { s.orderSvc.AutoClearKDSTicketsForOrder(ctx, order.TenantID, order.ID) })
	}

	// eTIMS sign → receipt print, in sequence (the printed bill must be fiscalised first). Runs here
	// on the fan-out goroutine — NOT the confirm request path — so KRA latency never hangs Confirm;
	// the terminal's receipt poll merges the TIMS block into the on-screen receipt when it lands.
	s.signEtimsSync(ctx, order)
	s.enqueueReceiptPrint(ctx, order)

	wg.Wait()
}

// goSafe runs one post-finalize step in its own panic-guarded goroutine and tracks it on wg. A
// panic in a bare goroutine would crash the process, so each parallel step is individually recovered
// (dispatchPostFinalize's recover only covers its own stack, not children it spawns).
func (s *Service) goSafe(wg *sync.WaitGroup, order *ent.POSOrder, step string, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("post-finalize step panic recovered",
					zap.String("step", step), zap.String("order_id", order.ID.String()), zap.Any("panic", r))
			}
		}()
		fn()
	}()
}

// signEtimsSync signs the sale with KRA eTIMS synchronously (treasury S2S) at checkout, so the
// terminal prints an eTIMS-signed ETR receipt immediately instead of waiting for the async
// pos.sale.finalized → 30s-worker path. Best-effort: on any failure the eTIMS fields are left empty
// and the async event path (still published in the fan-out) signs the sale, with GetReceipt's pull
// backfilling on reprint. Idempotent end-to-end — treasury unique-keys the sale and returns the
// existing fiscal record for an already-signed sale. Mutates `order` in place on success so the
// fan-out's receipt print carries the fiscal block.
// saleTender is the per-tender breakdown shared by the pos.sale.finalized event and the
// synchronous eTIMS sign request, so the mode of payment treasury sees is identical on both paths.
type saleTender struct {
	Type   string
	Amount float64
	Status string
}

// resolveSaleSettlement inspects an order's payments and returns its selling scheme plus the
// on-account / complimentary amounts and the per-tender breakdown. Shared by publishSaleFinalized
// (async event → GL routing) and signEtimsSync (sync ETR sign → KRA pmtTyCd) so both declare the
// same mode of payment. Type falls back to the PaymentData method when the Tender catalog Type is
// blank, so digital instruments (card/mpesa) are still identifiable.
//
// A room charge (S2-20) makes the scheme "room_charge" when it carries the whole sale and "mixed"
// otherwise; its amount is roomChargeTotal(tenders).
func (s *Service) resolveSaleSettlement(ctx context.Context, order *ent.POSOrder) (scheme string, onAccount, comp float64, compReason string, tenders []saleTender) {
	scheme = "cash"
	roomCharge := 0.0
	if pays, perr := s.client.POSPayment.Query().Where(pospayment.OrderID(order.ID)).All(ctx); perr == nil {
		// Preload every referenced tender in ONE query instead of a Tender.Get per payment
		// (N+1 on the hot sign / sale-finalize path). Reuses the IDIn preload in manage.go.
		tenderType := make(map[uuid.UUID]string, len(pays))
		ids := make([]uuid.UUID, 0, len(pays))
		for _, p := range pays {
			ids = append(ids, p.TenderID)
		}
		if len(ids) > 0 {
			if ts, terr := s.client.Tender.Query().Where(tender.IDIn(ids...)).All(ctx); terr == nil {
				for _, t := range ts {
					tenderType[t.ID] = t.Type
				}
			}
		}
		for _, p := range pays {
			tType := tenderType[p.TenderID]
			method, _ := p.PaymentData["method"].(string)
			typ := tType
			if typ == "" {
				typ = method
			}
			// A room charge always reaches treasury as room_charge, whatever the tender row is
			// called, so the GL and eTIMS can tell it from money taken at the till.
			if strings.EqualFold(method, TenderRoomCharge) {
				typ = TenderRoomCharge
			}
			tenders = append(tenders, saleTender{Type: typ, Amount: p.Amount, Status: p.Status})
			if strings.EqualFold(typ, TenderRoomCharge) && p.Status == StatusCompleted {
				roomCharge += p.Amount
			}
			// Use typ (falls back to PaymentData["method"] when the payment's tender_id doesn't
			// resolve a row in the tenders table) — NOT the raw tenders-table-only tType. A tenant
			// with no rows in `tenders` at all (confirmed live: boi-enterprises) would otherwise
			// have onAccount/insurance permanently stuck at 0 regardless of the real payment
			// method, silently misclassifying every credit/insurance sale as "cash" and posting a
			// spurious full-amount "settled" AR line alongside the real credit_sale/insurance
			// posting. The complimentary check below already used the fallback-aware field
			// (`method`) correctly — this mirrors that.
			if strings.EqualFold(typ, TenderOnAccount) && p.Status == StatusCompleted {
				onAccount += p.Amount
			}
			if strings.EqualFold(method, TenderComplimentary) && p.Status == StatusCompleted {
				comp += p.Amount
				if reason, ok := p.PaymentData["reason"].(string); ok && reason != "" {
					compReason = reason
				}
			}
		}
	}
	if t, ok := onlineCollectedTender(order, tenders); ok {
		tenders = append(tenders, t)
	}
	switch {
	case comp > 0 && comp >= order.TotalAmount-0.01:
		scheme = "complimentary"
	case onAccount > 0 && onAccount >= order.TotalAmount-0.01:
		scheme = "credit"
	case roomCharge > 0 && roomCharge >= order.TotalAmount-0.01:
		scheme = "room_charge"
	case onAccount > 0 || comp > 0 || roomCharge > 0:
		scheme = "mixed"
	}
	return
}

// roomChargeTotal is the completed room-charged part of a sale, from its tender breakdown.
func roomChargeTotal(tenders []saleTender) float64 {
	total := 0.0
	for _, t := range tenders {
		if strings.EqualFold(t.Type, TenderRoomCharge) && t.Status == StatusCompleted {
			total += t.Amount
		}
	}
	return total
}

func (s *Service) signEtimsSync(ctx context.Context, order *ent.POSOrder) {
	if s.treasuryClient == nil || order == nil {
		return
	}
	// Complimentary (no-charge) sales carry no taxable supply — never transmitted, mirroring the
	// pos.sale.finalized subscriber's skip.
	if order.Metadata != nil {
		if comp, _ := order.Metadata["complimentary"].(bool); comp {
			return
		}
	}
	// Already fiscalised (re-entry / event beat us) — nothing to do.
	if order.EtimsInvoiceNumber != nil && *order.EtimsInvoiceNumber != "" {
		return
	}

	lines, err := s.client.POSOrderLine.Query().Where(posorderline.OrderID(order.ID)).All(ctx)
	if err != nil || len(lines) == 0 {
		return
	}
	itemTypes := orders.CatalogItemTypesForLines(ctx, s.client, order.TenantID, lines)
	items := make([]treasury.SignPOSSaleItem, 0, len(lines))
	lineDiscounts := make([]float64, 0, len(lines))
	for _, l := range lines {
		// Void-aware: post only the surviving (non-voided) quantity — mirrors publishSaleFinalized so
		// the sync and async eTIMS payloads match.
		effQty := l.Quantity
		if l.VoidedQty != nil {
			effQty = l.Quantity - *l.VoidedQty
		}
		if effQty <= 0 {
			continue
		}
		effTotal := l.TotalPrice
		if l.Quantity > 0 && effQty != l.Quantity {
			effTotal = (l.TotalPrice / l.Quantity) * effQty
		}
		it := treasury.SignPOSSaleItem{
			SKU:              l.Sku,
			ItemType:         itemTypes[l.Sku],
			Name:             l.Name,
			Quantity:         effQty,
			UnitPrice:        l.UnitPrice,
			TotalPrice:       effTotal,
			PriceIncludesTax: l.PriceIncludesTax,
			TaxCodeID:        l.TaxCodeID,
			TaxKRACode:       l.TaxKraCode,
		}
		if l.TaxRate != nil {
			it.TaxRate = *l.TaxRate
		}
		if l.TaxAmount != nil {
			ta := *l.TaxAmount
			if l.Quantity > 0 && effQty != l.Quantity {
				ta = ta * effQty / l.Quantity
			}
			it.TaxAmount = ta
		}
		items = append(items, it)
		lineDiscounts = append(lineDiscounts, saletax.LineDiscount(l))
	}
	if len(items) == 0 {
		return
	}
	shareSignItemsDiscountVAT(items, lineDiscounts, order.DiscountTotal)

	tenantSlug := ""
	if outlet, oErr := s.client.Outlet.Get(ctx, order.OutletID); oErr == nil {
		tenantSlug = outlet.TenantSlug
	}
	if tenantSlug == "" {
		return
	}

	scheme, _, _, _, saleTenders := s.resolveSaleSettlement(ctx, order)
	reqTenders := make([]treasury.SignPOSSaleTender, 0, len(saleTenders))
	for _, t := range saleTenders {
		reqTenders = append(reqTenders, treasury.SignPOSSaleTender{Type: t.Type, Amount: t.Amount})
	}
	fi, err := s.treasuryClient.SignPOSSale(ctx, tenantSlug, treasury.SignPOSSaleRequest{
		OrderID:       order.ID.String(),
		OrderNumber:   order.OrderNumber,
		TotalAmount:   order.TotalAmount,
		Currency:      order.Currency,
		OutletID:      order.OutletID.String(),
		Items:         items,
		SellingScheme: scheme,
		Tenders:       reqTenders,
	})
	if err != nil {
		s.log.Warn("etims: synchronous sign failed — falling back to async pos.sale.finalized",
			zap.String("order_id", order.ID.String()), zap.Error(err))
		return
	}
	if fi == nil { // tenant not eTIMS-activated — plain receipt, nothing to persist
		return
	}

	upd := s.client.POSOrder.UpdateOneID(order.ID).
		SetEtimsInvoiceNumber(fi.ReceiptNo).
		SetEtimsCuInvNo(fi.CuInvoiceNo).
		SetEtimsKraPin(fi.KraPin)
	if fi.DeviceSerial != "" {
		upd = upd.SetEtimsScuID(fi.DeviceSerial)
	}
	if fi.Signature != "" {
		upd = upd.SetEtimsRcptSign(fi.Signature)
	}
	if fi.InternalData != "" {
		upd = upd.SetEtimsInternalData(fi.InternalData)
	}
	if fi.QRURL != "" {
		upd = upd.SetEtimsQrCodeURL(fi.QRURL)
	}
	if _, uerr := upd.Save(ctx); uerr != nil {
		s.log.Warn("etims: persist synchronous fiscal identity failed",
			zap.String("order_id", order.ID.String()), zap.Error(uerr))
	}
	// Reflect on the in-memory order so the fan-out's receipt print carries the fiscal block.
	order.EtimsInvoiceNumber = &fi.ReceiptNo
	order.EtimsCuInvNo = &fi.CuInvoiceNo
	order.EtimsKraPin = &fi.KraPin
	if fi.DeviceSerial != "" {
		order.EtimsScuID = &fi.DeviceSerial
	}
	if fi.Signature != "" {
		order.EtimsRcptSign = &fi.Signature
	}
	if fi.InternalData != "" {
		order.EtimsInternalData = &fi.InternalData
	}
	if fi.QRURL != "" {
		order.EtimsQrCodeURL = &fi.QRURL
	}
	s.log.Info("etims: pos sale signed synchronously at checkout",
		zap.String("order_id", order.ID.String()), zap.String("cu_inv_no", fi.CuInvoiceNo))
	// PUSH the fiscal block to the terminal so the open receipt shows the KRA TIMS details
	// immediately, instead of the terminal polling the receipt endpoint until it lands.
	s.pushEtimsFiscalized(order)
}

// PublishSaleFinalized posts a completed sale downstream (stock backflush, ledger, loyalty). Used
// by off-system receipts (C11), whose sales are created through the import path but, unlike
// historical imports, must move stock and the books on their business date.
func (s *Service) PublishSaleFinalized(ctx context.Context, order *ent.POSOrder) {
	s.publishSaleFinalized(ctx, order)
}

// publishSaleFinalized emits pos.sale.finalized to the NATS outbox.
// treasury-api consumes this for ledger posting; inventory-api consumes it for stock backflush.
func (s *Service) publishSaleFinalized(ctx context.Context, order *ent.POSOrder) {
	if s.publisher == nil {
		return
	}

	lines, err := s.client.POSOrderLine.Query().
		Where(posorderline.OrderID(order.ID)).
		WithModifiers().
		All(ctx)
	if err != nil {
		s.log.Warn("sale.finalized: failed to load lines", zap.String("order_id", order.ID.String()), zap.Error(err))
	}

	// Resolve modifier -> inventory modifier-option id once, so the backflush payload
	// can deduct modifier ingredient stock (previously dropped — modifier ingredients leaked).
	modifierOptionByID := map[uuid.UUID]*uuid.UUID{}
	for _, l := range lines {
		for _, m := range l.Edges.Modifiers {
			if _, seen := modifierOptionByID[m.ModifierID]; seen {
				continue
			}
			if mod, mErr := s.client.Modifier.Get(ctx, m.ModifierID); mErr == nil {
				modifierOptionByID[m.ModifierID] = mod.InventoryModifierOptionID
			} else {
				modifierOptionByID[m.ModifierID] = nil
			}
		}
	}

	// Resolve default warehouse from outlet setting for inventory backflush routing.
	warehouseID := ""
	outletSlug := ""
	if outlet, oErr := s.client.Outlet.Get(ctx, order.OutletID); oErr == nil {
		outletSlug = outlet.TenantSlug
		if setting, sErr := s.client.OutletSetting.Query().
			Where(outletsettingpredicate.OutletID(order.OutletID)).
			Only(ctx); sErr == nil && setting.DefaultWarehouseID != nil {
			warehouseID = setting.DefaultWarehouseID.String()
		}
	}

	// Resolve per-unit item COST so treasury can post per-sale Cost of Goods Sold
	// (DR 5400 / CR 1500). pos-api stores no cost on the order line; the authoritative
	// per-unit cost is the inventory-synced value cached on POSCatalogOverride.metadata["cost_price"]
	// (keyed by tenant + inventory_sku, see catalog/inventory_events.go and reports_profitability.go).
	// Resolved here as a SKU->cost map in one query. Missing cost => 0 (never blocks the sale).
	costBySKU, uomBySKU := s.resolveLineCosts(ctx, order.TenantID, lines)

	// The item type tells treasury what a first sale registers at KRA (goods vs service).
	itemTypes := orders.CatalogItemTypesForLines(ctx, s.client, order.TenantID, lines)

	items := make([]map[string]any, 0, len(lines))
	lineDiscounts := make([]float64, 0, len(lines)) // each item's own deal discount, same order
	costTotal := 0.0
	for _, l := range lines {
		// Void-aware: a line partially or fully voided after the order was sent (e.g. an item went
		// out of stock) was already subtracted from the header total. Its voided portion must NOT
		// reach treasury (revenue, VAT/eTIMS, COGS) or inventory backflush — otherwise the per-item
		// GL/eTIMS lines would over-state the sale versus the reduced cash receipt, and stock for a
		// voided item would be wrongly deducted. Post only the surviving (non-voided) quantity; skip
		// lines voided in full. See VoidOrderLine in handlers/orders_line_void.go.
		effQty := l.Quantity
		if l.VoidedQty != nil {
			effQty = l.Quantity - *l.VoidedQty
		}
		if effQty <= 0 {
			continue // fully voided — nothing to post or backflush for this line
		}
		// Scale money/cost/tax to the surviving quantity on a unit-price basis.
		effTotal := l.TotalPrice
		if l.Quantity > 0 && effQty != l.Quantity {
			effTotal = (l.TotalPrice / l.Quantity) * effQty
		}
		costAmount := costBySKU[l.Sku] // per-unit cost; 0 when not available
		lineCost := costAmount * effQty
		costTotal += lineCost
		// Snapshot the per-unit cost onto the line itself, at the exact moment it's resolved for
		// this sale's COGS event — the SAME value treasury is about to book, not a fresh lookup.
		// Every profit report (see report_attribution.go's UnitCostAtSale) reads this back instead
		// of re-deriving cost live from today's catalog cache, so a later cost_price correction
		// (a pricing fix, or a unit-basis change like ml->bottle) can never retroactively rewrite
		// what this sale's margin was on the day it happened. Best-effort: never fail the sale over
		// a metadata write, and skip when cost is genuinely unknown (0) so a future backfill/sync
		// fix can still fill it in from the live cache rather than freezing a bad "0".
		if costAmount > 0 {
			md := make(map[string]any, len(l.Metadata)+1)
			for k, v := range l.Metadata {
				md[k] = v
			}
			md["unit_cost_at_sale"] = costAmount
			if _, uerr := l.Update().SetMetadata(md).Save(ctx); uerr != nil {
				s.log.Warn("sale.finalized: failed to snapshot line unit cost (reports will fall back to live cache)",
					zap.String("order_id", order.ID.String()), zap.String("sku", l.Sku), zap.Error(uerr))
			}
		}
		item := map[string]any{
			"sku":         l.Sku,
			"name":        l.Name,
			"quantity":    effQty,
			"unit_price":  l.UnitPrice,
			"total_price": effTotal,
			// The item's inventory stock unit (synced via catalog events); "" when unknown.
			// inventory-api converts non-stock-unit quantities (incl. the bottle
			// content-per-unit bridge) before deducting.
			"uom_code":           uomBySKU[l.Sku],
			"price_includes_tax": l.PriceIncludesTax,
			// COGS support (additive): per-unit cost and line cost (cost x qty). 0 when unknown.
			"cost_amount": costAmount,
			"line_cost":   lineCost,
		}
		if itemType := itemTypes[l.Sku]; itemType != "" {
			item["item_type"] = itemType
		}
		// Include pre-computed tax breakdown if available — treasury uses this verbatim for eTIMS.
		if l.TaxCodeID != "" {
			item["tax_code_id"] = l.TaxCodeID
		}
		if l.TaxKraCode != "" {
			item["tax_kra_code"] = l.TaxKraCode
		}
		if l.TaxRate != nil {
			item["tax_rate"] = *l.TaxRate
		}
		if l.TaxAmount != nil {
			// tax_amount is for the whole line (qty × unit tax); scale to the surviving quantity.
			taxAmt := *l.TaxAmount
			if l.Quantity > 0 && effQty != l.Quantity {
				taxAmt = taxAmt * effQty / l.Quantity
			}
			item["tax_amount"] = taxAmt
		}
		// Attach captured serial(s) so inventory flips the specific sold unit(s) to "sold" in its
		// per-unit serial registry (serial-tracked items: electronics, equipment).
		if l.SerialNumber != nil && *l.SerialNumber != "" {
			item["serials"] = []string{*l.SerialNumber}
		}
		// Attach modifiers so inventory can backflush their ingredient consumption.
		if len(l.Edges.Modifiers) > 0 {
			mods := make([]map[string]any, 0, len(l.Edges.Modifiers))
			for _, m := range l.Edges.Modifiers {
				mod := map[string]any{
					"modifier_id": m.ModifierID.String(),
					"name":        m.Name,
					// Deliberately NOT sending a "quantity" here — inventory-api resolves the
					// authoritative per-selection deduction amount from the option's own
					// deduction_qty. This field used to send the PARENT line's quantity, which
					// inventory-api's modifierConsumption then multiplied by the line quantity
					// AGAIN, double-counting every modifier with a stock-tracked SKU.
				}
				if optID := modifierOptionByID[m.ModifierID]; optID != nil {
					mod["inventory_modifier_option_id"] = optID.String()
				}
				mods = append(mods, mod)
			}
			item["modifiers"] = mods
		}
		items = append(items, item)
		lineDiscounts = append(lineDiscounts, saletax.LineDiscount(l))
	}
	shareOrderDiscountVAT(items, lineDiscounts, order.DiscountTotal)

	// Determine the SELLING SCHEME from the order's tenders so treasury routes the ledger correctly.
	// A credit ("on account") sale has ALREADY posted the amount to the customer's AR balance in
	// treasury (recordCreditSale); treasury's sale.finalized subscriber must therefore NOT also post
	// a cash receipt for it (that double-counted credit sales as cash). We surface the scheme, the
	// on-account amount, and a per-tender breakdown for accurate GL posting.
	// Shared with signEtimsSync so the async event and the sync ETR sign declare the identical
	// mode of payment (scheme + tender breakdown).
	sellingScheme, onAccountAmount, complimentaryAmount, complimentaryReason, saleTenders := s.resolveSaleSettlement(ctx, order)
	tenderBreakdown := make([]map[string]any, 0, len(saleTenders))
	for _, t := range saleTenders {
		tenderBreakdown = append(tenderBreakdown, map[string]any{
			"type":   t.Type,
			"amount": t.Amount,
			"status": t.Status,
		})
	}

	customerPhone := ""
	if order.CustomerPhone != nil {
		customerPhone = *order.CustomerPhone
	}
	customerName := ""
	if order.CustomerName != nil {
		customerName = *order.CustomerName
	}
	// Resolve the same CRM link recordCreditSale already resolves for on-account sales, so a
	// fully-settled (cash/mpesa/card) sale for an existing CRM-linked customer lands treasury's
	// RecordSettledSale on their real row instead of creating a phone-only duplicate — see
	// ResolveOrCreateCrmContactID's doc comment. Best-effort: "" degrades to the old phone-only
	// match, never blocks the sale.
	crmContactID := ""
	if customerPhone != "" {
		crmContactID = s.ResolveOrCreateCrmContactID(ctx, order.TenantID, customerPhone, customerName)
	}

	// The cashier actually attributed as having served the sale (falls back to the order's
	// creator when no resumed-draft supersede reassigned it — see served_by_user_id's own doc
	// comment on the POSOrder schema). Denormalized onto the event so inventory-api's
	// stock-history ledger can show WHO made a sale without a cross-service call per row.
	servedByUserID := order.UserID
	if order.ServedByUserID != nil {
		servedByUserID = *order.ServedByUserID
	}
	servedByName := ""
	if u, uErr := s.client.User.Query().
		Where(entuser.TenantID(order.TenantID), entuser.Or(entuser.ID(servedByUserID), entuser.AuthServiceUserID(servedByUserID))).
		Only(ctx); uErr == nil {
		servedByName = strings.TrimSpace(u.FullName)
		if servedByName == "" {
			servedByName = strings.TrimSpace(u.Email)
		}
	}

	data := map[string]any{
		"order_id":     order.ID.String(),
		"order_number": order.OrderNumber,
		"source":       order.Source,
		"tenant_id":    order.TenantID.String(),
		"tenant_slug":  outletSlug,
		"outlet_id":    order.OutletID.String(),
		"warehouse_id": warehouseID,
		"total_amount": order.TotalAmount,
		"currency":     order.Currency,
		"items":        items,
		// sale_date is the same effective date the receipt/All-Sales/reports show
		// (orders.EffectiveOrderDate: business_date backdate when set, else CreatedAt) — NOT
		// necessarily "now". A sale finalized well after it was rung up (e.g. a tab opened one
		// day and paid the next) would otherwise stamp inventory-api's stock-history ledger with
		// the NATS-processing wall-clock time, disagreeing with the receipt's printed date. See
		// stock.ConsumptionRequest.SaleDate on the consuming side.
		"sale_date": orders.EffectiveOrderDate(order).Format(time.RFC3339),
		// Sum of per-line cost (cost_amount x quantity) for the whole sale; used by treasury
		// to post Cost of Goods Sold (DR 5400 / CR 1500). 0 when no item carries a known cost.
		"cost_total": costTotal,
		// Selling scheme + tender breakdown for treasury GL routing (cash receipt vs AR vs
		// complimentary expense). complimentary_reason feeds the treasury journal description.
		"selling_scheme":    sellingScheme,
		"on_account_amount": onAccountAmount,
		// room_charge_amount: the part charged to a guest's room (S2-20). Treasury books it to
		// the guest receivable, which the folio payment at checkout clears.
		"room_charge_amount":   roomChargeTotal(saleTenders),
		"complimentary_amount": complimentaryAmount,
		"complimentary_reason": complimentaryReason,
		"tenders":              tenderBreakdown,
		// served_by_user_id/served_by_name — the attributed cashier, consumed by
		// inventory-api's stock-history ledger (User column on sale/sell-return rows).
		"served_by_user_id": servedByUserID.String(),
		"served_by_name":    servedByName,
	}

	// The buyer (S2-8 I-4, events carry ids): a CRM-linked customer goes out as crm_contact_id
	// alone; treasury's RecordSettledSale and notifications' automatic receipt read the name and
	// phone from the CRM. An unlinked buyer (CRM down, or no contact) keeps customer_name and
	// customer_phone so treasury can still key the AR ledger by phone. Anonymous sales send empty
	// fields, as before.
	events.WithRecipient(data, "customer", saleBuyer(crmContactID, customerName, customerPhone))
	// The automatic receipt email (notifications-api pos/receipt_share) shows its download button
	// only with this link; without it the button was bare text.
	if s.receiptLink != nil {
		if link := s.receiptLink(order); link != "" {
			data["download_link"] = link
		}
	}

	if err := s.publisher.PublishSaleFinalized(ctx, order.TenantID, data); err != nil {
		s.log.Warn("failed to publish pos.sale.finalized", zap.String("order_id", order.ID.String()), zap.Error(err))
	} else {
		// Durable "already enqueued a publish" stamp, checked by SaleFinalizedReconciler
		// instead of re-deriving the answer from the outbox table — a successfully published
		// outbox row is DELETED within seconds of delivery (shared-events' prune-on-publish),
		// so querying the outbox table can never distinguish "already published and cleaned
		// up" from "never attempted", and used to make the reconciler republish every
		// completed order on every 5-minute tick for a full 24h (confirmed live: millions of
		// duplicate pos.sale.finalized deliveries). This stamp records only that an outbox
		// write was queued, not that NATS delivery ultimately succeeded — a genuine delivery
		// failure still leaves a FAILED outbox row (those persist, unlike PUBLISHED ones),
		// which the reconciler checks independently of this stamp.
		s.stampSaleFinalizedPublished(ctx, order)
	}

	// Stock backflush for the sale is handled EXCLUSIVELY by inventory-api's
	// pos.sale.finalized consumer (in-process, with BOM explosion) — see PublishSaleFinalized
	// above. We deliberately do NOT also call RecordConsumption here. The two paths each
	// deduct independently, so once the S2S client's request started succeeding (after the
	// order_id JSON-tag fix) every sold item was consumed twice (two consumptions per order).
	// backflushInventory is retained only for reference / non-sale direct backflush callers.
}

// stampSaleFinalizedPublished records, durably on the order itself, that a pos.sale.finalized
// publish was successfully enqueued — see SaleFinalizedReconciler for why this can't be
// re-derived from the outbox table. Reloads the order fresh first so this merges onto
// whatever metadata another concurrent writer already set, instead of clobbering it (mirrors
// runStoreCreditOffset's same reload-then-merge idiom). Best-effort: never blocks or fails
// the sale — a lost stamp only costs a redundant republish later, not correctness.
func (s *Service) stampSaleFinalizedPublished(ctx context.Context, order *ent.POSOrder) {
	fresh, err := s.client.POSOrder.Get(ctx, order.ID)
	if err != nil {
		s.log.Warn("sale.finalized: failed to reload order for publish stamp",
			zap.String("order_id", order.ID.String()), zap.Error(err))
		return
	}
	meta := fresh.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	meta[saleFinalizedPublishedAtKey] = time.Now().UTC().Format(time.RFC3339)
	if err := s.client.POSOrder.UpdateOneID(order.ID).SetMetadata(meta).Exec(ctx); err != nil {
		s.log.Warn("sale.finalized: failed to stamp publish marker",
			zap.String("order_id", order.ID.String()), zap.Error(err))
	}
}

// resolveLineCosts returns SKU -> per-unit cost and SKU -> stock-unit (uom) maps for the
// sold lines, used to enrich the pos.sale.finalized payload with COGS figures and a real
// uom_code. Both are the inventory-synced values cached on POSCatalogOverride.metadata
// ("cost_price"/"uom", keyed by tenant + inventory_sku; see catalog/inventory_events.go).
// SKUs with no cached value are simply absent from the maps, so the caller reads 0/"" —
// a missing cost or unit must never block the sale.
func (s *Service) resolveLineCosts(ctx context.Context, tenantID uuid.UUID, lines []*ent.POSOrderLine) (map[string]float64, map[string]string) {
	costs := make(map[string]float64)
	uoms := make(map[string]string)
	if len(lines) == 0 {
		return costs, uoms
	}
	skus := make([]string, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, l := range lines {
		if l.Sku == "" {
			continue
		}
		if _, ok := seen[l.Sku]; ok {
			continue
		}
		seen[l.Sku] = struct{}{}
		skus = append(skus, l.Sku)
	}
	if len(skus) == 0 {
		return costs, uoms
	}

	// Tenant-wide rows only: cost_price lives on the outlet_id IS NULL row. An outlet-scoped row
	// (an availability toggle with empty metadata) for the same SKU used to win at random and book
	// the sale's COGS at 0, the same clobber orders.CatalogCacheBySKU guards against.
	overrides, err := s.client.POSCatalogOverride.Query().
		Where(
			entcatalogoverride.TenantID(tenantID),
			entcatalogoverride.InventorySkuIn(skus...),
			entcatalogoverride.OutletIDIsNil(),
		).
		All(ctx)
	if err != nil {
		s.log.Warn("sale.finalized: failed to resolve item costs (defaulting to 0)",
			zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return costs, uoms
	}
	for _, ov := range overrides {
		if ov.Metadata == nil {
			continue
		}
		switch v := ov.Metadata["cost_price"].(type) {
		case float64:
			costs[ov.InventorySku] = v
		case int:
			costs[ov.InventorySku] = float64(v)
		}
		if u, ok := ov.Metadata["uom"].(string); ok && u != "" {
			uoms[ov.InventorySku] = u
		}
	}
	return costs, uoms
}

// backflushInventory calls inventory-api to deduct stock for each sold item.
// Runs in a goroutine to avoid blocking the payment flow.
// Publishes pos.inventory.consumption.failed on error so a retry worker can re-attempt.
func (s *Service) backflushInventory(parent context.Context, order *ent.POSOrder, lines []*ent.POSOrderLine) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()

	items := make([]inventory.ConsumptionItem, 0, len(lines))
	for _, l := range lines {
		if l.Sku != "" {
			items = append(items, inventory.ConsumptionItem{
				SKU:      l.Sku,
				Quantity: float64(l.Quantity),
			})
		}
	}
	if len(items) == 0 {
		return
	}

	result, err := s.inventoryClient.RecordConsumption(ctx, order.TenantID.String(), inventory.ConsumptionRequest{
		OrderID:        order.ID.String(),
		Items:          items,
		Reason:         "sale_finalized",
		IdempotencyKey: "pos-sale-" + order.ID.String(),
	})
	if err != nil {
		s.log.Warn("inventory backflush failed",
			zap.String("order_id", order.ID.String()),
			zap.Error(err))
		if s.publisher != nil {
			_ = s.publisher.PublishInventoryConsumptionFailed(ctx, order.TenantID, map[string]any{
				"order_id":  order.ID.String(),
				"tenant_id": order.TenantID.String(),
				"items":     items,
				"error":     err.Error(),
			})
		}
		return
	}

	s.stampOrderLineLots(ctx, lines, result)
}

// stampOrderLineLots writes the FEFO/FIFO/LIFO-selected lot's number/expiry back onto each
// sold POSOrderLine (Phase 2 traceability — previously these fields existed on the schema but
// were never populated). When a SKU's quantity spans two lots at a draw boundary, the largest
// contribution wins for display purposes; ConsumptionLine (inventory-api) retains the full,
// accurate per-lot split regardless — this is a display simplification, not a data loss.
func (s *Service) stampOrderLineLots(ctx context.Context, lines []*ent.POSOrderLine, result *inventory.ConsumptionResult) {
	if result == nil || len(result.LotsConsumed) == 0 {
		return
	}
	bestBySKU := make(map[string]inventory.ConsumedLot, len(result.LotsConsumed))
	for _, lot := range result.LotsConsumed {
		if cur, ok := bestBySKU[lot.SKU]; !ok || lot.Quantity > cur.Quantity {
			bestBySKU[lot.SKU] = lot
		}
	}
	for _, l := range lines {
		lot, ok := bestBySKU[l.Sku]
		if !ok {
			continue
		}
		upd := s.client.POSOrderLine.UpdateOneID(l.ID).SetLotNumber(lot.LotNumber)
		if lot.ExpiryDate != nil {
			upd = upd.SetExpiryDate(*lot.ExpiryDate)
		}
		if _, err := upd.Save(ctx); err != nil {
			s.log.Warn("failed to stamp order line lot", zap.String("order_line_id", l.ID.String()), zap.Error(err))
		}
	}
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// calcCommissions creates CommissionRecord entries for the order's creator (staff member)
// based on active CommissionRule definitions. Called after order status → completed.
// Errors are logged but never block the caller — commission calc is best-effort.
func (s *Service) calcCommissions(ctx context.Context, order *ent.POSOrder) {
	// Resolve the staff member from the order's user_id.
	staffMembers, err := s.client.StaffMember.Query().
		Where(staffmemberent.TenantID(order.TenantID), staffmemberent.UserID(order.UserID)).
		All(ctx)
	if err != nil || len(staffMembers) == 0 {
		return
	}
	staffMember := staffMembers[0]

	lines, err := s.client.POSOrderLine.Query().
		Where(posorderline.OrderID(order.ID)).
		All(ctx)
	if err != nil || len(lines) == 0 {
		return
	}

	// Fetch all active rules for this tenant once.
	rules, err := s.client.CommissionRule.Query().
		Where(entcommissionrule.TenantID(order.TenantID), entcommissionrule.IsActive(true)).
		All(ctx)
	if err != nil || len(rules) == 0 {
		return
	}

	for _, line := range lines {
		// Find the most specific rule: staff+item > staff-only > item-only > global.
		var bestRule *ent.CommissionRule
		for _, r := range rules {
			staffMatch := r.StaffMemberID == nil || *r.StaffMemberID == staffMember.ID
			itemMatch := r.CatalogItemID == nil || *r.CatalogItemID == line.CatalogItemID
			if !staffMatch || !itemMatch {
				continue
			}
			if bestRule == nil {
				bestRule = r
				continue
			}
			// More specific wins (non-nil fields beat nil).
			bestScore, rScore := 0, 0
			if bestRule.StaffMemberID != nil {
				bestScore++
			}
			if bestRule.CatalogItemID != nil {
				bestScore++
			}
			if r.StaffMemberID != nil {
				rScore++
			}
			if r.CatalogItemID != nil {
				rScore++
			}
			if rScore > bestScore {
				bestRule = r
			}
		}
		if bestRule == nil {
			continue
		}

		var rate, amount float64
		switch bestRule.RuleType {
		case "flat":
			if bestRule.FlatAmount != nil {
				amount = *bestRule.FlatAmount
			}
		default: // "percentage"
			if bestRule.Percentage != nil {
				rate = *bestRule.Percentage
				amount = line.TotalPrice * rate / 100
			}
		}
		if amount <= 0 {
			continue
		}

		creator := s.client.CommissionRecord.Create().
			SetTenantID(order.TenantID).
			SetStaffMemberID(staffMember.ID).
			SetOrderID(order.ID).
			SetOrderLineID(line.ID).
			SetServiceSku(line.Sku).
			SetSaleAmount(line.TotalPrice).
			SetCommissionRate(rate).
			SetCommissionAmount(amount).
			SetStatus("pending")
		if _, err := creator.Save(ctx); err != nil {
			s.log.Warn("commission record create failed",
				zap.String("order_id", order.ID.String()),
				zap.String("staff_id", staffMember.ID.String()),
				zap.Error(err))
		}
	}
}

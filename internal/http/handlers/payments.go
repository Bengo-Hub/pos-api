package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/approvals"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// PaymentHandler handles POS payment endpoints.
type PaymentHandler struct {
	log            *zap.Logger
	paymentSvc     *payments.Service
	treasuryClient *treasury.Client
	publicBaseURL  string
	client         *ent.Client
	rbac           outletmw.PermissionChecker
	// auditSvc + terminalSecret authorize the Complimentary/no-charge tender: a manager approval
	// (live PIN/card step-up token, or a one-time code) is mandatory, mirroring VoidOrder's
	// mechanism (see orders.go). Optional; when nil, complimentary is rejected outright.
	auditSvc       *audit.Service
	terminalSecret []byte
	// approvalSvc enforces per-till cashier limits (C32); nil keeps today's behaviour.
	approvalSvc *approvals.Service
}

// SetApprovalService wires the approval ladder used by the per-till credit-sale limit.
func (h *PaymentHandler) SetApprovalService(s *approvals.Service) { h.approvalSvc = s }

// SetRBAC wires the RBAC checker used for in-handler permission checks whose required permission
// depends on the request body (the credit-sale tender shares a route with cash tenders).
func (h *PaymentHandler) SetRBAC(rbac outletmw.PermissionChecker) { h.rbac = rbac }

// SetAuditService wires the audit log used to record who approved a complimentary sale.
func (h *PaymentHandler) SetAuditService(a *audit.Service) { h.auditSvc = a }

// SetTerminalSecret wires the HMAC secret used to verify step-up approval tokens
// (see step_up.go verifyApprovalToken) for the Complimentary/no-charge tender.
func (h *PaymentHandler) SetTerminalSecret(s []byte) { h.terminalSecret = s }

func NewPaymentHandler(log *zap.Logger, paymentSvc *payments.Service, treasuryClient *treasury.Client, publicBaseURL string, entClient *ent.Client) *PaymentHandler {
	return &PaymentHandler{
		log:            log,
		paymentSvc:     paymentSvc,
		treasuryClient: treasuryClient,
		publicBaseURL:  publicBaseURL,
		client:         entClient,
	}
}

type createIntentInput struct {
	TenderID     uuid.UUID `json:"tenderId"`
	TenderMethod string    `json:"tenderMethod"` // cash | card | mpesa | mpesa_manual (legacy alias "manual") | mtn_momo_manual | airtel_money_manual | other_manual | room_charge | ...
	Amount       float64   `json:"amount"`
	// AmountTendered is the raw cash the customer physically handed over (cash tender only) —
	// e.g. paid with a 2,000 note against a 1,820 bill. Optional: omitted/zero for every other
	// tender and for any older client build; only recorded (and only then shown on the printed
	// receipt as "Tendered"/"Change") when it genuinely exceeds Amount. See payments.Service
	// CreatePaymentIntent's cashPaymentData.
	AmountTendered float64 `json:"amountTendered,omitempty"`
	Currency       string  `json:"currency"`
	ExternalRef    string  `json:"externalRef,omitempty"` // cashier-entered ref for manual/paybill payments
	// Credit-sale (on_account) extras captured by the credit-sale details modal:
	// explicit due date (RFC3339 or YYYY-MM-DD; wins over the customer's treasury credit
	// period, which wins over the +30-day default) and free-text notes.
	PaymentDueDate string `json:"paymentDueDate,omitempty"`
	CreditNotes    string `json:"creditNotes,omitempty"`
	// ApplyStoreCredit nets the customer's existing store credit into a NEW credit-sale debt
	// (the offset-AR workflow) — captured by the same credit-sale details modal that captures
	// PaymentDueDate/CreditNotes. Ignored for any tender other than on_account.
	ApplyStoreCredit bool `json:"applyStoreCredit,omitempty"`
	// Complimentary (no-charge) extras: a mandatory reason, plus ONE of a live manager
	// PIN/card step-up token or a manager-generated one-time code — mirrors Void's dual
	// approval path (see step_up.go / order_void_code.go).
	Reason        string `json:"reason,omitempty"`
	ApprovalToken string `json:"approvalToken,omitempty"`
	ApprovalCode  string `json:"approvalCode,omitempty"`
	// OfflineCollectedBy is who took this payment while offline, replayed by the sync queue. It
	// is honoured only for an offline order credited to that same person (see
	// resolveOfflineOrigin), so the cash lands in their shift, not the syncing login's.
	OfflineCollectedBy string `json:"offlineCollectedBy,omitempty"`
	// PaymentLabel says how the customer paid for the "other_manual" tender. Required for that
	// tender (2 to 40 characters), ignored for the rest.
	PaymentLabel string `json:"paymentLabel,omitempty"`
	// RoomID is the occupied room a room_charge tender charges (required for that tender). The
	// server posts the folio line with the payment and completes the order.
	RoomID string `json:"roomId,omitempty"`
	// IdempotencyKey identifies one Charge to Room confirmation: a retry with the same key
	// returns the first result, a new key posts a new charge (a bill split across rooms). At most
	// maxRoomChargeKeyLen characters; a longer key is refused with 400, never dropped. Without a
	// key a retry is matched on order, room and amount.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// ApprovalRequestID is an approved ladder request (C32) for a credit sale above the till's limit.
	ApprovalRequestID string `json:"approvalRequestId,omitempty"`
	// OfflineCreditCheck is the till's note on a credit sale it allowed offline against the
	// customer's cached limit and balance (C13 item 8). Honoured only on an offline replay
	// (offlineCollectedBy set): the order is flagged for a manager's review.
	OfflineCreditCheck string `json:"offlineCreditCheck,omitempty"`
}

// maxRoomChargeKeyLen bounds the Charge to Room idempotency key (pos-ui sends a UUID plus the
// room id, about 73 characters).
const maxRoomChargeKeyLen = 100

// roomRequiredCode is the error code of a room_charge payment sent without a valid roomId.
const roomRequiredCode = "room_required"

// CreatePaymentIntent handles POST /{tenantID}/pos/orders/{orderID}/payments/intent
// Returns payment_intent_id + initiate_url for the pos-ui to open TreasuryPaymentModal.
// For cash/manual/room_charge the payment is settled immediately (IsCash=true).
func (h *PaymentHandler) CreatePaymentIntent(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}

	tenantSlug := chi.URLParam(r, "tenantID")

	var input createIntentInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if by, perr := uuid.Parse(input.OfflineCollectedBy); perr == nil && by != uuid.Nil {
		if o, oerr := h.client.POSOrder.Query().
			Where(posorder.ID(orderID), posorder.TenantID(tid)).
			Select(posorder.FieldUserID, posorder.FieldOfflineCreatedAt).
			Only(r.Context()); oerr == nil && o.OfflineCreatedAt != nil && o.UserID == by {
			r = r.WithContext(audit.WithCollector(r.Context(), by))
		}
	}

	// Credit sales (sell on account) are available to CASHIERS too (product decision
	// 2026-07-07): the route's pos.payments.add gate covers it, and the real guardrails are
	// server-side regardless of role — a credit sale requires a selected customer with a
	// phone, and treasury enforces the customer's credit limit before the debt is booked.
	// The credit-sale details modal captures the due date (default +30 days) and notes.

	// Parse the optional explicit due date (RFC3339 or YYYY-MM-DD).
	var dueDate *time.Time
	if raw := strings.TrimSpace(input.PaymentDueDate); raw != "" {
		if t, perr := time.Parse(time.RFC3339, raw); perr == nil {
			dueDate = &t
		} else if eod, perr := parseDayEndIn(raw, tenantLocation(r.Context(), h.client, tid)); perr == nil {
			// End of the local business day, so a sale isn't "overdue" on its due date's morning.
			dueDate = &eod
		} else {
			jsonError(w, "invalid paymentDueDate — use YYYY-MM-DD", http.StatusBadRequest)
			return
		}
	}

	req := payments.RecordPaymentRequest{
		TenantID:         tid,
		TenantSlug:       tenantSlug,
		OrderID:          orderID,
		TenderID:         input.TenderID,
		TenderMethod:     input.TenderMethod,
		Amount:           input.Amount,
		AmountTendered:   input.AmountTendered,
		Currency:         input.Currency,
		ExternalRef:      input.ExternalRef,
		PublicBaseURL:    h.publicBaseURL,
		PaymentDueDate:   dueDate,
		CreditNotes:      strings.TrimSpace(input.CreditNotes),
		ApplyStoreCredit: input.ApplyStoreCredit,
		PaymentLabel:     input.PaymentLabel,
	}
	if strings.EqualFold(strings.TrimSpace(input.TenderMethod), payments.TenderRoomCharge) {
		roomID, rerr := uuid.Parse(strings.TrimSpace(input.RoomID))
		if rerr != nil || roomID == uuid.Nil {
			// A stable code so an offline queue can mark the entry as failed for good: a retry
			// of the same body can never succeed (review M-4).
			jsonErrorWithCode(w, "choose the room to charge", roomRequiredCode, http.StatusBadRequest)
			return
		}
		req.RoomID = roomID
		k := strings.TrimSpace(input.IdempotencyKey)
		if len(k) > maxRoomChargeKeyLen {
			jsonError(w, fmt.Sprintf("idempotencyKey must be at most %d characters", maxRoomChargeKeyLen), http.StatusBadRequest)
			return
		}
		req.RoomChargeKey = k
	}

	// Per-till cashier limit on credit sales (C32): above the till's limit the sale needs an
	// approved ladder request. Managers act on their own authority; offline replays were already
	// sold and pass (the order's offline review covers them). Off unless the tenant enables limits.
	if strings.EqualFold(strings.TrimSpace(input.TenderMethod), payments.TenderOnAccount) &&
		h.approvalSvc != nil && !overrideRoles[requesterRole(r)] && input.OfflineCollectedBy == "" {
		outletID, deviceID := r.Header.Get("X-Outlet-ID"), ""
		if o, oerr := h.client.POSOrder.Query().Where(posorder.ID(orderID), posorder.TenantID(tid)).
			Select(posorder.FieldOutletID, posorder.FieldDeviceID).Only(r.Context()); oerr == nil {
			outletID, deviceID = o.OutletID.String(), o.DeviceID.String()
		}
		if _, _, ok := consumeLimitApproval(w, r, h.approvalSvc, tid, outletID, deviceID,
			tenantconfig.ActionCreditSale, input.Amount, 0, input.ApprovalRequestID); !ok {
			return
		}
	}

	// Complimentary (no-charge): mandatory reason + mandatory manager approval (live PIN/card
	// step-up token, or a one-time code a manager generated remotely) — mirrors VoidOrder's dual
	// approval path. Enforced here, in the HTTP layer, same as VoidOrder does it in orders.go.
	if strings.EqualFold(input.TenderMethod, payments.TenderComplimentary) {
		reason := strings.TrimSpace(input.Reason)
		if reason == "" {
			jsonError(w, "a reason is required for a complimentary sale", http.StatusBadRequest)
			return
		}

		var approverID uuid.UUID
		var approved bool
		if input.ApprovalToken != "" && len(h.terminalSecret) > 0 {
			approverID, approved = verifyApprovalToken(input.ApprovalToken, "order.complimentary", h.terminalSecret)
		} else if input.ApprovalCode != "" {
			approverID, approved = redeemOrderApprovalCode(r.Context(), h.client, h.log, tid, orderID, "order.complimentary", input.ApprovalCode)
		}
		if !approved {
			jsonError(w, "manager approval is required for a complimentary sale", http.StatusForbidden)
			return
		}

		req.ComplimentaryReason = reason
		req.ApprovedByUserID = &approverID

		if h.auditSvc != nil {
			var outletID *uuid.UUID
			var amount *float64
			if order, oerr := h.client.POSOrder.Query().
				Where(posorder.ID(orderID), posorder.TenantID(tid)).Only(r.Context()); oerr == nil {
				oid := order.OutletID
				outletID = &oid
				amt := order.TotalAmount
				amount = &amt
			}
			h.auditSvc.Record(r.Context(), audit.Entry{
				TenantID:    tid,
				OutletID:    outletID,
				ActorUserID: approverID,
				ApproverID:  &approverID,
				Action:      "order.complimentary",
				EntityType:  "pos_order",
				EntityID:    orderID.String(),
				Reason:      reason,
				Amount:      amount,
			})
		}
	}

	result, err := h.paymentSvc.CreatePaymentIntent(r.Context(), req)
	if errors.Is(err, payments.ErrRoomChargeWithComplimentary) {
		jsonError(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, payments.ErrManualCodeUsed) {
		h.log.Warn("create payment intent refused: manual code already used", zap.Error(err))
		jsonErrorWithCode(w, strings.TrimPrefix(err.Error(), "payments: "), "DUPLICATE_PAYMENT_REFERENCE", http.StatusConflict)
		return
	}
	if err != nil {
		h.log.Error("create payment intent failed", zap.Error(err))
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if note := strings.TrimSpace(input.OfflineCreditCheck); note != "" && input.OfflineCollectedBy != "" &&
		strings.EqualFold(strings.TrimSpace(input.TenderMethod), payments.TenderOnAccount) {
		if len(note) > 300 {
			note = note[:300]
		}
		if ferr := flagExistingOrder(r, h.client, tid, orderID, offlineReviewFlag{Check: "offline_credit", Reason: note}); ferr != nil {
			h.log.Warn("flag offline credit sale for review failed", zap.String("order_id", orderID.String()), zap.Error(ferr))
		} else if h.auditSvc != nil {
			h.auditSvc.Record(r.Context(), audit.Entry{
				TenantID: tid, ActorUserID: currentUserID(r),
				Action: "order.offline_review_flagged", EntityType: "pos_order", EntityID: orderID.String(),
				Reason: note, Amount: &input.Amount,
			})
		}
	}

	resp := map[string]any{
		"payment_intent_id": result.PaymentIntentID,
		"initiate_url":      result.InitiateURL,
		"is_cash":           result.IsCash,
	}
	// What the order still owes after this payment, so the till never shows a part-paid sale as
	// settled. The payment stands even when this read fails.
	if bal, berr := h.paymentSvc.OrderBalance(r.Context(), tid, orderID); berr != nil {
		h.log.Warn("read order balance after payment failed", zap.String("order_id", orderID.String()), zap.Error(berr))
	} else {
		resp["order_status"] = bal.Status
		resp["outstanding"] = bal.Outstanding
	}

	w.WriteHeader(http.StatusCreated)
	jsonOK(w, resp)
}

// settleCreditInput is the body for POST /{tenantID}/pos/orders/{orderID}/payments/settle-credit.
type settleCreditInput struct {
	TenderID     uuid.UUID  `json:"tenderId"`
	TenderMethod string     `json:"tenderMethod"`
	Amount       float64    `json:"amount"` // 0 → full outstanding balance
	ExternalRef  string     `json:"externalRef,omitempty"`
	Currency     string     `json:"currency,omitempty"`
	OccurredAt   *time.Time `json:"occurredAt,omitempty"` // when the money actually changed hands; nil → now (backdating support)
	// SurplusAction: "store_credit" lets a tendered amount above the outstanding balance be
	// banked as the customer's store credit instead of being clamped down (the default —
	// unchanged — behavior, which assumes the excess is physical change given back at the till).
	SurplusAction string `json:"surplusAction,omitempty"`
}

// SettleCreditPayment handles POST /{tenantID}/pos/orders/{orderID}/payments/settle-credit —
// records money collected against a completed on-account (credit) sale: local collected
// payment row (paid_total/payment_status flip) + treasury AR receipt over S2S. Deliberately
// NOT the normal intent path — the sale's GL/stock already posted at finalization.
func (h *PaymentHandler) SettleCreditPayment(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}
	var input settleCreditInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(input.TenderMethod) == "" {
		jsonError(w, "tenderMethod is required", http.StatusBadRequest)
		return
	}
	res, err := h.paymentSvc.SettleCreditPayment(r.Context(), payments.SettleCreditRequest{
		TenantID:      tid,
		TenantSlug:    chi.URLParam(r, "tenantID"),
		OrderID:       orderID,
		TenderID:      input.TenderID,
		TenderMethod:  input.TenderMethod,
		Amount:        input.Amount,
		ExternalRef:   strings.TrimSpace(input.ExternalRef),
		Currency:      input.Currency,
		OccurredAt:    input.OccurredAt,
		SurplusAction: input.SurplusAction,
	})
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, res)
}

// closeOnAccountInput is the body for POST /{tenantID}/pos/orders/{orderID}/close-on-account.
// All fields are optional — an empty body books the full outstanding balance on account with a
// default due date.
type closeOnAccountInput struct {
	TenderID       uuid.UUID  `json:"tenderId,omitempty"`
	PaymentDueDate *time.Time `json:"paymentDueDate,omitempty"`
	Notes          string     `json:"notes,omitempty"`
}

// CloseOnAccount handles POST /{tenantID}/pos/orders/{orderID}/close-on-account — books a
// partially-paid (or unpaid) sale's OUTSTANDING remainder to the customer's treasury AR as a
// credit sale and finalizes the order, so the debtor becomes visible + collectible on the
// treasury Customers page. Requires a real customer (phone); Walk-in sales are rejected.
func (h *PaymentHandler) CloseOnAccount(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}
	// Body is optional — tolerate an empty/absent payload (defaults apply).
	var input closeOnAccountInput
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&input)
	}
	res, err := h.paymentSvc.CloseOnAccount(r.Context(), payments.CloseOnAccountRequest{
		TenantID:       tid,
		TenantSlug:     chi.URLParam(r, "tenantID"),
		OrderID:        orderID,
		TenderID:       input.TenderID,
		PaymentDueDate: input.PaymentDueDate,
		CreditNotes:    strings.TrimSpace(input.Notes),
	})
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, res)
}

type initiateInput struct {
	IntentID      string `json:"intent_id"`
	PaymentMethod string `json:"payment_method"`
	Phone         string `json:"phone,omitempty"`
	ReturnURL     string `json:"return_url,omitempty"`
}

// ProxyInitiate handles POST /{tenantID}/pos/payments/initiate
// This is the initiateUrl that TreasuryPaymentModal calls when the user selects a gateway.
// pos-api forwards the request to treasury-api and returns the response verbatim.
func (h *PaymentHandler) ProxyInitiate(w http.ResponseWriter, r *http.Request) {
	tenantSlug := chi.URLParam(r, "tenantID")

	var input initiateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if h.treasuryClient == nil {
		jsonError(w, "treasury client not configured", http.StatusServiceUnavailable)
		return
	}

	resp, err := h.treasuryClient.InitiateIntent(r.Context(), tenantSlug, input.IntentID, treasury.InitiateRequest{
		PaymentMethod: input.PaymentMethod,
		Phone:         input.Phone,
		ReturnURL:     input.ReturnURL,
	})
	if err != nil {
		// Public route: the upstream error carries treasury's URL, status and body, which an
		// anonymous caller must not see. The detail stays in the log.
		h.log.Error("initiate intent proxy failed",
			zap.String("tenant", tenantSlug), zap.String("intent_id", input.IntentID),
			zap.String("method", input.PaymentMethod), zap.Error(err))
		jsonError(w, proxyInitiateFailedMessage, http.StatusBadGateway)
		return
	}

	jsonOK(w, resp)
}

// proxyInitiateFailedMessage is the only error text the public initiate proxy returns for an
// upstream failure.
const proxyInitiateFailedMessage = "We couldn't start the payment. No money was taken. Please try again or choose another way to pay."

// quotationFromCartInput is the pos-ui Add Sale "Save as Quotation" body.
type quotationFromCartInput struct {
	CustomerName  string `json:"customer_name"`
	CustomerPhone string `json:"customer_phone"`
	CustomerEmail string `json:"customer_email"`
	Notes         string `json:"notes"`
	Lines         []struct {
		Name      string  `json:"name"`
		SKU       string  `json:"sku"`
		Quantity  float64 `json:"quantity"`
		UnitPrice float64 `json:"unit_price"`
	} `json:"lines"`
}

// CreateQuotationFromCart handles POST /{tenantID}/pos/quotations — forwards a pos cart to treasury
// as a quotation (treasury owns quotations; pos persists nothing). pos-ui → pos-api → treasury S2S,
// because the INTERNAL_SERVICE_KEY must never reach the browser.
func (h *PaymentHandler) CreateQuotationFromCart(w http.ResponseWriter, r *http.Request) {
	tenantSlug := chi.URLParam(r, "tenantID")

	var input quotationFromCartInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if len(input.Lines) == 0 {
		jsonError(w, "at least one line is required", http.StatusBadRequest)
		return
	}
	// Quotations must be for a real customer (QA req 3: no walk-in). Phone is required — it is
	// the CRM link key that lets treasury attribute the quotation to the right customer.
	name := strings.TrimSpace(input.CustomerName)
	if name == "" || strings.EqualFold(name, "walk-in customer") || strings.EqualFold(name, "walk in customer") ||
		strings.TrimSpace(input.CustomerPhone) == "" {
		jsonError(w, "a customer with a phone number is required for quotations", http.StatusBadRequest)
		return
	}
	if h.treasuryClient == nil {
		jsonError(w, "treasury client not configured", http.StatusServiceUnavailable)
		return
	}

	lines := make([]treasury.QuotationLine, 0, len(input.Lines))
	for _, l := range input.Lines {
		lines = append(lines, treasury.QuotationLine{
			Description: l.Name, ItemSKU: l.SKU, Quantity: l.Quantity, UnitPrice: l.UnitPrice,
		})
	}
	// Link the quotation to the SELECTED customer's CRM contact (resolved from the loyalty account by
	// phone — same canonical key credit sales use), so quotations show against the right customer in
	// treasury. Best-effort: an empty id just leaves the quotation keyed by name/phone as before.
	crmContactID := ""
	if input.CustomerPhone != "" {
		if tid, terr := parseTenantUUID(r); terr == nil {
			crmContactID = h.paymentSvc.ResolveCrmContactID(r.Context(), tid, input.CustomerPhone)
		}
	}
	now := time.Now().In(requestTenantLocation(r, h.client))
	var outletID uuid.UUID
	if s := httpware.GetOutletID(r.Context()); s != "" {
		outletID, _ = uuid.Parse(s)
	}
	resp, err := h.treasuryClient.CreateQuotation(r.Context(), tenantSlug, treasury.CreateQuotationRequest{
		CrmContactID:  crmContactID,
		CustomerName:  input.CustomerName,
		CustomerPhone: input.CustomerPhone,
		CustomerEmail: input.CustomerEmail,
		Notes:         input.Notes,
		QuoteDate:     now.Format("2006-01-02"),
		ValidUntil:    now.AddDate(0, 0, 30).Format("2006-01-02"),
		Currency:      resolveOutletCurrency(r.Context(), h.client, outletID),
		ReferenceType: "pos_cart",
		Lines:         lines,
	})
	if err != nil {
		h.log.Error("create quotation proxy failed", zap.Error(err))
		jsonError(w, err.Error(), http.StatusBadGateway)
		return
	}
	jsonOK(w, resp)
}

// ListQuotationsProxy handles GET /{tenantID}/pos/quotations — proxies the treasury S2S
// quotation list so the POS "Quotation" transactions tab can page through quotations without
// the INTERNAL_SERVICE_KEY ever reaching the browser. Query params (status/from/to/limit/page)
// pass through verbatim.
func (h *PaymentHandler) ListQuotationsProxy(w http.ResponseWriter, r *http.Request) {
	tenantSlug := chi.URLParam(r, "tenantID")
	if h.treasuryClient == nil {
		jsonError(w, "treasury client not configured", http.StatusServiceUnavailable)
		return
	}
	raw, err := h.treasuryClient.ListQuotations(r.Context(), tenantSlug, r.URL.RawQuery)
	if err != nil {
		h.log.Error("list quotations proxy failed", zap.Error(err))
		jsonError(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

type recordPaymentInput struct {
	TenderID  uuid.UUID `json:"tenderId"`
	Amount    float64   `json:"amount"`
	Currency  string    `json:"currency"`
	Reference string    `json:"reference"`
}

// RecordPayment handles POST /{tenantID}/pos/orders/{orderID}/payments
// Legacy direct-record path for internal/offline use (no treasury round-trip).
func (h *PaymentHandler) RecordPayment(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}

	var input recordPaymentInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	payment, err := h.paymentSvc.RecordPayment(r.Context(), payments.RecordPaymentRequest{
		TenantID:  tid,
		OrderID:   orderID,
		TenderID:  input.TenderID,
		Amount:    input.Amount,
		Currency:  input.Currency,
		Reference: input.Reference,
	})
	if err != nil {
		h.log.Error("record payment failed", zap.Error(err))
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusCreated)
	jsonOK(w, payment)
}

// resolveTenantSlugForRequest resolves a tenant slug: JWT claims → httpware context → local
// Tenant table (PIN JWT fallback). Extracted from GetGateways so the currency-proxy endpoints
// below share the exact same precedence instead of re-deriving it.
func resolveTenantSlugForRequest(r *http.Request, client *ent.Client) string {
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		if slug := claims.GetTenantSlug(); slug != "" {
			return slug
		}
	}
	if slug := httpware.GetTenantSlug(r.Context()); slug != "" {
		return slug
	}
	if client != nil {
		if tid, parseErr := parseTenantUUID(r); parseErr == nil {
			if t, lookupErr := client.Tenant.Get(r.Context(), tid); lookupErr == nil {
				return t.Slug
			}
		}
	}
	return ""
}

// GetGateways handles GET /{tenantID}/pos/gateways
// Proxies the treasury public gateway availability response so the POS UI can
// conditionally show only the payment methods the tenant has enabled.
// When treasury is unreachable it serves the last answer, else no gateways (fails closed).
func (h *PaymentHandler) GetGateways(w http.ResponseWriter, r *http.Request) {
	tenantSlug := resolveTenantSlugForRequest(r, h.client)
	// payg (pay-as-you-go / service_charge billing): the platform earns only a per-sale
	// commission, which can ONLY be netted on platform-routed online rails. Cash/offline
	// (wallet, COD, on-account) would let the commission leak, so they are hidden for PAYG
	// tenants — they see online methods (M-Pesa, Paystack/Card) only.
	payg := false
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		payg = claims.BillingMode == "service_charge"
	}

	// Treasury is the only source of which gateways a tenant enabled. When it cannot answer, the
	// last answer this pod saw for the tenant stands; with none, every gateway is off (cash, PDQ
	// and credit sale need no gateway and always show). This used to fail OPEN with M-Pesa and
	// Paystack on, so a blip showed tenders the tenant never enabled.
	cacheKey := tenantSlug + "|" + strings.ToUpper(r.URL.Query().Get("currency"))
	respond := func(g *treasury.PublicGatewaysResponse) {
		out := *g
		if payg {
			// Strip offline / on-account rails the platform can't auto-charge.
			out.Wallet = false
			out.COD = false
		}
		jsonOK(w, out)
	}

	if tenantSlug == "" || h.treasuryClient == nil {
		respond(&treasury.PublicGatewaysResponse{})
		return
	}

	gateways, err := h.treasuryClient.GetPublicGateways(r.Context(), tenantSlug, r.URL.Query().Get("currency"))
	if err != nil {
		if last, ok := lastGoodGateways.Load(cacheKey); ok {
			h.log.Warn("get public gateways failed; serving the last answer", zap.String("tenant", tenantSlug), zap.Error(err))
			respond(last.(*treasury.PublicGatewaysResponse))
			return
		}
		h.log.Warn("get public gateways failed; no gateways offered", zap.String("tenant", tenantSlug), zap.Error(err))
		respond(&treasury.PublicGatewaysResponse{})
		return
	}
	lastGoodGateways.Store(cacheKey, gateways)
	respond(gateways)
}

// lastGoodGateways holds the last treasury answer per tenant and currency, served while treasury
// is unreachable. Bounded by tenants x outlet currencies, so it never needs eviction.
var lastGoodGateways sync.Map

// GetPaymentOptions handles GET /{tenantID}/pos/payment-options: treasury's resolved payment
// ladder for the till (online gateways first, then the fallback steps such as the offline paybill
// and the typed M-Pesa code). When treasury cannot answer, the last answer this pod saw for the
// tenant stands; with none, the reply carries source "unknown" and empty lists so the till keeps
// its own default order and is never blocked.
func (h *PaymentHandler) GetPaymentOptions(w http.ResponseWriter, r *http.Request) {
	tenantSlug := resolveTenantSlugForRequest(r, h.client)
	unknown := &treasury.PaymentOptionsResponse{
		Context: "pos", Primary: []string{}, Ladder: []string{}, Standalone: []string{}, Source: "unknown",
	}
	if tenantSlug == "" || h.treasuryClient == nil {
		jsonOK(w, unknown)
		return
	}
	currency := r.URL.Query().Get("currency")
	cacheKey := tenantSlug + "|" + strings.ToUpper(currency)
	opts, err := h.treasuryClient.GetPaymentOptions(r.Context(), tenantSlug, "pos", currency)
	if err != nil {
		if last, ok := lastGoodPaymentOptions.Load(cacheKey); ok {
			h.log.Warn("get payment options failed; serving the last answer", zap.String("tenant", tenantSlug), zap.Error(err))
			jsonOK(w, last.(*treasury.PaymentOptionsResponse))
			return
		}
		h.log.Warn("get payment options failed; till keeps its default order", zap.String("tenant", tenantSlug), zap.Error(err))
		jsonOK(w, unknown)
		return
	}
	lastGoodPaymentOptions.Store(cacheKey, opts)
	jsonOK(w, opts)
}

// lastGoodPaymentOptions holds the last treasury ladder per tenant and currency, served while
// treasury is unreachable. Bounded like lastGoodGateways.
var lastGoodPaymentOptions sync.Map

// GetSettlementMethods handles GET /{tenantID}/pos/settlement-methods: the online methods a settlement
// form may offer, from gateways this tenant itself switched on. Unlike /pos/gateways this has no
// platform fallback. With no answer from treasury the form offers offline methods only.
func (h *PaymentHandler) GetSettlementMethods(w http.ResponseWriter, r *http.Request) {
	none := map[string]any{"collect": []string{}, "payout": []string{}}
	tenantSlug := resolveTenantSlugForRequest(r, h.client)
	if tenantSlug == "" || h.treasuryClient == nil {
		jsonOK(w, none)
		return
	}
	methods, err := h.treasuryClient.GetSettlementMethods(r.Context(), tenantSlug)
	if err != nil {
		h.log.Warn("get settlement methods failed; offline methods only", zap.String("tenant", tenantSlug), zap.Error(err))
		jsonOK(w, none)
		return
	}
	jsonOK(w, methods)
}

// GetSupportedCurrencies handles GET /{tenantID}/pos/currency/currencies — proxies treasury's
// canonical ISO 4217 currency list (with per-currency decimal places) so the outlet-currency
// picker never drifts from what treasury's forex/conversion engine actually supports.
func (h *PaymentHandler) GetSupportedCurrencies(w http.ResponseWriter, r *http.Request) {
	tenantSlug := resolveTenantSlugForRequest(r, h.client)
	if tenantSlug == "" || h.treasuryClient == nil {
		jsonOK(w, map[string]any{"currencies": []any{}})
		return
	}
	resp, err := h.treasuryClient.ListSupportedCurrencies(r.Context(), tenantSlug)
	if err != nil {
		h.log.Warn("list supported currencies failed", zap.String("tenant", tenantSlug), zap.Error(err))
		jsonOK(w, map[string]any{"currencies": []any{}})
		return
	}
	jsonOK(w, resp)
}

// ConvertCurrency handles GET /{tenantID}/pos/currency/convert?from=&to=&amount= — proxies
// treasury's centralized, KES-pivoted exchange-rate conversion. Backs the currency-change
// confirmation modal (GeneralTab) so a rate summary can be shown BEFORE an outlet's currency
// setting is actually changed.
func (h *PaymentHandler) ConvertCurrency(w http.ResponseWriter, r *http.Request) {
	tenantSlug := resolveTenantSlugForRequest(r, h.client)
	if tenantSlug == "" || h.treasuryClient == nil {
		jsonError(w, "currency conversion unavailable", http.StatusServiceUnavailable)
		return
	}
	from := r.URL.Query().Get("from")
	to := r.URL.Query().Get("to")
	amount := r.URL.Query().Get("amount")
	if from == "" || to == "" || amount == "" {
		jsonError(w, "from, to, and amount are required", http.StatusBadRequest)
		return
	}
	resp, err := h.treasuryClient.ConvertCurrency(r.Context(), tenantSlug, from, to, amount)
	if err != nil {
		h.log.Warn("currency conversion failed", zap.String("tenant", tenantSlug), zap.String("from", from), zap.String("to", to), zap.Error(err))
		jsonError(w, "failed to convert currency", http.StatusBadGateway)
		return
	}
	jsonOK(w, resp)
}

// ListOrderPayments handles GET /{tenantID}/pos/orders/{orderID}/payments
func (h *PaymentHandler) ListOrderPayments(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	orderID, err := uuid.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		jsonError(w, "invalid order_id", http.StatusBadRequest)
		return
	}

	// Detailed rows: tender name/type, note, and a voidable flag for the View Payments
	// modal actions (raw rows only carry tender_id + a JSON blob).
	list, err := h.paymentSvc.ListOrderPaymentsDetailed(r.Context(), tid, orderID)
	if err != nil {
		h.log.Error("list payments failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	jsonOK(w, map[string]any{"data": list, "total": len(list)})
}

type recordExpenseInput struct {
	CategoryID  string  `json:"category_id,omitempty"`
	ReferenceNo string  `json:"reference_no,omitempty"` // "Reference No" → treasury expense_number (autogen when empty)
	Description string  `json:"description"`            // "Expense note"
	Amount      float64 `json:"amount"`                 // "Total amount"
	TaxAmount   float64 `json:"tax_amount,omitempty"`   // "Applicable Tax" (computed amount)
	Currency    string  `json:"currency,omitempty"`
	ReceiptURL  string  `json:"receipt_url,omitempty"`
	ExpenseDate string  `json:"expense_date,omitempty"` // "Date" (ISO date/datetime); defaults to today server-side
	// AccountID is the GL expense-classification leaf — not sent by the current Add-Expense form
	// (treasury auto-resolves it from CategoryID); kept for a future caller that knows a specific
	// leaf. NOT the payment source — see PaidFromAccountID for that.
	AccountID string `json:"account_id,omitempty"`
	// PaidFromAccountID is the "Payment Account" field on the Add-Expense form — a REAL treasury
	// bank_accounts id (bank/mobile-money/cash), not a chart-of-accounts id. Previously this form
	// sent that value as AccountID, which treasury then (mis)used for both the expense's GL
	// classification AND its settlement leg — the two postings against the same account netted to
	// zero, so no real expense was ever recognized and that account's balance never actually moved.
	PaidFromAccountID string `json:"paid_from_account_id,omitempty"`
	VendorID          string `json:"vendor_id,omitempty"` // "Expense for" (when a vendor is chosen)
	CostCenterID      string `json:"cost_center_id,omitempty"`
	// PaymentMethod/PaidOn/PaymentNote/ExpenseFor are the GoDigital payment block + label fields.
	// Treasury has no dedicated columns for them, so they are forwarded into the expense metadata.
	PaymentMethod string  `json:"payment_method,omitempty"`
	PaidOn        string  `json:"paid_on,omitempty"`
	PaymentNote   string  `json:"payment_note,omitempty"`
	PaymentAmount float64 `json:"payment_amount,omitempty"` // amount paid now (payment block); informational, stored in metadata
	ExpenseFor    string  `json:"expense_for,omitempty"`    // free-text label when no vendor selected
	TaxRate       float64 `json:"tax_rate,omitempty"`       // selected tax rate %, informational
}

// RecordExpense handles POST /{tenant}/pos/expenses — records a petty-cash expense entered at the
// register straight to treasury (the "Add Expense" flow), attributed to the cashier and outlet.
// No money moves through the till; it is a finance record owned by treasury.
func (h *PaymentHandler) RecordExpense(w http.ResponseWriter, r *http.Request) {
	if h.treasuryClient == nil {
		jsonError(w, "treasury client not configured", http.StatusInternalServerError)
		return
	}
	var in recordExpenseInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if in.Description == "" || in.Amount <= 0 {
		jsonError(w, "description and a positive amount are required", http.StatusBadRequest)
		return
	}

	tenantSlug := ""
	submittedBy := ""
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		tenantSlug = claims.GetTenantSlug()
		submittedBy = claims.Subject
	}
	if tenantSlug == "" {
		tenantSlug = httpware.GetTenantSlug(r.Context())
	}
	if tenantSlug == "" && h.client != nil {
		if tid, parseErr := parseTenantUUID(r); parseErr == nil {
			if t, lookupErr := h.client.Tenant.Get(r.Context(), tid); lookupErr == nil {
				tenantSlug = t.Slug
			}
		}
	}
	if tenantSlug == "" {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}

	// Collect the GoDigital payment-block + label fields that have no dedicated treasury column
	// into metadata, so nothing the cashier enters is lost.
	metadata := map[string]any{}
	if in.PaymentMethod != "" {
		metadata["payment_method"] = in.PaymentMethod
	}
	if in.PaidOn != "" {
		metadata["paid_on"] = in.PaidOn
	}
	if in.PaymentNote != "" {
		metadata["payment_note"] = in.PaymentNote
	}
	if in.PaymentAmount > 0 {
		metadata["payment_amount"] = in.PaymentAmount
	}
	if in.ExpenseFor != "" {
		metadata["expense_for"] = in.ExpenseFor
	}
	if in.TaxRate > 0 {
		metadata["tax_rate"] = in.TaxRate
	}
	if len(metadata) == 0 {
		metadata = nil
	}

	// "Date" — use the cashier-supplied date when present (accept either a plain date or a full
	// timestamp); treasury defaults to today when omitted.
	expenseDate := in.ExpenseDate
	if expenseDate != "" {
		if t, perr := time.Parse("2006-01-02", expenseDate); perr == nil {
			expenseDate = t.UTC().Format(time.RFC3339)
		}
	} else {
		expenseDate = time.Now().UTC().Format(time.RFC3339)
	}

	// Treasury S2S resolves {tenant} as a UUID — pass the URL tenant UUID, not the slug.
	resp, err := h.treasuryClient.RecordExpense(r.Context(), chi.URLParam(r, "tenantID"), treasury.ExpenseRequest{
		ExpenseNumber:     in.ReferenceNo,
		CategoryID:        in.CategoryID,
		Description:       in.Description,
		Amount:            in.Amount,
		TaxAmount:         in.TaxAmount,
		Currency:          in.Currency,
		ReceiptURL:        in.ReceiptURL,
		ExpenseDate:       expenseDate,
		AccountID:         in.AccountID,
		PaidFromAccountID: in.PaidFromAccountID,
		VendorID:          in.VendorID,
		CostCenterID:      in.CostCenterID,
		OutletID:          httpware.GetOutletID(r.Context()),
		SubmittedBy:       submittedBy,
		SourceService:     "pos",
		Metadata:          metadata,
	})
	if err != nil {
		h.log.Error("record expense failed", zap.Error(err))
		jsonError(w, "failed to record expense", http.StatusBadGateway)
		return
	}
	jsonOK(w, resp)
}

// ListExpenseCategories handles GET /{tenant}/pos/expenses/categories — proxies treasury's expense
// category list so the Add-Expense form can populate the "Expense Category" dropdown.
func (h *PaymentHandler) ListExpenseCategories(w http.ResponseWriter, r *http.Request) {
	// Treasury's S2S /{tenant}/... routes resolve the tenant strictly as a UUID (no slug→UUID
	// middleware on the s2s group) — passing the slug 400s. Pass the tenant UUID.
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	resp, err := h.treasuryClient.ListExpenseCategories(r.Context(), tid.String())
	if err != nil {
		h.log.Error("list expense categories failed", zap.Error(err))
		jsonError(w, "failed to load expense categories", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// ListExpenseAccounts handles GET /{tenant}/pos/expenses/accounts — proxies treasury's real
// bank_accounts (bank/mobile-money/cash) so the Add-Expense form can populate the "Payment
// Account" dropdown with actual settlement accounts, matching what CreateExpenseAccount below
// creates into (previously this proxied the chart of accounts instead — a different id space
// than what the form's picked value is used for, see ExpenseRequest.PaidFromAccountID).
func (h *PaymentHandler) ListExpenseAccounts(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	resp, err := h.treasuryClient.ListExpenseAccounts(r.Context(), tid.String())
	if err != nil {
		h.log.Error("list expense accounts failed", zap.Error(err))
		jsonError(w, "failed to load payment accounts", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// CreateExpenseAccount handles POST /{tenant}/pos/expenses/accounts — proxies treasury's real-
// account creation (bank/mobile_money/cash) so the Add-Expense form's "+ Create account" action
// (shared-ui-lib AccountForm) can add one inline instead of forcing the cashier out to
// treasury-ui first. Raw passthrough — the request/response shapes are treasury's own
// (bank_accounts.go), pos-api doesn't need to interpret them, just forward the body/response.
func (h *PaymentHandler) CreateExpenseAccount(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	resp, cerr := h.treasuryClient.CreateExpenseAccount(r.Context(), tid.String(), body)
	if cerr != nil {
		h.log.Error("create expense account failed", zap.Error(cerr))
		jsonError(w, "failed to create account", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(resp)
}

// PreviewExpenseNumber handles GET /{tenant}/pos/expenses/next-number — proxies treasury's
// document-sequence preview so the Add-Expense form's "Reference No" field can show a live
// placeholder, matching treasury-ui's own document forms.
func (h *PaymentHandler) PreviewExpenseNumber(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	resp, err := h.treasuryClient.PreviewNextExpenseNumber(r.Context(), tid.String())
	if err != nil {
		h.log.Error("preview expense number failed", zap.Error(err))
		jsonError(w, "failed to preview expense number", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// ListExpenseSuppliers handles GET /{tenant}/pos/expenses/suppliers — proxies inventory-api's
// supplier master (the same list Purchase Orders/vendors draw from) so the Add-Expense form's
// "Expense for" field can offer a rich search-select of known suppliers/vendors, in addition to
// free-typing a name. GET is unauthenticated on inventory-api (open for reads — see inventory-api
// router.go), so this never blocks the form even if inventory-api's RBAC would otherwise apply.
func (h *PaymentHandler) ListExpenseSuppliers(w http.ResponseWriter, r *http.Request) {
	tenantSlug := resolveTenantSlug(r, h.client)
	if tenantSlug == "" {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	reqURL := fmt.Sprintf("%s/v1/%s/inventory/suppliers", inventoryURL(), tenantSlug)
	if search := r.URL.Query().Get("search"); search != "" {
		reqURL += "?search=" + url.QueryEscape(search)
	}
	body, err := doInventoryGET(r.Context(), reqURL, "")
	if err != nil {
		h.log.Error("list expense suppliers failed", zap.Error(err))
		jsonError(w, "failed to load suppliers", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// ListTaxCodes handles GET /{tenant}/pos/tax-codes — proxies treasury's tax-code list so the POS
// Settings → Tax tab can show the tenant's treasury-sourced tax codes/rates (the actual source of
// truth for per-item tax). Treasury, not POS, owns these rates; the POS terminal applies each item's
// own enriched tax_rate/tax_inclusive at checkout.
func (h *PaymentHandler) ListTaxCodes(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	codes, err := h.treasuryClient.ListTaxCodes(r.Context(), tid.String())
	if err != nil {
		h.log.Error("list tax codes failed", zap.Error(err))
		jsonError(w, "failed to load tax codes", http.StatusBadGateway)
		return
	}
	if codes == nil {
		codes = []treasury.TaxCodeResponse{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"tax_codes": codes, "total": len(codes)})
}

// ListC2BCandidates handles GET /{tenant}/pos/c2b/payments — proxies the treasury C2B inbox query so
// the cashier can find an unreconciled till/paybill payment to bind to the open sale.
func (h *PaymentHandler) ListC2BCandidates(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	resp, err := h.treasuryClient.ListC2BCandidates(r.Context(), tid.String(), r.URL.RawQuery)
	if err != nil {
		h.log.Error("list c2b candidates failed", zap.Error(err))
		jsonError(w, "failed to query c2b payments", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// SimulateC2BPayment handles POST /{tenant}/pos/c2b/simulate — proxies treasury-api's sandbox-only
// C2B simulation so a cashier testing the POS terminal's C2B matcher can trigger a real (simulated)
// Daraja confirmation without an actual phone/till, using the exact order amount they're testing
// against. treasury-api independently hard-blocks this against a "production" environment
// credential; pos-ui additionally only shows the trigger for the demo tenant.
func (h *PaymentHandler) SimulateC2BPayment(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	var body struct {
		Amount        float64 `json:"amount"`
		Msisdn        string  `json:"msisdn"`
		BillRefNumber string  `json:"bill_ref_number"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if body.Amount <= 0 {
		jsonError(w, "amount must be positive", http.StatusBadRequest)
		return
	}
	msisdn := body.Msisdn
	if msisdn == "" {
		// Safaricom's own publicly documented sandbox test MSISDN — used throughout their Daraja
		// docs/Postman examples for exactly this kind of simulate call. Any valid-format number
		// works for a simulation; this is just a sane default when the caller doesn't supply one.
		msisdn = "254708374149"
	}

	resp, err := h.treasuryClient.SimulateC2BPayment(r.Context(), tid.String(), body.Amount, msisdn, body.BillRefNumber)
	if err != nil {
		h.log.Error("simulate c2b payment failed", zap.Error(err))
		jsonError(w, "failed to simulate c2b payment", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// ClaimC2BPayment handles POST /{tenant}/pos/c2b/payments/{transID}/claim — binds a C2B payment to a sale.
func (h *PaymentHandler) ClaimC2BPayment(w http.ResponseWriter, r *http.Request) {
	tid, terr := parseTenantUUID(r)
	if terr != nil || h.treasuryClient == nil {
		jsonError(w, "tenant context required", http.StatusBadRequest)
		return
	}
	transID := chi.URLParam(r, "transID")
	var body struct {
		POSOrderID string  `json:"pos_order_id"`
		Amount     float64 `json:"amount"`
		TenderID   string  `json:"tender_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	resp, err := h.treasuryClient.ClaimC2BPayment(r.Context(), tid.String(), transID, body.POSOrderID)
	if err != nil {
		// treasury returns 409 when the code doesn't match any unreconciled inbox row or was
		// already claimed — a real business-logic rejection the cashier can act on (re-check the
		// code, or it's already settled), not a gateway/network failure. Surface it as such
		// instead of the generic 502 so the terminal can show an accurate message.
		var httpErr *treasury.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict {
			jsonError(w, "this M-Pesa code was not found or has already been claimed", http.StatusConflict)
			return
		}
		h.log.Error("claim c2b payment failed", zap.Error(err))
		jsonError(w, "failed to claim c2b payment", http.StatusBadGateway)
		return
	}

	// Settle for what the claimed inbox row actually says M-Pesa received, not whatever the client
	// sent — the client's `amount` is only a query hint (used earlier to filter candidates), and
	// trusting it blindly here would let a claim settle for more than the real payment if the two
	// ever diverge (e.g. a customer paying short and a cashier keying the sale total by habit).
	// Falls back to the client-supplied amount only if the claimed row's own amount fails to parse.
	settleAmount := body.Amount
	var claimed struct {
		Amount string `json:"amount"`
	}
	if jerr := json.Unmarshal(resp, &claimed); jerr == nil && claimed.Amount != "" {
		if parsed, perr := strconv.ParseFloat(claimed.Amount, 64); perr == nil && parsed > 0 {
			settleAmount = parsed
		}
	}

	// Settle the POS order with the claimed C2B amount: record a completed payment (reference =
	// M-Pesa TransID) and close the order if it is now fully paid. Best-effort — the treasury bind
	// already succeeded, so a settle error must not fail the claim.
	if body.POSOrderID != "" && settleAmount > 0 && h.paymentSvc != nil {
		if tid, terr := parseTenantUUID(r); terr == nil {
			if orderID, oerr := uuid.Parse(body.POSOrderID); oerr == nil {
				tenderID, _ := uuid.Parse(body.TenderID) // uuid.Nil when not supplied
				// Settle in the order's OWN currency (not a hardcoded assumption) — it's the
				// exact currency the sale itself was created in.
				currency := "KES"
				if ord, oerr2 := h.client.POSOrder.Get(r.Context(), orderID); oerr2 == nil && ord.Currency != "" {
					currency = ord.Currency
				}
				if _, perr := h.paymentSvc.RecordPayment(r.Context(), payments.RecordPaymentRequest{
					TenantID:  tid,
					OrderID:   orderID,
					TenderID:  tenderID,
					Amount:    settleAmount,
					Currency:  currency,
					Reference: transID,
				}); perr != nil {
					h.log.Error("c2b: settle order failed after claim", zap.String("trans_id", transID), zap.Error(perr))
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

// resolveTenantSlug resolves the tenant slug from JWT claims, httpware context, or the local Tenant
// table (PIN JWT fallback) — the same precedence used by GetGateways/RecordExpense.
func (h *PaymentHandler) resolveTenantSlug(r *http.Request) string {
	tenantSlug := ""
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		tenantSlug = claims.GetTenantSlug()
	}
	if tenantSlug == "" {
		tenantSlug = httpware.GetTenantSlug(r.Context())
	}
	if tenantSlug == "" && h.client != nil {
		if tid, parseErr := parseTenantUUID(r); parseErr == nil {
			if t, lookupErr := h.client.Tenant.Get(r.Context(), tid); lookupErr == nil {
				tenantSlug = t.Slug
			}
		}
	}
	return tenantSlug
}

// ListBanks proxies the Paystack bank list for a country via treasury S2S so the receipt
// payment-display bank can be verified before saving (accurate "how to pay" on receipts).
func (h *PaymentHandler) ListBanks(w http.ResponseWriter, r *http.Request) {
	if h.treasuryClient == nil {
		http.Error(w, `{"error":"bank verification not configured"}`, http.StatusServiceUnavailable)
		return
	}
	tenantSlug := chi.URLParam(r, "tenantID")
	raw, err := h.treasuryClient.ListBanks(r.Context(), tenantSlug, chi.URLParam(r, "country"))
	if err != nil {
		http.Error(w, `{"error":"failed to load banks"}`, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// ResolveBankAccount proxies Paystack account name-enquiry via treasury S2S.
func (h *PaymentHandler) ResolveBankAccount(w http.ResponseWriter, r *http.Request) {
	if h.treasuryClient == nil {
		http.Error(w, `{"error":"bank verification not configured"}`, http.StatusServiceUnavailable)
		return
	}
	tenantSlug := chi.URLParam(r, "tenantID")
	raw, err := h.treasuryClient.ResolveAccount(r.Context(), tenantSlug, r.URL.Query().Get("account_number"), r.URL.Query().Get("bank_code"))
	if err != nil {
		http.Error(w, `{"error":"failed to verify account"}`, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// S2SRecheckOrderCompletion handles POST /api/v1/s2s/{tenant}/orders/{orderNumber}/recheck-completion.
// Internal ops recovery tool (INTERNAL_SERVICE_KEY-gated, see router.go's S2S group): re-evaluates
// whether an order's completed payments now cover its total and, if so, drives it through the
// real completion path (status transition, pos.sale.finalized publish for treasury GL/inventory
// backflush/eTIMS, receipt enqueue, commissions, table release) — the same thing a normal payment
// submission does. Needed when an order's total was corrected out-of-band (e.g. a data fix for a
// stuck order) after the completion check already failed once against a wrong total, since nothing
// else re-triggers it for an order that's already at $0 outstanding.
func (h *PaymentHandler) S2SRecheckOrderCompletion(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(chi.URLParam(r, "tenant"))
	if err != nil {
		jsonError(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	orderNumber := chi.URLParam(r, "orderNumber")
	order, err := h.client.POSOrder.Query().
		Where(posorder.TenantID(tid), posorder.OrderNumber(orderNumber)).
		Only(r.Context())
	if err != nil {
		jsonError(w, "order not found", http.StatusNotFound)
		return
	}
	if err := h.paymentSvc.RecheckCompletion(r.Context(), tid, order.ID); err != nil {
		h.log.Error("s2s recheck-completion failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	updated, err := h.client.POSOrder.Get(r.Context(), order.ID)
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{
		"order_id":     updated.ID,
		"order_number": updated.OrderNumber,
		"status":       updated.Status,
		"paid_total":   updated.PaidTotal,
		"total_amount": updated.TotalAmount,
	})
}

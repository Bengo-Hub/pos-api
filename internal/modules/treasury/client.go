// Package treasury provides an S2S client for the treasury-api.
// All calls use the shared INTERNAL_SERVICE_KEY via X-API-Key header (never per-service keys).
package treasury

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client is a thin S2S client for treasury-api payment operations.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

// NewClient creates a treasury S2S client.
func NewClient(serviceURL, internalServiceKey string, timeout time.Duration) *Client {
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		baseURL: serviceURL,
		apiKey:  internalServiceKey,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

// EtimsFiscal is treasury's fiscalisation evidence for a transmitted document — the data
// the "KRA TIMS Details" block on ETR receipts prints.
type EtimsFiscal struct {
	KraPin        string `json:"kra_pin"`
	BranchID      string `json:"branch_id"`
	DeviceSerial  string `json:"device_serial"`
	ReceiptNo     string `json:"receipt_no"`
	CuInvoiceNo   string `json:"cu_invoice_no"`
	InternalData  string `json:"internal_data"`
	Signature     string `json:"signature"`
	InvcNo        int64  `json:"invc_no"`
	QRURL         string `json:"qr_url"`
	TransmittedAt string `json:"transmitted_at"`
}

// GetEtimsFiscal fetches the fiscal evidence for a transmitted POS sale by its order id —
// the PULL/backfill path used when the etims.invoice_transmitted event was missed, so
// receipts never silently print without their fiscal identity. 404 (not fiscalised yet)
// returns nil, nil.
func (c *Client) GetEtimsFiscal(ctx context.Context, tenantSlug, orderID string) (*EtimsFiscal, error) {
	fullURL := fmt.Sprintf("%s/api/v1/s2s/%s/etims-fiscal/pos_sale/%s", c.baseURL, tenantSlug, orderID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("treasury: get etims fiscal: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("treasury: get etims fiscal: status %d", resp.StatusCode)
	}
	var out EtimsFiscal
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("treasury: decode etims fiscal: %w", err)
	}
	return &out, nil
}

// SignPOSSaleItem mirrors one line of the pos.sale.finalized payload for synchronous signing.
type SignPOSSaleItem struct {
	SKU string `json:"sku"`
	// ItemType is the inventory catalog type (GOODS, SERVICE, RECIPE, VOUCHER, INGREDIENT,
	// EQUIPMENT). Treasury uses it when a first sale registers the item at KRA, so a GOODS item
	// registers as a stock item (itemTyCd 2) rather than a service. Blank when the POS catalog
	// projection has not cached the type yet; treasury then falls back to a service.
	ItemType         string  `json:"item_type,omitempty"`
	Name             string  `json:"name"`
	Quantity         float64 `json:"quantity"`
	UnitPrice        float64 `json:"unit_price"`
	TotalPrice       float64 `json:"total_price"`
	TaxCodeID        string  `json:"tax_code_id,omitempty"`
	TaxKRACode       string  `json:"tax_kra_code,omitempty"`
	TaxRate          float64 `json:"tax_rate,omitempty"`
	TaxAmount        float64 `json:"tax_amount,omitempty"`
	PriceIncludesTax bool    `json:"price_includes_tax"`
	// PaidGross is what the customer paid for the line after its share of the order discount;
	// TaxAmount is then the VAT in that amount (orders.OrderDiscountVAT). Unset with no discount.
	PaidGross float64 `json:"paid_gross,omitempty"`
}

// SignPOSSaleTender mirrors one settled tender of the sale so treasury declares the real KRA
// pmtTyCd (card/mobile/cash) on the ETR receipt.
type SignPOSSaleTender struct {
	Type   string  `json:"type"`
	Amount float64 `json:"amount"`
}

// SignPOSSaleRequest is the body for POST /api/v1/s2s/{tenant}/etims/sign-pos-sale — the same
// shape as the pos.sale.finalized event so the synchronous and async signing paths are identical.
type SignPOSSaleRequest struct {
	OrderID     string  `json:"order_id"`
	OrderNumber string  `json:"order_number"`
	TotalAmount float64 `json:"total_amount"`
	Currency    string  `json:"currency"`
	// OutletID is the selling outlet so treasury signs the sale under that branch's eTIMS device
	// (multi-branch fiscalisation). Omitted → treasury uses the tenant main/default device.
	OutletID string            `json:"outlet_id,omitempty"`
	Items    []SignPOSSaleItem `json:"items"`
	// SellingScheme + Tenders carry the mode(s) of payment (credit/card/mobile/cash) so the ETR
	// receipt's pmtTyCd is the real instrument rather than a blanket cash. Omitted → 01 Cash.
	SellingScheme string              `json:"selling_scheme,omitempty"`
	Tenders       []SignPOSSaleTender `json:"tenders,omitempty"`
}

// SignPOSSale signs a POS sale synchronously at checkout and returns its fiscal evidence, so the
// terminal can print an eTIMS-signed ETR receipt immediately instead of waiting for the background
// worker. Returns (nil, nil) when the tenant isn't eTIMS-activated (nothing to sign — print a plain
// receipt). Returns an error on transport / 5xx failure so the caller falls back to the async
// pos.sale.finalized path. Idempotent: treasury returns the existing fiscal record for a sale it has
// already signed.
func (c *Client) SignPOSSale(ctx context.Context, tenantSlug string, req SignPOSSaleRequest) (*EtimsFiscal, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/etims/sign-pos-sale", c.baseURL, tenantSlug)
	fi, err := doRequest[EtimsFiscal](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
	if err != nil {
		return nil, err
	}
	if fi == nil || fi.ReceiptNo == "" { // {"signed": false} — tenant not activated
		return nil, nil
	}
	return fi, nil
}

// GetSettlementMethods proxies the online methods a settlement form may offer this tenant (raw JSON passthrough).
func (c *Client) GetSettlementMethods(ctx context.Context, tenantSlug string) (json.RawMessage, error) {
	return c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/gateways/settlement-methods", c.baseURL, tenantSlug))
}

// ListBanks proxies the treasury S2S Paystack bank list for a country (raw JSON passthrough).
func (c *Client) ListBanks(ctx context.Context, tenantSlug, country string) (json.RawMessage, error) {
	if country == "" {
		country = "kenya"
	}
	return c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/gateways/banks/%s", c.baseURL, tenantSlug, country))
}

// ResolveAccount proxies the treasury S2S Paystack account name-enquiry (raw JSON passthrough).
func (c *Client) ResolveAccount(ctx context.Context, tenantSlug, accountNumber, bankCode string) (json.RawMessage, error) {
	return c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/gateways/resolve-account?account_number=%s&bank_code=%s",
		c.baseURL, tenantSlug, url.QueryEscape(accountNumber), url.QueryEscape(bankCode)))
}

// ListQuotations proxies the treasury S2S quotation list (raw JSON passthrough) for the POS
// "Quotation" transactions tab. Supports status/from/to/limit/page query params.
func (c *Client) ListQuotations(ctx context.Context, tenantSlug, rawQuery string) (json.RawMessage, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/quotations", c.baseURL, tenantSlug)
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	return c.getRaw(ctx, u)
}

// GetQuotation proxies the treasury S2S quotation detail (raw JSON passthrough) — pos
// surfaces render the SAME document treasury-ui manages.
func (c *Client) GetQuotation(ctx context.Context, tenantSlug, quotationID string) (json.RawMessage, error) {
	return c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/quotations/%s", c.baseURL, tenantSlug, url.PathEscape(quotationID)))
}

// UpdateQuotation proxies a PUT/PATCH quotation update (raw body passthrough) to treasury's
// S2S UpdateQuotation — the exact handler treasury-ui edits through, so validation and
// draft-only rules stay identical.
func (c *Client) UpdateQuotation(ctx context.Context, tenantSlug, quotationID, method string, body []byte) (json.RawMessage, error) {
	if method != http.MethodPatch {
		method = http.MethodPut
	}
	return c.rawRequest(ctx, method, fmt.Sprintf("%s/api/v1/s2s/%s/quotations/%s", c.baseURL, tenantSlug, url.PathEscape(quotationID)), body)
}

// QuotationAction proxies a quotation lifecycle action (send | accept | decline | cancel)
// to treasury's S2S routes — same handlers treasury-ui's action menu calls.
func (c *Client) QuotationAction(ctx context.Context, tenantSlug, quotationID, action string) (json.RawMessage, error) {
	return c.rawRequest(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/s2s/%s/quotations/%s/%s", c.baseURL, tenantSlug, url.PathEscape(quotationID), url.PathEscape(action)), nil)
}

// rawRequest performs an arbitrary-method S2S call with an optional raw JSON body and
// returns the raw response (passthrough proxying — pos never reshapes treasury documents).
func (c *Client) rawRequest(ctx context.Context, method, fullURL string, body []byte) (json.RawMessage, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("treasury: %s %s status %d: %s", method, fullURL, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

// ReferenceCheckResponse is treasury's answer on a manual payment code.
type ReferenceCheckResponse struct {
	Used    bool   `json:"used"`
	Message string `json:"message"`
}

// CheckPaymentReference asks treasury whether a manual mobile money code already settled a payment
// of this tenant anywhere treasury knows of (an invoice, an ordering order, another POS sale).
// GET /api/v1/s2s/{tenant}/payments/reference-check. The caller bounds it with its own deadline.
func (c *Client) CheckPaymentReference(ctx context.Context, tenantSlug, ref, method string) (*ReferenceCheckResponse, error) {
	q := url.Values{"ref": {ref}, "method": {method}}
	raw, err := c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/payments/reference-check?%s", c.baseURL, url.PathEscape(tenantSlug), q.Encode()))
	if err != nil {
		return nil, err
	}
	var out ReferenceCheckResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("treasury: decode reference check: %w", err)
	}
	return &out, nil
}

// SalesTarget returns the revenue planned in treasury's budgets for the days from..to (YYYY-MM-DD,
// both included), net of VAT; 0 when nothing is planned. An empty outletID means the whole business.
func (c *Client) SalesTarget(ctx context.Context, tenantSlug, outletID, from, to string) (float64, error) {
	q := url.Values{"from": {from}, "to": {to}}
	if outletID != "" {
		q.Set("outlet_id", outletID)
	}
	raw, err := c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/budgets/sales-target?%s", c.baseURL, url.PathEscape(tenantSlug), q.Encode()))
	if err != nil {
		return 0, err
	}
	var out struct {
		Target float64 `json:"target,string"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, fmt.Errorf("treasury: read the sales target: %w", err)
	}
	return out.Target, nil
}

func (c *Client) getRaw(ctx context.Context, fullURL string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("treasury: %s status %d", fullURL, resp.StatusCode)
	}
	return json.RawMessage(body), nil
}

// CreateIntentRequest is the body for POST /api/v1/{tenant}/payments/intents.
type CreateIntentRequest struct {
	SourceService string         `json:"source_service"` // always "pos"
	ReferenceID   string         `json:"reference_id"`   // pos_order UUID
	ReferenceType string         `json:"reference_type"` // "pos_order"
	Amount        float64        `json:"amount"`
	Currency      string         `json:"currency"`
	PaymentMethod string         `json:"payment_method"` // "cash", "pending", etc.
	Description   string         `json:"description,omitempty"`
	CustomerEmail string         `json:"customer_email,omitempty"`
	CustomerPhone string         `json:"customer_phone,omitempty"`
	OutletID      string         `json:"outlet_id,omitempty"` // outlet context for per-outlet gateway config resolution
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// IntentResponse is the response from POST /api/v1/s2s/{tenant}/payments/intents.
// Amount is string because treasury serializes decimal.Decimal as a quoted JSON string.
// IntentID is the primary field; ID is kept as fallback for non-S2S endpoints that return "id".
type IntentResponse struct {
	IntentID      string `json:"intent_id"` // primary: S2S create endpoint returns this
	ID            string `json:"id"`        // fallback: other treasury endpoints return this
	Status        string `json:"status"`
	PaymentMethod string `json:"payment_method"`
	Amount        string `json:"amount"`
	Currency      string `json:"currency"`
	InitiateURL   string `json:"initiate_url,omitempty"` // treasury-built public URL for payment initiation
}

// ResolvedID returns IntentID if non-empty, falling back to ID.
// The S2S create endpoint returns "intent_id"; other endpoints return "id".
func (r *IntentResponse) ResolvedID() string {
	if r.IntentID != "" {
		return r.IntentID
	}
	return r.ID
}

// InitiateRequest is the body for POST /api/v1/{tenant}/payments/intents/{id}/initiate.
type InitiateRequest struct {
	PaymentMethod string         `json:"payment_method"`
	Phone         string         `json:"phone,omitempty"`
	ReturnURL     string         `json:"return_url,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// InitiateResponse is the response from POST /api/v1/{tenant}/payments/intents/{id}/initiate.
type InitiateResponse struct {
	Status            string `json:"status"`
	CheckoutRequestID string `json:"checkout_request_id,omitempty"`
	AuthorizationURL  string `json:"authorization_url,omitempty"`
	Reference         string `json:"reference,omitempty"`
}

// RefundRequest is the body for POST /api/v1/s2s/{tenant}/refunds.
// Treasury reverses revenue+VAT, credits the chosen channel account, reverses COGS, and is
// idempotent on the return id (reference_id). The tax_amount/cost fields let treasury reverse the
// exact VAT and Cost-of-Goods-Sold posted at sale time (cost triggers the restock/COGS reversal).
type RefundRequest struct {
	SourceService string `json:"source_service"` // "pos"
	ReferenceID   string `json:"reference_id"`   // pos_return UUID
	ReferenceType string `json:"reference_type"` // "pos_return"
	// Reference is the human return number (RET-…) treasury shows on customer statements
	// instead of the raw return UUID.
	Reference          string  `json:"reference,omitempty"`
	OriginalIntentID   string  `json:"original_intent_id,omitempty"` // original payment intent if known
	Amount             float64 `json:"amount"`
	TaxAmount          float64 `json:"tax_amount,omitempty"` // VAT portion of the refunded lines (reversed)
	Cost               float64 `json:"cost,omitempty"`       // COGS of returned goods → triggers restock/COGS reversal
	Currency           string  `json:"currency"`
	Reason             string  `json:"reason"`
	RefundChannel      string  `json:"refund_channel,omitempty"`      // cash|mpesa|bank|cheque|store_credit|offset_invoice
	CrmContactID       string  `json:"crm_contact_id,omitempty"`      // CRM contact of the original buyer, when known
	CustomerIdentifier string  `json:"customer_identifier,omitempty"` // phone fallback so store-credit nets a phone-keyed AR row
	CustomerName       string  `json:"customer_name,omitempty"`
	CustomerEmail      string  `json:"customer_email,omitempty"`
	// OutletID, OriginalOrderID and Lines let treasury raise the credit note for a fiscalised sale
	// and send it to KRA as a refund on the original branch. Leave them empty for a sale that was
	// never fiscalised: the credit note then stays a record only document.
	OutletID        string       `json:"outlet_id,omitempty"`
	OriginalOrderID string       `json:"original_order_id,omitempty"`
	Lines           []RefundLine `json:"lines,omitempty"`
	// ExchangeCredit is the part of Amount that pays for an exchange's replacement order instead of
	// going back to the customer. Treasury parks it in exchange clearing, which the replacement
	// sale's exchange_credit tender draws down; only the rest goes out through RefundChannel.
	ExchangeCredit float64 `json:"exchange_credit,omitempty"`
}

// RefundLine is one returned or reversed line. UnitPrice is the price before tax.
type RefundLine struct {
	ItemSKU     string  `json:"item_sku,omitempty"`
	Description string  `json:"description"`
	Unit        string  `json:"unit,omitempty"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	TaxCode     string  `json:"tax_code,omitempty"`
	TaxRate     float64 `json:"tax_rate"`
}

// RefundResponse is the response from POST /api/v1/s2s/{tenant}/refunds
// Amount is string because treasury serializes decimal.Decimal as a quoted JSON string.
type RefundResponse struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

// CreateRefund calls POST /api/v1/s2s/{tenantSlug}/refunds on treasury-api.
// idempotencyKey (the pos_return id) is sent as the Idempotency-Key header so a network retry
// can't double-refund; treasury is also idempotent on reference_id. Pass "" to skip the header.
func (c *Client) CreateRefund(ctx context.Context, tenantSlug, idempotencyKey string, req RefundRequest) (*RefundResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/refunds", c.baseURL, tenantSlug)
	extraHeaders := map[string]string{}
	if idempotencyKey != "" {
		extraHeaders["Idempotency-Key"] = idempotencyKey
	}
	return doRequestWithHeaders[RefundResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, extraHeaders, req)
}

// SaleEditGLRequest is the body for POST /api/v1/s2s/{tenant}/pos/sale-edits — posts
// incremental GL/AR for a NON-fiscalized POS Edit-Sale in-place increase. ReferenceID is the
// edit id (a fresh id minted per edit), NEVER the order id — the original sale's own postings
// already permanently claim that reference. No eTIMS side effect.
type SaleEditGLRequest struct {
	ReferenceID   string  `json:"reference_id"`
	OrderID       string  `json:"order_id"`
	OrderNumber   string  `json:"order_number,omitempty"`
	OutletID      string  `json:"outlet_id,omitempty"`
	SellingScheme string  `json:"selling_scheme"` // cash | credit | mixed
	Amount        float64 `json:"amount"`
	TaxAmount     float64 `json:"tax_amount,omitempty"`
	CostAmount    float64 `json:"cost_amount,omitempty"`
	CashAmount    float64 `json:"cash_amount,omitempty"`
	CreditAmount  float64 `json:"credit_amount,omitempty"`
	Currency      string  `json:"currency,omitempty"`
	CrmContactID  string  `json:"crm_contact_id,omitempty"`
	// CustomerIdentifier(phone) is the AR fallback key; CustomerName is for the journal entry.
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
	CustomerName       string `json:"customer_name,omitempty"`
	UserID             string `json:"user_id,omitempty"`
	Description        string `json:"description,omitempty"`
}

// SaleEditGLResponse reports what PostSaleEditGL did.
type SaleEditGLResponse struct {
	JournalEntryID string `json:"journal_entry_id,omitempty"`
	Status         string `json:"status"`
}

// PostSaleEditGL calls POST /api/v1/s2s/{tenantSlug}/pos/sale-edits — the incremental
// GL/AR posting for a non-fiscalized Edit-Sale in-place increase.
func (c *Client) PostSaleEditGL(ctx context.Context, tenantSlug string, req SaleEditGLRequest) (*SaleEditGLResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/pos/sale-edits", c.baseURL, tenantSlug)
	return doRequest[SaleEditGLResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// CreditSaleRequest is the body for POST /api/v1/s2s/{tenant}/ar/credit-sale.
type CreditSaleRequest struct {
	// CrmContactID is the canonical AR key (the marketflow CRM contact of the selected customer).
	// customer_identifier (phone) is a fallback so treasury can resolve/backfill a legacy phone-keyed
	// row; sending both makes the credit sale, its returns and its opening balance net on ONE row.
	CrmContactID       string `json:"crm_contact_id,omitempty"`
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
	CustomerName       string `json:"customer_name,omitempty"`
	POSOrderID         string `json:"pos_order_id,omitempty"`
	// OutletID is the sale's own outlet — the credit sale demonstrably happened at one specific
	// outlet, so the resulting AR-reclass GL entry should be attributable to it too, even though
	// the customer's aggregate CustomerBalance stays tenant-wide (their debt is owed to the
	// business as a whole, not to one branch — collapsing multiple outlets' debts into one running
	// balance is correct; losing which outlet EXTENDED each slice of credit is not).
	OutletID string `json:"outlet_id,omitempty"`
	// Reference is the human invoice number (POS-…) treasury shows on customer statements
	// instead of the raw order UUID.
	Reference string  `json:"reference,omitempty"`
	Amount    float64 `json:"amount"`
	Currency  string  `json:"currency"`
	// UserID is the cashier/manager (global auth-service user id) who rang the sale — treasury
	// records them as the journal entry's creator ("Recorded By").
	UserID string `json:"user_id,omitempty"`
	// SkipARReclass is true when this credit sale is part of a FRESH order finalize — the
	// pos.sale.finalized event (selling_scheme=credit/mixed) posts Dr AR/Cr Revenue for it via the
	// subscriber, so treasury must NOT also post the legacy Dr AR/Cr Cash "reclass" here (that
	// double-posted AR — see the 2026-07-25 GL integrity fix). false ONLY for close-on-account of
	// an ALREADY-completed cash sale, where the subscriber posted Dr Cash and the reclass is the
	// correct (and only) way to move that cash into AR.
	SkipARReclass bool `json:"skip_ar_reclass,omitempty"`
}

// CreditSaleResponse is the treasury customer-balance row returned after posting a credit sale.
type CreditSaleResponse struct {
	ID         string `json:"id"`
	BalanceDue string `json:"balance_due"`
	Currency   string `json:"currency"`
	// CreditPeriodDays is the customer's configured payment period — pos-api uses it to stamp
	// the order's payment_due_date so the All-Sales "Overdue" filter can find late credit sales.
	CreditPeriodDays *int `json:"credit_period_days,omitempty"`
	// StoreCreditBalance is the customer's stored credit AS OF right after this sale posted —
	// used to net available store credit into the fresh debt just created (see
	// payments.recordCreditSale's ApplyStoreCredit composition).
	StoreCreditBalance string `json:"store_credit_balance"`
}

// RecordCreditSale posts a POS on-account ("credit sale") charge to the customer's AR balance in
// treasury. Treasury enforces the customer's credit limit and returns an error if it would be exceeded.
func (c *Client) RecordCreditSale(ctx context.Context, tenantSlug string, req CreditSaleRequest) (*CreditSaleResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/ar/credit-sale", c.baseURL, tenantSlug)
	return doRequest[CreditSaleResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// CreditTermsResponse is a treasury customer-balance row. Decimal fields arrive as quoted
// strings (treasury serializes decimal.Decimal that way). Mirrors arpa.CustomerBalanceDTO's
// fields the POS credit card / customer chip need — do not narrow this further; a prior
// narrower version silently dropped store_credit_balance/opening_balance/outstanding_debit via
// plain encoding/json decode, breaking both the customer-balance display and the "Apply Credit"
// tender's availability check (both read these fields).
type CreditTermsResponse struct {
	CrmContactID     string `json:"crm_contact_id,omitempty"`
	CustomerName     string `json:"customer_name,omitempty"`
	BalanceDue       string `json:"balance_due"`
	CreditLimit      string `json:"credit_limit,omitempty"`
	CreditPeriodDays *int   `json:"credit_period_days,omitempty"`
	Currency         string `json:"currency"`
	// OpeningBalance is the AR balance carried in at onboarding (nil = never set).
	OpeningBalance string `json:"opening_balance,omitempty"`
	// StoreCreditBalance is the customer's currently-DRAWABLE stored credit (money the
	// business owes them, e.g. from a return issued as store credit) — tracked independently
	// of BalanceDue. Always >= 0.
	StoreCreditBalance string `json:"store_credit_balance"`
	// OutstandingDebit is max(0, BalanceDue) — what the customer owes the business.
	OutstandingDebit string `json:"outstanding_debit"`
	OverdueAmount    string `json:"overdue_amount,omitempty"`
}

// GetCreditTerms fetches a customer's AR balance + credit terms from treasury over S2S.
// contactIDOrIdentifier is the CRM contact UUID (preferred) or the phone identifier.
// identifierFallback is an OPTIONAL second key (typically the phone) sent alongside a resolved
// crm_contact_id — same fallback ARPaymentRequest/ApplyToDebtRequest carry (see their own doc
// comments): a customer's balance row can predate a CRM contact getting linked for their phone,
// so a crm-only lookup can come back as an all-zero "no AR row" response — which is exactly how a
// customer's real store credit went invisible on the POS terminal despite genuinely having some.
// Pass "" when there is nothing to fall back to (e.g. contactIDOrIdentifier is already the phone).
func (c *Client) GetCreditTerms(ctx context.Context, tenantSlug, contactIDOrIdentifier, identifierFallback string) (*CreditTermsResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/credit-terms", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	if identifierFallback != "" {
		u += "?customer_identifier=" + url.QueryEscape(identifierFallback)
	}
	return doRequest[CreditTermsResponse](ctx, c.httpClient, http.MethodGet, u, c.apiKey, nil)
}

// NOTE: credit terms are WRITTEN only from the treasury Customers page (treasury-ui →
// treasury-api PATCH /ar/customers/{id}/credit-terms). The old S2S SetCreditTerms proxy
// method was removed with the duplicate POS credit-terms editor.

// ApplyCreditRequest is the body for POST /api/v1/s2s/{tenant}/ar/customers/{key}/apply-credit —
// drawing down a customer's EXISTING stored credit against a NEW sale, as a checkout tender.
type ApplyCreditRequest struct {
	Amount     float64 `json:"amount"`
	POSOrderID string  `json:"pos_order_id,omitempty"`
	Reference  string  `json:"reference,omitempty"`
	UserID     string  `json:"user_id,omitempty"`
	// CustomerIdentifier is an OPTIONAL fallback key sent ALONGSIDE the URL's contactIDOrIdentifier
	// — same fallback ApplyToDebtRequest/ARPaymentRequest carry (see their own doc comments).
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
}

// ApplyCreditResponse is the updated treasury customer-balance row.
type ApplyCreditResponse struct {
	ID         string `json:"id"`
	BalanceDue string `json:"balance_due"`
	Currency   string `json:"currency"`
}

// ApplyCustomerCredit draws down a customer's EXISTING stored credit against a NEW sale — the
// inverse-direction sibling of RecordCreditSale, which only ever CREATES a debt. Treasury enforces
// the available-credit cap (rejects if amount exceeds it); pos-api never duplicates that check.
func (c *Client) ApplyCustomerCredit(ctx context.Context, tenantSlug, contactIDOrIdentifier string, req ApplyCreditRequest) (*ApplyCreditResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/apply-credit", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	return doRequest[ApplyCreditResponse](ctx, c.httpClient, http.MethodPost, u, c.apiKey, req)
}

// ApplyToDebtRequest is the body for POST /api/v1/s2s/{tenant}/ar/customers/{key}/apply-to-debt —
// netting a customer's EXISTING stored credit against their OWN outstanding debit (the debit must
// already exist; used right after RecordCreditSale to net a fresh credit sale's debt down by any
// available store credit — see payments.recordCreditSale).
type ApplyToDebtRequest struct {
	Amount    float64 `json:"amount"`
	Reference string  `json:"reference,omitempty"`
	UserID    string  `json:"user_id,omitempty"`
	// CustomerIdentifier is an OPTIONAL fallback key sent ALONGSIDE the URL's contactIDOrIdentifier
	// — set this to the customer's phone whenever contactIDOrIdentifier is a resolved CRM contact
	// UUID, so treasury can find the customer's balance via EITHER key. Same fallback ARPaymentRequest
	// carries (see its own doc comment / creditSettlementKey) — a customer's first credit-sale
	// invoice can post phone-only (no CRM contact resolved yet), and a CRM contact linked for that
	// phone LATER means this offset's own resolved crm_contact_id can be one that balance row never
	// had. Without it, the offset fails outright with "no accounts-receivable balance found" even
	// though the correct balance genuinely exists.
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
}

// ApplyToDebtResponse is the updated treasury customer-balance row.
type ApplyToDebtResponse struct {
	ID                 string `json:"id"`
	BalanceDue         string `json:"balance_due"`
	StoreCreditBalance string `json:"store_credit_balance"`
	Currency           string `json:"currency"`
}

// ApplyCustomerCreditToDebt nets EXISTING stored credit against the SAME customer's own
// outstanding debit — the composition primitive that lets a fresh credit sale net down by any
// store credit the business already owed the customer.
func (c *Client) ApplyCustomerCreditToDebt(ctx context.Context, tenantSlug, contactIDOrIdentifier string, req ApplyToDebtRequest) (*ApplyToDebtResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/apply-to-debt", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	return doRequest[ApplyToDebtResponse](ctx, c.httpClient, http.MethodPost, u, c.apiKey, req)
}

// ARPaymentRequest is the body for POST /api/v1/s2s/{tenant}/ar/customers/{key}/payment —
// settling (part of) a customer's on-account debt collected at the till.
type ARPaymentRequest struct {
	Amount        float64 `json:"amount"`
	PaymentMethod string  `json:"payment_method,omitempty"`
	Reference     string  `json:"reference,omitempty"`
	// PaidAt is when the money actually changed hands — nil defaults to now on the treasury
	// side. Lets a backdated till settlement (see credit_settlement.go) carry the same business
	// date into the linked AR receipt instead of drifting by the S2S round-trip time.
	PaidAt *time.Time `json:"paid_at,omitempty"`
	// OutletID is the outlet whose till actually collected this payment — set only when the
	// receipt is tied to a real POS order (credit_settlement.go); empty for a manual Treasury-UI
	// "Receive Payment" with no till/order context, which genuinely has no outlet to attribute.
	OutletID string `json:"outlet_id,omitempty"`
	// SurplusAction, when "store_credit", tells treasury to grant any amount above the
	// customer's outstanding debit as store credit instead of rejecting the payment — see
	// payments.SurplusActionStoreCredit.
	SurplusAction string `json:"surplus_action,omitempty"`
	// CustomerIdentifier is an OPTIONAL fallback key sent ALONGSIDE the URL's contactIDOrIdentifier
	// — set this to the customer's phone whenever contactIDOrIdentifier is a resolved CRM contact
	// UUID, so treasury can find the customer's balance via EITHER key. Needed because a customer's
	// first credit-sale invoice can post phone-only (no CRM contact resolved yet at that moment); if
	// a CRM contact gets linked for that phone LATER, every subsequent settlement resolves a
	// crm_contact_id the original balance row never had, and a URL-path-only lookup can never find
	// it. Confirmed live 2026-09-14 (boi-enterprises, KELVIN PORT) — see creditSettlementKey.
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
}

// ARPaymentResponse is the updated treasury customer-balance row, plus how this specific
// payment was applied (SettledAmount/SurplusAmount — see arpa.RecordARPaymentResult).
type ARPaymentResponse struct {
	ID            string `json:"id"`
	BalanceDue    string `json:"balance_due"`
	Currency      string `json:"currency"`
	SettledAmount string `json:"settled_amount,omitempty"`
	// SurplusAmount is set only when the payment overshot the outstanding debit and was
	// explicitly routed to store credit.
	SurplusAmount string `json:"surplus_amount,omitempty"`
	// ReceiptID addresses this specific receipt in treasury for a later VoidARReceipt call —
	// stashed onto the local POSPayment's own payment_data so a mis-settled credit sale can be
	// corrected via the SAME void tool used for every other manual payment, instead of the old
	// CreateRefund(channel:"cash") call that left AR wrongly reduced.
	ReceiptID string `json:"receipt_id,omitempty"`
}

// RecordARPayment posts a customer AR repayment to treasury (decrements balance_due and posts
// the Dr Cash / Cr AR journal there — pos-api must NOT post any GL for a credit settlement,
// or the receipt would double-post). contactIDOrIdentifier follows the credit-terms convention:
// CRM contact UUID preferred, phone identifier fallback.
func (c *Client) RecordARPayment(ctx context.Context, tenantSlug, contactIDOrIdentifier string, req ARPaymentRequest) (*ARPaymentResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/payment", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	return doRequest[ARPaymentResponse](ctx, c.httpClient, http.MethodPost, u, c.apiKey, req)
}

// ARReceiptResponse is treasury's ar_receipt state after a void.
type ARReceiptResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"` // succeeded | voided
}

// VoidARReceipt reverses a customer AR receipt in treasury (reinstates the debt + reversing
// journal) — the counterpart to RecordARPayment for correcting a credit-settlement recorded
// against the wrong order/amount. contactIDOrIdentifier is unused by the handler (the receipt id
// alone resolves its customer) but kept for URL symmetry with every other /ar/customers/{key}
// route; pass whatever key the original settlement used.
func (c *Client) VoidARReceipt(ctx context.Context, tenantSlug, contactIDOrIdentifier, receiptID, reason string) (*ARReceiptResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/receipts/%s", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier), url.PathEscape(receiptID))
	return doRequest[ARReceiptResponse](ctx, c.httpClient, http.MethodDelete, u, c.apiKey, map[string]string{"reason": reason})
}

// WriteOffDebtRequest is the body for POST /api/v1/s2s/{tenant}/ar/customers/{key}/write-off.
type WriteOffDebtRequest struct {
	Amount    float64 `json:"amount"`
	Reason    string  `json:"reason,omitempty"`
	Reference string  `json:"reference,omitempty"`
}

// WriteOffDebtResponse is the updated treasury customer-balance row.
type WriteOffDebtResponse struct {
	ID         string `json:"id"`
	BalanceDue string `json:"balance_due"`
	Currency   string `json:"currency"`
}

// WriteOffDebt reduces a customer's outstanding debit with NO GL posting — for saledelete's
// non-fiscalised branch, when the deleted sale was settled on account: the sale's own GL entries
// are hard-deleted (ShredLedger), not reversed, so there is nothing to post a Dr-Cash reversal
// against (unlike RecordARPayment, which assumes real cash arrived). Reduce-only, capped
// server-side at the customer's current outstanding debit.
func (c *Client) WriteOffDebt(ctx context.Context, tenantSlug, contactIDOrIdentifier string, req WriteOffDebtRequest) (*WriteOffDebtResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/write-off", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	return doRequest[WriteOffDebtResponse](ctx, c.httpClient, http.MethodPost, u, c.apiKey, req)
}

// PayoutCreditRequest is the body for POST /api/v1/s2s/{tenant}/ar/customers/{key}/payout-credit —
// paying out (part of) a customer's EXISTING stored credit (a negative balance_due) via a real
// channel, independent of any return/sale.
type PayoutCreditRequest struct {
	Amount        float64 `json:"amount"`
	PayoutChannel string  `json:"payout_channel"`
	Reference     string  `json:"reference,omitempty"`
	// CustomerIdentifier is an OPTIONAL fallback key sent ALONGSIDE the URL's contactIDOrIdentifier
	// — same fallback ApplyCreditRequest/ApplyToDebtRequest/ARPaymentRequest carry (see their own
	// doc comments).
	CustomerIdentifier string `json:"customer_identifier,omitempty"`
}

// PayoutCreditResponse is the updated treasury customer-balance row.
type PayoutCreditResponse struct {
	ID         string `json:"id"`
	BalanceDue string `json:"balance_due"`
	Currency   string `json:"currency"`
}

// PayoutCustomerCredit pays out existing stored credit to the customer for real (cash/mpesa/bank/
// cheque) — the standalone counterpart to RecordARPayment, which only ever pays DOWN a positive
// debt. Same key convention: CRM contact UUID preferred, phone identifier fallback.
func (c *Client) PayoutCustomerCredit(ctx context.Context, tenantSlug, contactIDOrIdentifier string, req PayoutCreditRequest) (*PayoutCreditResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ar/customers/%s/payout-credit", c.baseURL, tenantSlug, url.PathEscape(contactIDOrIdentifier))
	return doRequest[PayoutCreditResponse](ctx, c.httpClient, http.MethodPost, u, c.apiKey, req)
}

// QuotationLine is one line on an S2S quotation create. Quantity/UnitPrice go as JSON numbers;
// treasury's decimal.Decimal fields parse them.
type QuotationLine struct {
	Description string  `json:"description"`
	ItemSKU     string  `json:"item_sku,omitempty"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
}

// CreateQuotationRequest is the body for POST /api/v1/s2s/{tenant}/quotations. Dates are ISO strings
// (treasury parses them via its flexible date decoder).
type CreateQuotationRequest struct {
	CrmContactID  string          `json:"crm_customer_id,omitempty"` // treasury field: link the quotation to the selected CRM customer
	CustomerName  string          `json:"customer_name,omitempty"`
	CustomerPhone string          `json:"customer_phone,omitempty"`
	CustomerEmail string          `json:"customer_email,omitempty"`
	QuoteDate     string          `json:"quote_date"`
	ValidUntil    string          `json:"valid_until"`
	Currency      string          `json:"currency,omitempty"`
	Notes         string          `json:"notes,omitempty"`
	ReferenceType string          `json:"reference_type,omitempty"`
	Lines         []QuotationLine `json:"lines"`
}

// QuotationResponse is the treasury quotation returned after creation.
type QuotationResponse struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	TotalAmount string `json:"total_amount"`
}

// CreateQuotation creates a treasury quotation from a pos cart over S2S. Treasury owns quotations;
// pos persists nothing — it keeps only the returned id as a reference.
func (c *Client) CreateQuotation(ctx context.Context, tenantSlug string, req CreateQuotationRequest) (*QuotationResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/quotations", c.baseURL, tenantSlug)
	return doRequest[QuotationResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// InvoiceRef is the minimal treasury invoice returned by GetInvoiceByReference.
type InvoiceRef struct {
	ID            string `json:"id"`
	InvoiceNumber string `json:"invoice_number"`
	Status        string `json:"status"`
}

// GetInvoiceByReference finds a treasury invoice by its (reference_type, reference_id) tuple — used
// to locate the original sale's tax invoice when a return needs a VAT-reversal credit note.
func (c *Client) GetInvoiceByReference(ctx context.Context, tenantSlug, refType, refID string) (*InvoiceRef, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/invoices/by-reference?reference_type=%s&reference_id=%s", c.baseURL, tenantSlug, refType, refID)
	return doRequest[InvoiceRef](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
}

// ShredLedgerResponse reports what treasury physically deleted.
type ShredLedgerResponse struct {
	OrderID               string   `json:"order_id"`
	EntriesDeleted        int      `json:"entries_deleted"`
	ReferenceTypes        []string `json:"reference_types"`
	PaymentIntentsDeleted int      `json:"payment_intents_deleted"`
}

// ShredLedger HARD-DELETES every journal entry (and lines) treasury posted for this order, PLUS
// every payment_intent/payment_transaction/payment_split (a separate table family — matched via
// metadata.entity_id, not reference_id) — used ONLY by saledelete's non-fiscalised branch, after
// pos-api itself has already confirmed (via GetInvoiceByReference) that this sale carries no tax
// invoice. Treasury re-verifies the same thing server-side and refuses (409) if it disagrees —
// never trust the caller alone for a physically irreversible operation. Unlike
// CreateRefund/RaiseReturnCreditNote, this leaves no contra entry; it is the genuine deletion the
// "shred" tool provides.
func (c *Client) ShredLedger(ctx context.Context, tenantSlug, orderID string) (*ShredLedgerResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/pos/orders/%s/shred-ledger", c.baseURL, tenantSlug, orderID)
	return doRequest[ShredLedgerResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, nil)
}

// CreditNoteResponse is the treasury credit note returned after creation.
type CreditNoteResponse struct {
	ID     string `json:"id"`
	Number string `json:"invoice_number"`
	Status string `json:"status"`
}

// ReturnCreditNoteRequest raises the credit note for a returned or reversed POS sale without any
// refund settlement. ReferenceID is the return or reversal id and keys it idempotently.
type ReturnCreditNoteRequest struct {
	ReferenceID     string       `json:"reference_id"`
	Reference       string       `json:"reference,omitempty"`
	OriginalOrderID string       `json:"original_order_id"`
	OutletID        string       `json:"outlet_id,omitempty"`
	CustomerName    string       `json:"customer_name,omitempty"`
	CustomerPhone   string       `json:"customer_phone,omitempty"`
	CrmContactID    string       `json:"crm_contact_id,omitempty"`
	Currency        string       `json:"currency,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Lines           []RefundLine `json:"lines"`
}

// RaiseReturnCreditNote creates the credit note for the returned lines of a fiscalised POS sale and
// queues it for eTIMS (POST /api/v1/s2s/{tenant}/pos/returns/credit-note). Idempotent on
// ReferenceID. A refund that settles money carries the same lines on CreateRefund instead.
func (c *Client) RaiseReturnCreditNote(ctx context.Context, tenantSlug string, req ReturnCreditNoteRequest) (*CreditNoteResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/pos/returns/credit-note", c.baseURL, tenantSlug)
	return doRequest[CreditNoteResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// CreateIntent calls POST /api/v1/s2s/{tenantSlug}/payments/intents on treasury-api.
// The S2S path requires only X-API-Key (INTERNAL_SERVICE_KEY) — no JWT needed.
// idempotencyKey (e.g. order UUID) is sent as Idempotency-Key header to prevent duplicate intents
// on network retries; pass empty string to skip.
func (c *Client) CreateIntent(ctx context.Context, tenantSlug, idempotencyKey string, req CreateIntentRequest) (*IntentResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/payments/intents", c.baseURL, tenantSlug)
	extraHeaders := map[string]string{}
	if idempotencyKey != "" {
		extraHeaders["Idempotency-Key"] = idempotencyKey
	}
	return doRequestWithHeaders[IntentResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, extraHeaders, req)
}

// InitiateIntent calls POST /api/v1/s2s/{tenantSlug}/payments/intents/{intentID}/initiate on treasury-api.
// Used by the pos-api proxy endpoint — treasury's returned initiate_url should be preferred when available.
func (c *Client) InitiateIntent(ctx context.Context, tenantSlug, intentID string, req InitiateRequest) (*InitiateResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/payments/intents/%s/initiate", c.baseURL, tenantSlug, intentID)
	return doRequest[InitiateResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// flexFloat decodes a JSON number OR a numeric string. Treasury serializes decimal fields (e.g. a
// tax rate) as strings ("16"/"16.00"), which broke the previous float64 field with
// "cannot unmarshal string into ... float64". It re-marshals as a plain JSON number.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(string(b), `"`))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = flexFloat(v)
	return nil
}

// TaxCodeResponse is the response from GET /api/v1/s2s/{tenant}/taxes/{code}.
type TaxCodeResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Rate      flexFloat `json:"rate"`
	TaxType   string    `json:"tax_type"`
	KRACode   string    `json:"kra_code"`
	IsDefault bool      `json:"is_default"`
}

// ListTaxCodesResponse wraps the list response from GET /api/v1/s2s/{tenant}/taxes.
type ListTaxCodesResponse struct {
	TaxCodes []TaxCodeResponse `json:"tax_codes"`
	Total    int               `json:"total"`
}

// GetTaxCode fetches a single TaxCode by code string from treasury-api S2S.
// Returns nil, nil when not found (404).
func (c *Client) GetTaxCode(ctx context.Context, tenantSlug, code string) (*TaxCodeResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/taxes/%s", c.baseURL, tenantSlug, code)
	resp, err := doRequest[TaxCodeResponse](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		// Treat 404 as "not found" — return nil without error so callers can fall back
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return resp, nil
}

// ListTaxCodes fetches all active tax codes for a tenant from treasury-api S2S.
func (c *Client) ListTaxCodes(ctx context.Context, tenantSlug string) ([]TaxCodeResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/taxes", c.baseURL, tenantSlug)
	resp, err := doRequest[ListTaxCodesResponse](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return resp.TaxCodes, nil
}

// TaxProfileResponse is the VAT-active switch from GET /api/v1/s2s/{tenant}/tax-profile.
type TaxProfileResponse struct {
	VATActive      bool   `json:"vat_active"`
	VATRegistered  bool   `json:"vat_registered"`
	EtimsActivated bool   `json:"etims_activated"`
	KraPin         string `json:"kra_pin"`
	// TaxSettings is the tenant's central tax setup (treasury tax settings): how a till rounds the
	// amount payable (round_off none, nearest or up, to round_off_step shillings).
	TaxSettings struct {
		RoundOff     string  `json:"round_off"`
		RoundOffStep float64 `json:"round_off_step"`
	} `json:"tax_settings"`
}

// GetTaxProfile fetches the tenant's VAT-active switch from treasury-api S2S.
func (c *Client) GetTaxProfile(ctx context.Context, tenantSlug string) (*TaxProfileResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/tax-profile", c.baseURL, tenantSlug)
	return doRequest[TaxProfileResponse](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
}

// PublicGatewaysResponse is the flat {mpesa,paystack,wallet,cod,complimentary} shape the POS UI consumes.
type PublicGatewaysResponse struct {
	MPesa         bool `json:"mpesa"`
	Paystack      bool `json:"paystack"`
	Wallet        bool `json:"wallet"`
	COD           bool `json:"cod"`
	Complimentary bool `json:"complimentary"`
	// PayHero is its own gateway (treasury 2026-10-05), like Paystack: one tender that opens the
	// PayHero modal on the pay page. PayHeroMethods are its rails in the sale's currency
	// (mpesa, payhero_offline, airtel_money, mtn_momo, payhero_momo, payhero_card, payhero_bank).
	PayHero        bool     `json:"payhero"`
	PayHeroMethods []string `json:"payhero_methods"`
	// MPesaC2B: Daraja backs M-Pesa, so a customer's direct till payment can be matched. MPesa is
	// Daraja only now, so this equals MPesa; kept for older terminals.
	MPesaC2B bool `json:"mpesa_c2b"`
}

// treasuryGatewaysWire is treasury's ACTUAL response shape for GET /api/v1/pay/{tenant}/gateways:
// the active gateways come back as a STRING ARRAY ({"gateways":["paystack","mpesa","cod"]}). The flat
// boolean fields are kept too so we still work if treasury ever switches to returning booleans.
type treasuryGatewaysWire struct {
	Gateways []string `json:"gateways"`
	// PayHeroMethods are the rails of the "payhero" gateway (treasury 2026-10-05).
	PayHeroMethods []string `json:"payhero_methods"`
	MPesa          bool     `json:"mpesa"`
	Paystack       bool     `json:"paystack"`
	Wallet         bool     `json:"wallet"`
	COD            bool     `json:"cod"`
	Complimentary  bool     `json:"complimentary"`
}

// GetPublicGateways fetches the active payment gateways for a tenant from the treasury public endpoint
// (no auth on treasury side) and maps them to the flat booleans the POS UI consumes.
//
// BUGFIX: treasury returns {"gateways":["paystack","mpesa","cod"]} (an array), NOT flat booleans.
// Decoding that straight into PublicGatewaysResponse yielded all-false, which silently hid EVERY online
// gateway (M-Pesa, Paystack/Card, Wallet) in the POS payment modal even when the tenant had enabled
// them. We now decode the array (and tolerate the flat form) and derive the flags from it.
//
// currency (the outlet's) lets treasury ask the tenant's PayHero account which rails exist in that
// currency's country (e.g. MTN and Airtel for UGX); empty keeps treasury's default.
func (c *Client) GetPublicGateways(ctx context.Context, tenantSlug, currency string) (*PublicGatewaysResponse, error) {
	url := fmt.Sprintf("%s/api/v1/pay/%s/gateways", c.baseURL, tenantSlug)
	if cur := strings.ToUpper(strings.TrimSpace(currency)); len(cur) == 3 {
		url += "?currency=" + cur
	}
	wire, err := doRequest[treasuryGatewaysWire](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	out := &PublicGatewaysResponse{
		MPesa: wire.MPesa, Paystack: wire.Paystack, Wallet: wire.Wallet, COD: wire.COD, Complimentary: wire.Complimentary,
	}
	for _, g := range wire.Gateways {
		switch strings.ToLower(strings.TrimSpace(g)) {
		case "mpesa", "mpesa_paybill", "mpesa_till":
			out.MPesa = true // Daraja: PayHero's M-Pesa comes back under payhero
		case "paystack", "card":
			out.Paystack = true
		case "wallet":
			out.Wallet = true
		case "cod":
			out.COD = true
		case "complimentary":
			out.Complimentary = true
		case "payhero":
			out.PayHero = true
		}
	}
	if out.PayHero {
		out.PayHeroMethods = wire.PayHeroMethods
	}
	out.MPesaC2B = out.MPesa
	return out, nil
}

// PaymentOptionsResponse is treasury's resolved payment ladder for one context
// (GET /api/v1/pay/{tenant}/payment-options). Primary holds the live online gateways in order
// (paystack, payhero, mpesa for Daraja). Ladder holds the fallback steps offered when an online
// attempt fails or is slow (payhero_offline, mpesa_manual); it is empty when Primary is empty.
// Standalone holds the steps the till may show on their own, which is mpesa_manual when no online
// gateway is live or when the tenant asked for it.
type PaymentOptionsResponse struct {
	Context        string   `json:"context"`
	Primary        []string `json:"primary"`
	Ladder         []string `json:"ladder"`
	Standalone     []string `json:"standalone"`
	PayHeroMethods []string `json:"payhero_methods"`
	Version        string   `json:"version"`
	Source         string   `json:"source"`
}

// GetPaymentOptions fetches the tenant's resolved payment ladder for a context (pos, invoice,
// ordering, subscription) from treasury's public endpoint. currency is the outlet's, as for
// GetPublicGateways.
func (c *Client) GetPaymentOptions(ctx context.Context, tenantSlug, paymentContext, currency string) (*PaymentOptionsResponse, error) {
	q := url.Values{}
	q.Set("context", paymentContext)
	if cur := strings.ToUpper(strings.TrimSpace(currency)); len(cur) == 3 {
		q.Set("currency", cur)
	}
	endpoint := fmt.Sprintf("%s/api/v1/pay/%s/payment-options?%s", c.baseURL, tenantSlug, q.Encode())
	out, err := doRequest[PaymentOptionsResponse](ctx, c.httpClient, http.MethodGet, endpoint, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	if out.Primary == nil {
		out.Primary = []string{}
	}
	if out.Ladder == nil {
		out.Ladder = []string{}
	}
	if out.Standalone == nil {
		out.Standalone = []string{}
	}
	return out, nil
}

// CurrencyInfo mirrors treasury's SupportedCurrencies() entry shape.
type CurrencyInfo struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	Symbol        string `json:"symbol"`
	DecimalPlaces int    `json:"decimal_places"`
}

// ListCurrenciesResponse is treasury's GET /currencies response shape.
type ListCurrenciesResponse struct {
	Currencies []CurrencyInfo `json:"currencies"`
}

// ConvertCurrencyResponse is treasury's GET /exchange-rates/convert response shape.
type ConvertCurrencyResponse struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Amount    string `json:"amount"`
	Converted string `json:"converted"`
}

// ListSupportedCurrencies fetches the platform's supported ISO 4217 currency list from treasury
// over S2S — backs the pos-ui outlet-currency picker so it never drifts from treasury's list.
func (c *Client) ListSupportedCurrencies(ctx context.Context, tenantSlug string) (*ListCurrenciesResponse, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/currencies", c.baseURL, tenantSlug)
	return doRequest[ListCurrenciesResponse](ctx, c.httpClient, http.MethodGet, u, c.apiKey, nil)
}

// ConvertCurrency converts amount from one currency to another via treasury's centralized
// exchange-rate service (KES-pivoted — see currency.Service.GetCurrentRate) — backs the pos-ui
// currency-change confirmation modal's live-rate summary.
func (c *Client) ConvertCurrency(ctx context.Context, tenantSlug, from, to, amount string) (*ConvertCurrencyResponse, error) {
	q := url.Values{}
	q.Set("from", from)
	q.Set("to", to)
	q.Set("amount", amount)
	u := fmt.Sprintf("%s/api/v1/s2s/%s/exchange-rates/convert?%s", c.baseURL, tenantSlug, q.Encode())
	return doRequest[ConvertCurrencyResponse](ctx, c.httpClient, http.MethodGet, u, c.apiKey, nil)
}

// PayoutRequest is the body for POST /api/v1/{tenant}/payouts/disburse.
type PayoutRequest struct {
	EntityType   string  `json:"entity_type"` // "staff"
	EntityID     string  `json:"entity_id"`   // staff member user_id or UUID
	Amount       float64 `json:"amount"`
	Currency     string  `json:"currency"`
	Reference    string  `json:"reference"`
	Reason       string  `json:"reason"`
	PayoutMethod string  `json:"payout_method"` // "mpesa_b2c" | "paystack_bank" | "cash"
	Recipient    struct {
		Name          string `json:"name"`
		Phone         string `json:"phone,omitempty"`
		AccountNumber string `json:"account_number,omitempty"`
		AccountName   string `json:"account_name,omitempty"`
	} `json:"recipient"`
}

// PayoutResponse is the response from POST /api/v1/{tenant}/payouts/disburse.
type PayoutResponse struct {
	PayoutID  string `json:"payout_id"`
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

// DisbursePayout calls POST /api/v1/{tenantSlug}/payouts/disburse on treasury-api.
func (c *Client) DisbursePayout(ctx context.Context, tenantSlug string, req PayoutRequest) (*PayoutResponse, error) {
	url := fmt.Sprintf("%s/api/v1/%s/payouts/disburse", c.baseURL, tenantSlug)
	return doRequest[PayoutResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// InsuranceCoverage mirrors treasury's ent.PatientCoverage — a patient's payer link, resolved
// at checkout before an insurance-tender sale can be split.
type InsuranceCoverage struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id"`
	PlanID     string `json:"plan_id,omitempty"`
	MemberID   string `json:"member_id"`
}

// ListPatientCoverages fetches every active payer link for a patient (S2S,
// GET /api/v1/s2s/{tenant}/insurance/coverages?patient_id_number=...) — the checkout screen's
// payer picker for a prescription-linked sale.
func (c *Client) ListPatientCoverages(ctx context.Context, tenantSlug, patientIDNumber string) ([]InsuranceCoverage, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/insurance/coverages?patient_id_number=%s", c.baseURL, tenantSlug, url.QueryEscape(patientIDNumber))
	resp, err := doRequest[struct {
		Data []InsuranceCoverage `json:"data"`
	}](ctx, c.httpClient, http.MethodGet, u, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// InsuranceEligibilityResult is the (possibly estimated) co-pay/eligibility outcome — treasury
// falls back to the provider's default_copay_percent/fixed when the insurer connector call
// fails or none is configured, so checkout always has some estimate to show.
type InsuranceEligibilityResult map[string]any

// CheckInsuranceEligibility calls treasury's eligibility-check S2S endpoint (which itself calls
// the insurer's configured connector, or falls back to the provider default) so the cashier can
// show an estimated co-pay before collecting payment.
func (c *Client) CheckInsuranceEligibility(ctx context.Context, tenantSlug, providerID string, fields map[string]string) (InsuranceEligibilityResult, error) {
	u := fmt.Sprintf("%s/api/v1/s2s/%s/insurance/eligibility-check", c.baseURL, tenantSlug)
	body := map[string]any{"provider_id": providerID, "fields": fields}
	resp, err := doRequest[struct {
		Data InsuranceEligibilityResult `json:"data"`
	}](ctx, c.httpClient, http.MethodPost, u, c.apiKey, body)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// HTTPError preserves the upstream status code from a treasury call so callers can distinguish a
// real business-logic rejection (404 not found, 409 conflict) from a genuine gateway/network
// failure instead of collapsing every non-2xx response into the same generic 502. The message
// format is kept identical to the old inline fmt.Errorf so isNotFound's string matching below
// still works unchanged for existing callers that only check the error text.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("treasury: upstream error %d: %s", e.StatusCode, e.Body)
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return len(err.Error()) > 0 && (contains(err.Error(), "404") || contains(err.Error(), "not found"))
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsStr(s, substr))
}

func containsStr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// doRequest performs an authenticated JSON request and decodes the response.
func doRequest[T any](ctx context.Context, client *http.Client, method, url, apiKey string, body any) (*T, error) {
	return doRequestWithHeaders[T](ctx, client, method, url, apiKey, nil, body)
}

// doRequestWithHeaders is like doRequest but accepts additional headers.
func doRequestWithHeaders[T any](ctx context.Context, client *http.Client, method, url, apiKey string, extraHeaders map[string]string, body any) (*T, error) {
	var req *http.Request
	var err error
	if body != nil {
		b, merr := json.Marshal(body)
		if merr != nil {
			return nil, fmt.Errorf("treasury: marshal request: %w", merr)
		}
		req, err = http.NewRequestWithContext(ctx, method, url, bytes.NewReader(b))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	} else {
		req, err = http.NewRequestWithContext(ctx, method, url, http.NoBody)
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: build request: %w", err)
	}
	req.Header.Set("X-API-Key", apiKey)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("treasury: request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("treasury: read response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}

	var result T
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("treasury: decode response: %w", err)
	}
	return &result, nil
}

// ExpenseRequest is the body for POST /api/v1/s2s/{tenant}/expenses (register "Add Expense").
type ExpenseRequest struct {
	ExpenseNumber string  `json:"expense_number,omitempty"` // "Reference No" (treasury autogenerates when empty)
	CategoryID    string  `json:"category_id,omitempty"`
	Description   string  `json:"description"`
	Amount        float64 `json:"amount"`
	TaxAmount     float64 `json:"tax_amount,omitempty"`
	Currency      string  `json:"currency,omitempty"`
	ExpenseDate   string  `json:"expense_date,omitempty"`
	ReceiptURL    string  `json:"receipt_url,omitempty"`
	VendorID      string  `json:"vendor_id,omitempty"` // "Expense for", when a vendor is selected
	// AccountID is the GL expense-classification leaf — deliberately left unset by pos-api's own
	// caller (the till UI has no such concept beyond CategoryID; treasury auto-resolves the debit
	// account from the category's own default). Kept on the wire for a future caller that does
	// know a specific leaf. NOT the payment source — see PaidFromAccountID for that.
	AccountID string `json:"account_id,omitempty"`
	// PaidFromAccountID is the REAL bank/mobile-money/cash account (treasury bank_accounts id,
	// not a chart-of-accounts id) the money actually left — required for a register expense
	// (treasury rejects a create-and-settle call with neither this nor a tenant default
	// resolvable). Previously this request only had AccountID, reused for both the classification
	// leg and the settlement leg — the two postings against the SAME account net to zero, so no
	// real expense was ever recognized and that account's balance never reflected the payment.
	PaidFromAccountID string         `json:"paid_from_account_id,omitempty"`
	CostCenterID      string         `json:"cost_center_id,omitempty"` // optional cost-center dimension
	OutletID          string         `json:"outlet_id,omitempty"`
	SubmittedBy       string         `json:"submitted_by,omitempty"`
	SourceService     string         `json:"source_service,omitempty"`
	Metadata          map[string]any `json:"metadata,omitempty"` // payment_method, paid_on, payment_note, expense_for, tax_rate
}

// ExpenseResponse is the created expense returned by treasury (subset).
type ExpenseResponse struct {
	ID            string `json:"id"`
	ExpenseNumber string `json:"expense_number"`
	Status        string `json:"status"`
}

// RecordExpense posts a register expense to treasury over S2S (X-API-Key).
func (c *Client) RecordExpense(ctx context.Context, tenantSlug string, req ExpenseRequest) (*ExpenseResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/expenses", c.baseURL, tenantSlug)
	return doRequest[ExpenseResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

// ListExpenseCategories fetches the tenant's expense categories from treasury over S2S, to populate
// the "Expense Category" dropdown on the POS Add-Expense form. Returns the raw treasury envelope
// ({"categories":[...],"total":n}) for passthrough.
func (c *Client) ListExpenseCategories(ctx context.Context, tenantSlug string) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/expense-categories", c.baseURL, tenantSlug)
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// ListExpenseAccounts fetches the tenant's chart of accounts from treasury over S2S, to populate
// the "Payment Account" dropdown on the POS Add-Expense form. Returns the raw treasury envelope
// ({"accounts":[...],"total":n}) for passthrough.
func (c *Client) ListExpenseAccounts(ctx context.Context, tenantSlug string) (json.RawMessage, error) {
	// Real bank_accounts, not the chart of accounts: a picked id is sent back as
	// paid_from_account_id, which treasury resolves as a financial-account lookup
	// (ledger.ResolveCashCode/FindFinancialAccountLedgerCode) — a ChartOfAccount id there
	// silently falls through to a fallback account instead of the one actually picked. Same
	// endpoint CreateExpenseAccount below already creates into.
	url := fmt.Sprintf("%s/api/v1/s2s/%s/bank-accounts", c.baseURL, tenantSlug)
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// CreateExpenseAccount creates a real, ledger-linked financial account (bank/mobile_money/cash)
// in treasury over S2S — backs the POS Add-Expense form's "+ Create account" inline action
// (shared-ui-lib's AccountForm). Raw passthrough (pos-api doesn't need to interpret the payload
// or response shape, both already defined by treasury's bank_accounts.go) rather than mirroring
// a typed struct pos-api has no other use for. Returns the created account's raw JSON.
func (c *Client) CreateExpenseAccount(ctx context.Context, tenantSlug string, body json.RawMessage) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/bank-accounts", c.baseURL, tenantSlug)
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodPost, url, c.apiKey, body)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// PreviewNextExpenseNumber fetches a live "next number" preview (e.g. "EXP-260710-000123") from
// treasury's document-sequence service, to show as a placeholder on the POS Add-Expense form's
// "Reference No" field — the same server-authoritative sequence treasury-ui's own document forms
// preview. Display-only: never sent as the actual number (pos-api leaves reference_no empty when
// the cashier doesn't override it, letting treasury assign the real number atomically on create).
func (c *Client) PreviewNextExpenseNumber(ctx context.Context, tenantSlug string) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/document-sequences/expense/preview", c.baseURL, tenantSlug)
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// ListC2BCandidates queries unreconciled M-Pesa C2B inbox payments from treasury (raw passthrough of
// the cashier's query params: shortCode, amount, billRef, since, status).
func (c *Client) ListC2BCandidates(ctx context.Context, tenantSlug, rawQuery string) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/c2b/payments", c.baseURL, tenantSlug)
	if rawQuery != "" {
		url += "?" + rawQuery
	}
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodGet, url, c.apiKey, nil)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// ClaimC2BPayment atomically binds a C2B payment to a POS order in the treasury inbox.
func (c *Client) ClaimC2BPayment(ctx context.Context, tenantSlug, transID, posOrderID string) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/c2b/payments/%s/claim", c.baseURL, tenantSlug, transID)
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodPost, url, c.apiKey, map[string]string{"pos_order_id": posOrderID})
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// C2BAccountRoute registers a paybill account reference with treasury. A C2B confirmation carrying
// it on one of the tenant's own paybills is announced back (treasury.c2b.payment_routed) instead
// of waiting in the inbox for a cashier.
type C2BAccountRoute struct {
	AccountRef    string `json:"account_ref"`
	Shortcode     string `json:"shortcode,omitempty"`
	SourceService string `json:"source_service"`
	ReferenceType string `json:"reference_type"`
	ReferenceID   string `json:"reference_id"`
	Status        string `json:"status,omitempty"` // "" (active) | disabled
}

// UpsertC2BAccountRoute registers or updates a route (S2S).
func (c *Client) UpsertC2BAccountRoute(ctx context.Context, tenantSlug string, route C2BAccountRoute) error {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/c2b/account-routes", c.baseURL, tenantSlug)
	_, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodPost, url, c.apiKey, route)
	return err
}

// SimulateC2BPayment triggers treasury-api's sandbox-only C2B simulation (Safaricom's own
// "Simulate C2B Payment" API) — lets a cashier test the POS terminal's C2B matcher without a real
// phone, since sandbox shortcodes don't exist on the production M-Pesa network. treasury-api
// hard-blocks this against a "production" environment credential, so it's safe to expose even if a
// real tenant's frontend somehow called it (pos-ui gates the button to the demo tenant only, but
// this is the actual safety net).
func (c *Client) SimulateC2BPayment(ctx context.Context, tenantSlug string, amount float64, msisdn, billRefNumber string) (json.RawMessage, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/gateways/mpesa/simulate-c2b", c.baseURL, tenantSlug)
	body := map[string]any{
		"amount":          amount,
		"msisdn":          msisdn,
		"bill_ref_number": billRefNumber,
	}
	resp, err := doRequest[json.RawMessage](ctx, c.httpClient, http.MethodPost, url, c.apiKey, body)
	if err != nil {
		return nil, err
	}
	return *resp, nil
}

// COGSBackfillRequest is the body for POST /api/v1/s2s/{tenant}/pos/cogs-backfill — see
// ledger.go's S2SPostRecipeCOGSBackfill on the treasury side.
type COGSBackfillRequest struct {
	ReferenceID string  `json:"reference_id"` // the historical POS order id
	Amount      float64 `json:"amount"`       // the missing recipe cost for that order
	Currency    string  `json:"currency,omitempty"`
	Description string  `json:"description,omitempty"`
	OutletID    string  `json:"outlet_id,omitempty"`
}

// COGSBackfillResponse reports whether PostCOGS actually created a new entry (false = a
// "cogs_recipe_backfill" entry already existed for this order — idempotent no-op).
type COGSBackfillResponse struct {
	Posted bool            `json:"posted"`
	Entry  json.RawMessage `json:"entry"`
}

// PostCOGSBackfill posts one historical order's missing recipe COGS. Called once per qualifying
// order by the recipe-COGS backfill job (platform-owner only) — see pos_cogs_backfill.go.
func (c *Client) PostCOGSBackfill(ctx context.Context, tenantSlug string, req COGSBackfillRequest) (*COGSBackfillResponse, error) {
	url := fmt.Sprintf("%s/api/v1/s2s/%s/pos/cogs-backfill", c.baseURL, tenantSlug)
	return doRequest[COGSBackfillResponse](ctx, c.httpClient, http.MethodPost, url, c.apiKey, req)
}

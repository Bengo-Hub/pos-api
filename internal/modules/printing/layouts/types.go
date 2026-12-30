// Package layouts is the single home of every printable receipt layout (HTML + PDF).
// The registry (registry.go) defines the available layouts; render.go dispatches a
// canonical Receipt to the selected layout's renderer. The ESC/POS thermal bytes live in
// the parent printing package (they are layout-independent — thermal hardware output is
// one fixed 32-column format), but read from the same printing.ReceiptView snapshot.
package layouts

import (
	"html"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/modules/printing"
	"github.com/bengobox/pos-service/internal/modules/saletax"
)

// Line is a single line item on the receipt.
type Line struct {
	SKU        string  `json:"sku"`
	Name       string  `json:"name"`
	Quantity   float64 `json:"quantity"`
	UnitPrice  float64 `json:"unit_price"`
	TotalPrice float64 `json:"total_price"`
	// Choices are the chosen options under the item, one line per kind ("Wet fry", "With: Chips").
	Choices []string `json:"choices,omitempty"`
}

// PaymentMethods carries the "HOW TO PAY" payment display info shown at the bottom of receipts.
type PaymentMethods struct {
	MpesaPaybill      string `json:"mpesa_paybill,omitempty"`
	MpesaAccountRef   string `json:"mpesa_account_reference,omitempty"`
	MpesaTill         string `json:"mpesa_till,omitempty"`
	MpesaPochi        string `json:"mpesa_pochi,omitempty"`
	AirtelMoneyNumber string `json:"airtel_money_number,omitempty"`
	MtnMomoNumber     string `json:"mtn_momo_number,omitempty"`
	BankName          string `json:"bank_name,omitempty"`
	BankAccountNumber string `json:"bank_account_number,omitempty"`
	BankAccountName   string `json:"bank_account_name,omitempty"`
}

// Brand is the tenant branding applied to rendered receipts/documents (logo + name).
// Receipts deliberately ignore the brand primary colour for ink — coloured text prints
// faint on thermal/non-colour printers — but it is kept for other document surfaces.
type Brand struct {
	CompanyName  string
	LogoURL      string
	PrimaryColor string
	// Phone/Email — the TENANT's general contact info, used as the receipt's contact-line
	// fallback when the specific outlet/branch has no contact_phones/contact_email of its own
	// configured (most tenants only ever set contact info at the tenant level).
	Phone string
	Email string
}

// Receipt is the full receipt payload rendered by every layout — and, JSON-encoded, the
// receipt API response consumed by pos-ui (which renders the same layouts client-side for
// offline-first printing). One struct, every surface.
type Receipt struct {
	ReceiptNumber string    `json:"receipt_number"`
	OrderNumber   string    `json:"order_number"`
	OutletID      uuid.UUID `json:"outlet_id"`
	OutletName    string    `json:"outlet_name,omitempty"`
	// DisplayName is the resolved business name every layout renders as the receipt HEADER —
	// tenant name by default, or the outlet's own name when the tenant turned that off for a
	// non-HQ outlet (see printing.ReceiptView.DisplayName). Falls back to OutletName when empty
	// (older/unresolved receipts) so no layout ever renders a blank header.
	DisplayName   string `json:"display_name,omitempty"`
	OutletAddress string `json:"outlet_address,omitempty"`
	// Formatted labeled-phone line from the outlet's contact_phones metadata —
	// printed under the address as "Mobile: AIRTEL +2547… · MTN +2567…".
	OutletPhones string `json:"outlet_phones,omitempty"`
	// OutletEmail — the branch's own contact email, falling back to the tenant's general
	// contact_email when the branch hasn't set one (see receipt.go's branding fallback).
	OutletEmail string `json:"outlet_email,omitempty"`
	// BillTo is the customer shown on the receipt: the guest/payer name for M-Pesa / card / online
	// payments (where a real customer is identified), or "Walk-in customer" for cash.
	BillTo      string    `json:"bill_to,omitempty"`
	BillToLabel string    `json:"bill_to_label,omitempty"` // "Customer" | "Paid by"
	IssuedAt    time.Time `json:"issued_at"`
	// Timezone is the outlet's IANA timezone (e.g. "Africa/Nairobi"). The frontend formats
	// issued_at in this zone so the printed time matches the local wall-clock regardless of
	// the device/browser timezone. Server-side HTML already renders issued_at in this zone.
	Timezone       string  `json:"timezone,omitempty"`
	Lines          []Line  `json:"lines"`
	Subtotal       float64 `json:"subtotal"`
	TaxAmount      float64 `json:"tax_amount"`
	DiscountAmount float64 `json:"discount_amount"`
	ChargesTotal   float64 `json:"charges_total,omitempty"`
	// Charges is the named breakdown behind ChargesTotal (packaging/service/shipping…) so the
	// receipt can itemise "Shipping(+)" etc. instead of one opaque charges line.
	Charges       map[string]float64 `json:"charges,omitempty"`
	RoundOff      float64            `json:"round_off,omitempty"`
	TotalAmount   float64            `json:"total_amount"`
	Currency      string             `json:"currency"`
	AmountPaid    float64            `json:"amount_paid"`
	PaymentMethod string             `json:"payment_method"`
	// PaymentDate is when the shown payment settled — retail receipts print it beside the
	// method, e.g. "Cash (14-07-2026)". Omitted for unpaid bills.
	PaymentDate *time.Time `json:"payment_date,omitempty"`
	// BalanceDue = total − paid (positive: still owed / on account; negative: customer credit).
	BalanceDue float64 `json:"balance_due"`
	// CustomerAccountBalance is the customer's OVERALL treasury AR position — distinct from
	// BalanceDue, which is scoped to this one order — shown regardless of this sale's own tender.
	// Omitted (nil) for a walk-in sale or when the balance is exactly zero.
	CustomerAccountBalance      *float64 `json:"customer_account_balance,omitempty"`
	CustomerAccountBalanceLabel string   `json:"customer_account_balance_label,omitempty"`
	AmountTendered              float64  `json:"amount_tendered"`
	ChangeDue                   float64  `json:"change_due"`
	EtimsInvoiceNumber          string   `json:"etims_invoice_number,omitempty"`
	EtimsQRCodeURL              string   `json:"etims_qr_code_url,omitempty"`
	// Fiscal identity for the "KRA TIMS Details" block (mirrors paper ETR receipts).
	// kra_pin prints in the business header; scu_id / cu_inv_no / rcpt_sign in the block.
	EtimsKraPin   string `json:"etims_kra_pin,omitempty"`
	EtimsScuID    string `json:"etims_scu_id,omitempty"`
	EtimsCuInvNo  string `json:"etims_cu_inv_no,omitempty"`
	EtimsRcptSign string `json:"etims_rcpt_sign,omitempty"`
	// EtimsInternalData is KRA's control-unit internal data (intrlData) — printed dash-chunked
	// alongside the signature (spec §6.23.6).
	EtimsInternalData string `json:"etims_internal_data,omitempty"`
	// EtimsQRPNG is the verification QR rendered server-side as a data: URI so every
	// surface (HTML/PDF/client print) embeds a real scannable image — etims_qr_code_url
	// is a KRA verification LINK, not an image.
	EtimsQRPNG     string          `json:"etims_qr_png,omitempty"`
	PaymentMethods *PaymentMethods `json:"payment_methods,omitempty"`
	// Configurable receipt/printer settings sourced from the outlet's POS settings.
	ReceiptHeader string  `json:"receipt_header,omitempty"`
	ReceiptFooter string  `json:"receipt_footer,omitempty"`
	VatEnabled    bool    `json:"vat_enabled"`
	VatRate       float64 `json:"vat_rate,omitempty"`
	// VatSummary is the VAT in the sale by rate, on what was paid (printing.ReceiptView.VatSummary).
	VatSummary []saletax.RateRow `json:"vat_summary,omitempty"`
	PaperWidth string            `json:"paper_width,omitempty"`
	ServedBy   string            `json:"served_by,omitempty"`
	// UseCase is the outlet's use case ("retail", "hospitality", …). Kept for retail-specific
	// content (barcode, Amount Paid line); layout selection is driven by Layout, not UseCase.
	UseCase string `json:"use_case,omitempty"`
	// Layout is the RESOLVED receipt layout id (registry.go) the receipt should render with —
	// the outlet's receipt_format setting resolved through layouts.Resolve. pos-ui branches on
	// this (falling back to a thermal layout when absent, e.g. old offline-cached payloads).
	Layout string `json:"layout,omitempty"`
	// ShowLogo mirrors the Receipt & Printing "show logo" setting (default true).
	ShowLogo bool `json:"show_logo"`
	// BarcodePNG is a Code 128 barcode of BarcodeValue as a data: URI — computed ONCE
	// (ReceiptView.FiscalBarcodeValue via the handler) so every surface (ESC/POS, server
	// HTML/PDF, client print) renders identical bars for identical data.
	BarcodePNG string `json:"barcode_png,omitempty"`
	// BarcodeValue is the human-readable text under the barcode (and the value it encodes):
	// the eTIMS CU Invoice Number once fiscalised, else the POS order number for retail.
	BarcodeValue string `json:"barcode_value,omitempty"`
	// Platform-owner (Codevertex) advertisement lines printed at the very bottom of the receipt,
	// and whether they should render at all (platform default + per-tenant override).
	ProviderFooterLead    string `json:"provider_footer_lead,omitempty"`
	ProviderFooterContact string `json:"provider_footer_contact,omitempty"`
	ShowProviderFooter    bool   `json:"show_provider_footer"`
	// IsReturn marks this as a refund/return document rather than a sale — renderers swap
	// "TOTAL"→"REFUND TOTAL" and show OriginalOrderNumber instead of the usual order-number framing.
	IsReturn bool `json:"is_return,omitempty"`
	// OriginalOrderNumber is the order number this return/refund is against (only set when IsReturn).
	OriginalOrderNumber string `json:"original_order_number,omitempty"`
	// IsCopy marks a reprint (printing.ReceiptView.IsCopy). Thermal layouts print the COPY banner
	// at the top and bottom, A4 layouts draw a diagonal COPY watermark, and the KRA receipt label
	// reads CS or CC. The fiscal fields above stay the original's.
	IsCopy bool `json:"is_copy,omitempty"`
}

// kraReceiptLabel is the KRA receipt label (NS, NC, CS or CC) every layout prints in its
// "KRA TIMS Details" block.
func kraReceiptLabel(rec Receipt) string {
	return printing.KRAReceiptLabel(rec.IsCopy, rec.IsReturn)
}

// totalLabel is the grand-total row label every layout prints: "TOTAL" on a sale,
// "REFUND TOTAL" on a return/refund document. suffix lets a layout keep its own
// punctuation (the A4 sheet renders "TOTAL:").
func totalLabel(rec Receipt, suffix string) string {
	if rec.IsReturn {
		return "REFUND TOTAL" + suffix
	}
	return "TOTAL" + suffix
}

// returnAgainstLine is the "Return against Order #1234" note every layout prints next to the
// document number on a return/refund receipt, so the refund is always traceable back to the
// sale it reverses. "" when this isn't a return (or the original number is unknown).
func returnAgainstLine(rec Receipt) string {
	if !rec.IsReturn || rec.OriginalOrderNumber == "" {
		return ""
	}
	return "Return against Order #" + rec.OriginalOrderNumber
}

// escape escapes user-configured text (header/footer/item names) before embedding it in
// receipt HTML, preventing layout breakage or injection from settings values.
func escape(s string) string { return html.EscapeString(s) }

// Escape is the exported form for other packages sharing receipt/menu HTML generation.
func Escape(s string) string { return escape(s) }

// FetchLogo best-effort resolves a logo/menu image (PNG/JPG/GIF) to its bytes + fpdf image type via
// the shared cache.FetchLogo — the single resolver shared by every service. It handles a hosted URL
// as well as an inline base64 data: URI (http.Get cannot fetch a data: URI, which silently dropped
// inline logos), and sniffs the image type from the ACTUAL BYTES, not the HTTP Content-Type — logos
// are frequently mislabeled (a JPEG uploaded as "logo.png"), and fpdf rejects a declared-type/real-
// bytes mismatch with "not a PNG buffer", poisoning the whole document. Returns nil on any failure.
func FetchLogo(url string) ([]byte, string) {
	return sharedcache.FetchLogo(url)
}

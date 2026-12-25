// Package orders provides the order service layer for POS operations.
// It encapsulates business logic for order creation, tax/discount calculation,
// and order lifecycle management that was previously hardcoded in handlers.
package orders

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/kdsstation"
	"github.com/bengobox/pos-service/internal/ent/kdsticket"
	entmodifier "github.com/bengobox/pos-service/internal/ent/modifier"
	entmodifiergroup "github.com/bengobox/pos-service/internal/ent/modifiergroup"
	entoutlet "github.com/bengobox/pos-service/internal/ent/outlet"
	entoutletsetting "github.com/bengobox/pos-service/internal/ent/outletsetting"
	entoverride "github.com/bengobox/pos-service/internal/ent/poscatalogoverride"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posorderline"
	enttenant "github.com/bengobox/pos-service/internal/ent/tenant"
	"github.com/bengobox/pos-service/internal/modules/documents"
	kdsmod "github.com/bengobox/pos-service/internal/modules/kds"
	"github.com/bengobox/pos-service/internal/modules/kdsroute"
	"github.com/bengobox/pos-service/internal/modules/orderchannel"
	"github.com/bengobox/pos-service/internal/modules/outletpolicy"
	"github.com/bengobox/pos-service/internal/modules/printing"
	"github.com/bengobox/pos-service/internal/modules/tableseat"
	"github.com/bengobox/pos-service/internal/platform/events"
	"github.com/bengobox/pos-service/internal/shorttoken"
)

// OrderStatus defines valid order states.
const (
	StatusDraft          = "draft"
	StatusOpen           = "open"
	StatusPendingPayment = "pending_payment" // all KDS tickets served; awaiting cashier payment
	StatusCompleted      = "completed"
	StatusCancelled      = "cancelled"
	StatusRefunded       = "refunded"
	StatusVoided         = "voided"
	// StatusAwaitingAcceptance holds an online order the outlet has not accepted yet (manual order
	// acceptance): it rings in the online-orders queue with Accept / Reject and gets no KDS tickets
	// or kitchen chits until accepted (see ReleaseHeldOrder).
	StatusAwaitingAcceptance = "awaiting_acceptance"
)

// lineIsNonBillable reports whether an order line is flagged free-of-charge: the POS
// catalog marks non-billable items (inventory Item.non_billable) and complimentary
// accompaniments, and the till carries the flag in the line metadata.
func lineIsNonBillable(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	for _, key := range []string{"non_billable", "complimentary", "is_complimentary"} {
		switch v := meta[key].(type) {
		case bool:
			if v {
				return true
			}
		case string:
			if strings.EqualFold(v, "true") {
				return true
			}
		}
	}
	return false
}

// ErrInvalidOrderSubtype is returned when an order create carries an order_subtype outside
// the schema enum. Handlers map it to a 400 (it used to surface as an opaque 500).
var ErrInvalidOrderSubtype = errors.New("invalid order_subtype")

// ErrInvalidBusinessDate is returned when CreateOrder's optional admin/manager backdate-at-entry
// field fails parseAndValidateEffectiveDate (malformed, future, or too far in the past). Handlers
// map it to a 400 with the wrapped message, mirroring ErrInvalidOrderSubtype.
var ErrInvalidBusinessDate = errors.New("invalid business_date")

// validOrderSubtypes mirrors the posorder.OrderSubtype enum values. "draft" is deliberately
// absent — it is an order STATUS, not a subtype (legacy clients send it from Save as Draft).
var validOrderSubtypes = map[string]struct{}{
	"dine_in": {}, "takeaway": {}, "room_service": {}, "delivery": {}, "bar_tab": {}, "retail": {},
	// service_job: a services job order (printing, garage, laundry) that goes through production
	// and is paid at collection. Opens like a kitchen order so the production board gets tickets.
	"service_job": {},
}

// validTransitions defines allowed status transitions.
var validTransitions = map[string][]string{
	// draft → completed is required for retail orders that skip the "open" stage.
	StatusDraft: {StatusOpen, StatusPendingPayment, StatusCompleted, StatusCancelled, StatusVoided},
	StatusOpen:  {StatusPendingPayment, StatusCompleted, StatusCancelled, StatusVoided},
	// A held online order is either accepted (opened) or rejected/cancelled.
	StatusAwaitingAcceptance: {StatusOpen, StatusCancelled, StatusVoided},
	StatusPendingPayment:     {StatusCompleted, StatusCancelled, StatusVoided},
	StatusCompleted:          {StatusRefunded},
	StatusCancelled:          {},
	StatusRefunded:           {},
	StatusVoided:             {},
}

// CreateOrderRequest holds the input for creating a POS order.
type CreateOrderRequest struct {
	TenantID   uuid.UUID
	TenantSlug string // used for treasury S2S tax lookups
	OutletID   uuid.UUID
	DeviceID   uuid.UUID
	UserID     uuid.UUID
	// ServedByUserID is who is credited with SERVING this sale — distinct from UserID (who
	// created this DB row). Defaults to UserID when zero (the historical behavior for every
	// normal order). Callers set it explicitly when finalizing a resumed-and-modified draft as a
	// NEW order, so the sale still credits the original drafter instead of silently reassigning
	// to whoever happens to finish it (see sell/add/page.tsx's supersede-on-modify flow).
	ServedByUserID uuid.UUID
	OrderNumber    string
	// ClientReference is the offline device's local id (uuid). When set, CreateOrder is
	// get-or-create on it, making replayed offline sales idempotent.
	ClientReference string
	// OfflineCreatedAt is the device-clock time the sale was rung up (offline). Optional.
	OfflineCreatedAt *time.Time
	Currency         string
	Lines            []OrderLineInput
	Metadata         map[string]any
	OrderSubtype     string // dine_in | takeaway | room_service | delivery | bar_tab | retail; defaults to "dine_in"
	TableID          string // UUID of the table (hospitality dine-in); stored in metadata (no DB column yet)
	CustomerPhone    string // loyalty auto-earn — stored on order, forwarded in pos.sale.finalized
	CustomerName     string
	DiscountAmount   float64 // order-level discount (e.g. loyalty redemption) applied before total_amount
	// OrderTaxAmount is a manager/admin order-level tax adjustment ADDED on top of the per-line
	// tax (quick-edit "Edit Order Tax"). Folds into tax_total; the edit is recorded in
	// metadata.order_tax for receipts/audit.
	OrderTaxAmount float64
	// Charges are additional order-level costs (keys: packaging, service, shipping) that
	// increase total_amount. Sum lands in charges_total; breakdown in metadata.charges.
	Charges map[string]float64
	// Source marks where the sale originated: "pos_terminal" (default) or "back_office"
	// (the back-office Add Sale flow). Drives the All-Sales Sources filter + POS-only list.
	Source string
	// BusinessDate lets an admin/manager backdate a sale AT ENTRY time — e.g. ringing up a sale
	// that actually happened yesterday (a missed sale, an offline recovery) under its real day
	// instead of today, without needing the separate retroactive MoveOrderDate tool afterward.
	// "YYYY-MM-DD"; empty = report under created_at as today (the default for every ordinary
	// sale). Parsed/bounded the same way MoveOrderDate's newDateStr is (see
	// parseAndValidateEffectiveDate). The caller (handler) is responsible for the
	// pos.orders.manage permission check before forwarding a non-empty value here.
	BusinessDate string
	// SkipAutoDiscounts disables the automatic happy-hour / negotiated-meal evaluation. Set for
	// orders priced elsewhere (online orders arrive with the price the customer already paid or
	// was quoted), so the POS record never re-discounts that bill.
	SkipAutoDiscounts bool
	// HoldForAcceptance creates the order in StatusAwaitingAcceptance: no KDS tickets and no
	// kitchen chits until the outlet accepts it (ReleaseHeldOrder).
	HoldForAcceptance bool
}

// OrderLineInput represents a single line item in an order.
type OrderLineInput struct {
	CatalogItemID    uuid.UUID
	SKU              string
	Name             string
	Category         string // Item category name; drives KDS station routing (kitchen vs bar)
	Quantity         float64
	UnitPrice        float64
	TotalPrice       float64
	TaxStatus        string         // "taxable", "exempt", "zero_rated"
	TaxCodeID        string         // Treasury TaxCode.code (e.g. "VAT-16"); empty = use service default
	PriceIncludesTax bool           // True if UnitPrice is VAT-inclusive
	TaxRate          *float64       // VAT % the till applied (treasury-enriched catalog); nil = not provided
	CourseNumber     int            // 0=fire immediately, 1=Starter, 2=Main, 3=Dessert (0 = default)
	Metadata         map[string]any // notes, serial numbers, etc. (raw modifier selection also lands here — see Modifiers)
	// Modifiers are the resolved {group,option,price} selections for this line (parsed by the
	// HTTP handler from metadata.modifiers). Persisted as POSLineModifier rows alongside the
	// line so pos.sale.finalized has real data to hand inventory-api for stock deduction —
	// previously this information only ever reached the generic Metadata JSON blob and was
	// never turned into a structured row anywhere.
	Modifiers []LineModifierInput
}

// LineModifierInput is one selected modifier option to persist against an order line.
// GroupID/GroupName aren't stored (POSLineModifier has no group column) but are accepted so
// the handler can decode the full wire payload without a lossy partial struct.
type LineModifierInput struct {
	GroupID         string
	GroupName       string
	OptionID        uuid.UUID
	OptionName      string
	PriceAdjustment float64
}

// OrderTotals holds calculated totals for an order. The identity
// TotalAmount = Subtotal + TaxTotal - DiscountTotal + ChargesTotal + RoundOff always holds,
// with TotalAmount rounded per the tenant's round-off policy (RoundOffPolicy; the default rounds
// up to a whole shilling, QA: "no decimal points on totals").
type OrderTotals struct {
	Subtotal      decimal.Decimal
	TaxTotal      decimal.Decimal
	DiscountTotal decimal.Decimal
	ChargesTotal  decimal.Decimal
	RoundOff      decimal.Decimal
	TotalAmount   decimal.Decimal
}

// RoundOffPolicy is how the amount payable is rounded, from the tenant's central tax settings
// (treasury tax_settings): Mode "none" (exact to the cent), "nearest" or "up", to Step shillings
// (1, 5 or 10). The till (pos-ui applyRoundOff) applies the same policy, so both totals agree.
type RoundOffPolicy struct {
	Mode string  `json:"mode"`
	Step float64 `json:"step"`
}

// DefaultRoundOff is the platform default and what every till did before the setting existed:
// round the payable up to the next whole shilling.
var DefaultRoundOff = RoundOffPolicy{Mode: "up", Step: 1}

func (p RoundOffPolicy) normalized() RoundOffPolicy {
	switch p.Mode {
	case "none", "nearest", "up":
	default:
		p.Mode = DefaultRoundOff.Mode
	}
	if p.Step <= 0 {
		p.Step = 1
	}
	return p
}

// apply rounds raw (already to the cent) per the policy.
func (p RoundOffPolicy) apply(raw decimal.Decimal) decimal.Decimal {
	p = p.normalized()
	if p.Mode == "none" {
		return raw.Round(2)
	}
	step := decimal.NewFromFloat(p.Step)
	units := raw.Div(step)
	if p.Mode == "nearest" {
		units = units.Round(0)
	} else {
		units = units.Ceil()
	}
	return units.Mul(step).Round(2)
}

// roundOffLookup resolves a tenant's round-off for code paths that have only a tenant id
// (RecomputeTotalsWithClient). Set by Service.SetTaxResolver; nil means the default.
var roundOffLookup func(ctx context.Context, tenantID uuid.UUID) RoundOffPolicy

// RoundOffFor is the tenant's till round-off policy for other handlers (the settings response the
// till reads, so pos-ui rounds exactly as the server does).
func RoundOffFor(ctx context.Context, tenantID uuid.UUID) RoundOffPolicy {
	return roundOffFor(ctx, tenantID)
}

// roundOffFor is the tenant's round-off policy, or the default when no resolver is wired.
func roundOffFor(ctx context.Context, tenantID uuid.UUID) RoundOffPolicy {
	if roundOffLookup == nil {
		return DefaultRoundOff
	}
	return roundOffLookup(ctx, tenantID)
}

// finalizeTotals is the single choke point that turns raw components into the stored totals:
// it clamps the discount, adds order-level tax + charges, and rounds the payable per the
// tenant's round-off policy (default: up to the next whole shilling) with the difference
// recorded as RoundOff, mirroring the till's applyRoundOff (pos-ui src/lib/pos/cart-tax.ts) so
// server total == till total. RoundOff is negative when "nearest" rounds down.
func finalizeTotals(policy RoundOffPolicy, subtotal, taxTotal, discount, chargesTotal, orderTax decimal.Decimal) OrderTotals {
	if discount.IsNegative() {
		discount = decimal.Zero
	}
	if chargesTotal.IsNegative() {
		chargesTotal = decimal.Zero
	}
	if orderTax.IsPositive() {
		taxTotal = taxTotal.Add(orderTax)
	}
	subtotal = subtotal.Round(2)
	taxTotal = taxTotal.Round(2)
	discount = discount.Round(2)
	chargesTotal = chargesTotal.Round(2)

	raw := subtotal.Add(taxTotal).Sub(discount).Add(chargesTotal)
	if raw.IsNegative() {
		raw = decimal.Zero
	}
	total := policy.apply(raw)
	return OrderTotals{
		Subtotal:      subtotal,
		TaxTotal:      taxTotal,
		DiscountTotal: discount,
		ChargesTotal:  chargesTotal,
		RoundOff:      total.Sub(raw).Round(2),
		TotalAmount:   total,
	}
}

// sumCharges totals an order-level charges map (packaging/service/shipping), ignoring
// non-positive entries.
func sumCharges(charges map[string]float64) decimal.Decimal {
	sum := decimal.Zero
	for _, v := range charges {
		if v > 0 {
			sum = sum.Add(decimal.NewFromFloat(v))
		}
	}
	return sum
}

// Service provides order business logic.
type Service struct {
	client          *ent.Client
	log             *zap.Logger
	defaultCurrency string
	orderPrefix     string
	publisher       *events.Publisher
	taxResolver     *TaxResolver // resolves tax codes from treasury with Redis cache
	kdsHub          *kdsmod.Hub
	// happyHourFn evaluates the COMBINED auto-apply (happy-hour / negotiated-meal) discount for
	// (tenant, outlet) on the given lines, stacking every applicable promo and honouring each
	// line's own add-time window eligibility. Returns the total discount + per-SKU breakdown (for
	// per-line receipt annotation) + the contributing promos (for audit). Injected from the
	// promotions service to keep packages decoupled.
	happyHourFn func(ctx context.Context, tenantID, outletID uuid.UUID, lines []TimedOrderLine) HappyHourOutcome
	// recordPromoFn writes the PromotionApplication audit row once the order id is known.
	recordPromoFn func(ctx context.Context, promoID, orderID uuid.UUID, amount decimal.Decimal)
	// printQueue enqueues background print jobs for the on-site Local Print Agent (AccuPOS model).
	printQueue *printing.Queue
	// seq, when wired, mints ONLINE order numbers through the tenant-configurable document
	// sequence (numeric by default) instead of the legacy ad-hoc POS-<epoch-ms> format. The
	// offline/deterministic client-ref path is unaffected.
	seq *documents.SequenceService
	// publicAPIBase is pos-api's own public-facing origin (e.g.
	// https://posapi.codevertexafrica.com), used to build the durable, unauthenticated
	// receipt-share link (public_token capability URL) embedded in sale-notification events.
	// Reuses the same value already wired for the payments-initiate callback URL (see
	// cfg.Treasury.PublicBaseURL / HTTP_PUBLIC_BASE_URL) rather than a second config knob.
	publicAPIBase string
	// shortLinkBase, when set, fronts the receipt-share link with a branded short-link host (e.g.
	// https://r.codevertexafrica.com) instead of publicAPIBase — same public_token capability,
	// just a friendlier customer-facing domain (see internal/shorttoken + receipt_short.go). Falls
	// back to publicAPIBase's long form if unset, so this is purely additive/optional.
	shortLinkBase string
	// kdsTrees serves each tenant's cached inventory category tree for KDS routing (nil-safe:
	// routing then matches flat on the line's own category).
	kdsTrees *kdsroute.Source
	// variantResolver identifies variant child SKUs for the metadata.variant line stamp
	// (nil-safe: lines are then left unstamped).
	variantResolver *VariantResolver
	// messagingAllowed, when wired, answers whether the tenant may send on a paid channel
	// (WhatsApp), so a receipt the tenant cannot pay for is refused here instead of queued.
	messagingAllowed MessagingGate
}

// MessagingGate reports whether tenantID may send one message on a paid channel ("whatsapp"),
// and why not. known is false when the answer is unavailable; the send then goes ahead.
type MessagingGate func(ctx context.Context, tenantID uuid.UUID, service string) (allowed, known bool, reason string)

// WithMessagingGate wires the paid-channel check used by RequestSaleNotification.
func (s *Service) WithMessagingGate(g MessagingGate) *Service {
	s.messagingAllowed = g
	return s
}

// ErrMessagingNotActive is returned when the tenant has no plan or credit for the chosen channel.
type ErrMessagingNotActive struct {
	Channel string
	Reason  string
}

func (e *ErrMessagingNotActive) Error() string {
	if e.Reason == "service_not_activated" || e.Reason == "no_subscription" {
		return "WhatsApp is not active for this business: buy a WhatsApp plan or bundle in Billing, or send the receipt by email"
	}
	return "WhatsApp credit is used up: buy a WhatsApp bundle in Billing, or send the receipt by email"
}

// ResolveReceiptChannel picks how a receipt goes out. Only email and WhatsApp are active
// channels: an empty or "sms" request becomes email when there is an address, else WhatsApp,
// and a chosen channel without its contact falls back to the other one. "" means nothing to send to.
func ResolveReceiptChannel(channel, phone, email string) string {
	phone, email = strings.TrimSpace(phone), strings.TrimSpace(email)
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "whatsapp":
		if phone != "" {
			return "whatsapp"
		}
	case "email":
		if email != "" {
			return "email"
		}
	}
	if email != "" {
		return "email"
	}
	if phone != "" {
		return "whatsapp"
	}
	return ""
}

// WithPublicAPIBase wires pos-api's own public base URL so RequestSaleNotification can build a
// durable receipt-share download link (public_token capability URL, no auth required).
func (s *Service) WithPublicAPIBase(base string) *Service {
	s.publicAPIBase = strings.TrimRight(base, "/")
	return s
}

// WithShortLinkBase wires the branded short-link host (see ShortLinkBaseURL above) used to build
// the customer-facing receipt-download link instead of the raw API origin.
func (s *Service) WithShortLinkBase(base string) *Service {
	s.shortLinkBase = strings.TrimRight(base, "/")
	return s
}

// WithSequence wires the document-sequence service so online order numbers are minted through
// the tenant's order sequence (numeric by default), falling back to the legacy time-based number.
func (s *Service) WithSequence(seq *documents.SequenceService) *Service {
	s.seq = seq
	return s
}

// SetPublisher sets the event publisher for order lifecycle events.
func (s *Service) SetPublisher(p *events.Publisher) {
	s.publisher = p
}

// SetPrintQueue wires the background print-job queue (kitchen/bar tickets + customer bill).
func (s *Service) SetPrintQueue(q *printing.Queue) {
	s.printQueue = q
}

// HappyHourLine is the per-SKU happy-hour annotation stamped onto an order line so the
// terminal, bill, and receipt can show the deal (e.g. "Buy 1 Get 1 Free", "20% off") and the
// KES amount saved on that item. Amount is the whole-SKU saving (split proportionally across
// that SKU's lines at persist time).
type HappyHourLine struct {
	Amount  float64
	FreeQty float64
	Type    string
	Label   string
}

// TimedOrderLine is an order line plus WHEN it was added to the bill, so the evaluator can decide
// happy-hour eligibility per line (a drink rung up during the window earns the deal even on a tab
// opened earlier). A zero AddedAt means "now".
type TimedOrderLine struct {
	OrderLineInput
	AddedAt time.Time
}

// HappyHourOutcome is the COMBINED auto-apply discount for an order (all applicable promos stacked).
type HappyHourOutcome struct {
	PromoID              uuid.UUID // largest contributor, for order-level attribution
	PromoName            string
	Discount             decimal.Decimal
	BySKU                map[string]HappyHourLine
	ContributingPromoIDs []uuid.UUID
	PerPromoAmount       map[uuid.UUID]decimal.Decimal
}

// SetHappyHourEvaluator wires the auto-apply discount evaluator + audit recorder (from promotions service).
func (s *Service) SetHappyHourEvaluator(
	fn func(ctx context.Context, tenantID, outletID uuid.UUID, lines []TimedOrderLine) HappyHourOutcome,
	record func(ctx context.Context, promoID, orderID uuid.UUID, amount decimal.Decimal),
) {
	s.happyHourFn = fn
	s.recordPromoFn = record
}

// recordPromoApplications writes one PromotionApplication audit row per promo that contributed to an
// order's stacked happy-hour discount (using each promo's own share), falling back to the single
// applied promo when no per-promo breakdown is available. No-op when nothing was discounted.
func (s *Service) recordPromoApplications(ctx context.Context, orderID, primaryPromoID uuid.UUID, primaryAmount decimal.Decimal, contributing []uuid.UUID, perPromo map[uuid.UUID]decimal.Decimal) {
	if s.recordPromoFn == nil {
		return
	}
	if len(contributing) > 0 && perPromo != nil {
		for _, pid := range contributing {
			if amt, ok := perPromo[pid]; ok && amt.IsPositive() {
				s.recordPromoFn(ctx, pid, orderID, amt)
			}
		}
		return
	}
	if primaryPromoID != uuid.Nil && primaryAmount.IsPositive() {
		s.recordPromoFn(ctx, primaryPromoID, orderID, primaryAmount)
	}
}

// SetTaxResolver attaches the treasury tax resolver for per-line tax computation.
func (s *Service) SetTaxResolver(tr *TaxResolver) {
	s.taxResolver = tr
	if tr != nil && s.client != nil {
		client := s.client
		roundOffLookup = func(ctx context.Context, tenantID uuid.UUID) RoundOffPolicy {
			t, err := client.Tenant.Get(ctx, tenantID)
			if err != nil || t == nil {
				return DefaultRoundOff
			}
			return tr.RoundOff(ctx, t.Slug)
		}
	}
}

// roundOff is the tenant's till round-off policy (central tax settings), by slug when the caller
// has it, else by tenant id.
func (s *Service) roundOff(ctx context.Context, tenantID uuid.UUID, tenantSlug string) RoundOffPolicy {
	if s.taxResolver != nil && tenantSlug != "" {
		return s.taxResolver.RoundOff(ctx, tenantSlug)
	}
	return roundOffFor(ctx, tenantID)
}

// SetKDSHub wires the KDS WebSocket hub so new tickets broadcast immediately.
func (s *Service) SetKDSHub(h *kdsmod.Hub) {
	s.kdsHub = h
}

// GetPublisher returns the event publisher (nil if not set).
func (s *Service) GetPublisher() *events.Publisher {
	return s.publisher
}

// Config holds order service configuration.
type Config struct {
	DefaultCurrency string
	OrderPrefix     string
}

// NewService creates a new order service.
func NewService(client *ent.Client, cfg Config, log *zap.Logger) *Service {
	currency := cfg.DefaultCurrency
	if currency == "" {
		currency = "KES"
	}
	prefix := cfg.OrderPrefix
	if prefix == "" {
		prefix = "POS"
	}
	return &Service{
		client:          client,
		log:             log.Named("orders.service"),
		defaultCurrency: currency,
		orderPrefix:     prefix,
	}
}

// resolvedLineTax is the tax resolution for one order line, computed BEFORE the order is
// created so the header totals and the stored lines can never disagree.
type resolvedLineTax struct {
	CodeID    string
	KRACode   string
	Rate      float64 // VAT % (e.g. 16)
	Amount    float64 // line tax: embedded portion when inclusive, added portion when exclusive
	Inclusive bool
	HasInfo   bool // a definitive rate was resolved (treasury code, or the till sent its applied rate)
}

// ResolveLineTaxes resolves tax for every line: the caller's explicit tax code → the local
// catalog projection default (POSCatalogOverride) → the till-provided rate (treasury-enriched
// catalog, carried on the create request) → the outlet's fallback tax code, else its VAT rate
// (see OutletFallbackTax) for a line with none of the above. Lines marked tax_exempt / zero_rated
// resolve to a definitive zero so the fallback flat rate never taxes them.
//
// The fallback tier is resolved HERE, not left to the caller's own totals math, so that
// resolvedLineTax.HasInfo/Rate/Amount are the SAME numbers every caller persists onto the actual
// POSOrderLine row (CreateOrder, AddOrderLines) or reuses for an Edit-Sale addition
// (saleedit.applyInPlaceIncrease, via the exported form here). Before this fix, the fallback was
// applied ONLY inside calculateTotalsWithTaxes's own separate summing pass — it landed in
// order.tax_total but was NEVER written onto the line's own TaxAmount/TaxRate, so the very next
// totals recompute-from-lines (RecomputeTotalsWithClient, EditOrderLine, VoidOrderLine,
// AddOrderLines — all of which sum ONLY line.TaxAmount, never re-derive a fallback) silently
// dropped it. Confirmed live 2026-08-07: a fresh fallback-VAT order (tax_total 16 on a 100
// subtotal) lost its entire tax_total on the very next Edit-Sale edit. Exported (capital R) so
// saleedit's in-place-increase path can resolve an added line's tax identically instead of its
// own narrower, client-rate-only helper.
func (s *Service) ResolveLineTaxes(ctx context.Context, tenantID uuid.UUID, tenantSlug string, lines []OrderLineInput, fallback OutletTaxFallback) []resolvedLineTax {
	out := make([]resolvedLineTax, len(lines))
	// Treasury is asked under the caller's slug, else the tenant row's (treasuryTenant), looked
	// up once and only when a line has a code to resolve. Several callers have no slug.
	treasuryRef, refKnown := "", false
	tenantRef := func() string {
		if !refKnown {
			treasuryRef, refKnown = s.treasuryTenant(ctx, tenantID, tenantSlug), true
		}
		return treasuryRef
	}

	// Batch-load catalog tax defaults for all SKUs (synced from inventory-api ← treasury-api).
	type lineTaxDefault struct {
		code      string
		inclusive bool
	}
	taxBySKU := make(map[string]lineTaxDefault)
	skus := make([]string, 0, len(lines))
	for _, l := range lines {
		if l.SKU != "" {
			skus = append(skus, l.SKU)
		}
	}
	if len(skus) > 0 {
		overrides, _ := s.client.POSCatalogOverride.Query().
			Where(
				entoverride.TenantID(tenantID),
				entoverride.InventorySkuIn(skus...),
			).All(ctx)
		for _, o := range overrides {
			if o.TaxCodeID != "" {
				taxBySKU[o.InventorySku] = lineTaxDefault{code: o.TaxCodeID, inclusive: o.PriceIncludesTax}
			}
		}
	}

	for i, line := range lines {
		lineTotal := line.TotalPrice
		if lineTotal == 0 {
			lineTotal = line.UnitPrice * line.Quantity
		}
		r := resolvedLineTax{Inclusive: line.PriceIncludesTax}

		if line.TaxStatus == "tax_exempt" || line.TaxStatus == "zero_rated" {
			r.HasInfo = true // definitively untaxed — the flat fallback must not apply
			out[i] = r
			continue
		}

		lineTaxCode := line.TaxCodeID
		if lineTaxCode == "" {
			if d, ok := taxBySKU[line.SKU]; ok {
				lineTaxCode = d.code
				if !r.Inclusive {
					r.Inclusive = d.inclusive
				}
			}
		}

		if s.taxResolver != nil && lineTaxCode != "" {
			r.CodeID = lineTaxCode
			if tc, resolveErr := s.taxResolver.Resolve(ctx, tenantRef(), lineTaxCode); resolveErr == nil && tc != nil {
				r.Rate = tc.Rate
				r.KRACode = tc.KRACode
				r.Amount, _ = ComputeLineTax(lineTotal, r.Rate, r.Inclusive)
				r.HasInfo = true
			}
		}
		// No treasury code resolved but the till told us the rate it charged (from the
		// treasury-enriched catalog). Trust it — it is what the customer actually paid — so the
		// server's payable equals the till's payable. Includes an explicit 0 (non-VAT tenant).
		if !r.HasInfo && line.TaxRate != nil {
			r.Rate = *line.TaxRate
			r.Amount, _ = ComputeLineTax(lineTotal, r.Rate, r.Inclusive)
			r.HasInfo = true
		}
		// Nothing catalog/till-level resolved: the outlet's fallback. Never for an inclusive line,
		// so the payable matches the till. Its treasury code first, resolved like any coded line
		// (rate, KRA band, and zero for a tenant not registered for VAT).
		if !r.HasInfo && !r.Inclusive && fallback.CodeID != "" && s.taxResolver != nil {
			if tc, resolveErr := s.taxResolver.Resolve(ctx, tenantRef(), fallback.CodeID); resolveErr == nil && tc != nil {
				r.CodeID = fallback.CodeID
				r.Rate = tc.Rate
				r.KRACode = tc.KRACode
				r.Amount, _ = ComputeLineTax(lineTotal, r.Rate, false)
				r.HasInfo = true
			}
		}
		// Else the outlet's VAT rate, applied here (not only at the order-total level) so it
		// survives every later totals recompute-from-lines; see this function's doc comment.
		if !r.HasInfo && !r.Inclusive && fallback.Rate.IsPositive() {
			ratePct, _ := fallback.Rate.Mul(decimal.NewFromInt(100)).Float64()
			amt, _ := ComputeLineTax(lineTotal, ratePct, false)
			if amt > 0 {
				r.Rate = ratePct
				r.Amount = amt
				r.HasInfo = true
			}
		}
		out[i] = r
	}
	return out
}

// MetaKeyFallbackTaxCode is the OutletSetting.metadata key holding the treasury tax code the
// outlet picked in Settings, Tax, for lines with no tax code of their own.
const MetaKeyFallbackTaxCode = "fallback_tax_code"

// OutletTaxFallback is the tax for a line that resolved none of its own: the outlet's treasury
// tax code when it picked one (resolved like any coded line, so it carries the KRA band and
// treasury's VAT-registration gate), else the outlet's VAT rate as a fraction (e.g. 0.16) for
// outlets saved before the code was stored.
type OutletTaxFallback struct {
	CodeID string
	Rate   decimal.Decimal
}

// OutletFallbackTax returns the outlet's OutletTaxFallback. VAT disabled on the outlet, or no
// settings row, gives none: no rate is ever assumed. Exported so saleedit.applyInPlaceIncrease
// resolves an Edit-Sale-added line the same way ResolveLineTaxes does for CreateOrder and
// AddOrderLines.
func (s *Service) OutletFallbackTax(ctx context.Context, outletID uuid.UUID) OutletTaxFallback {
	set, err := s.client.OutletSetting.Query().
		Where(entoutletsetting.OutletID(outletID)).
		Only(ctx)
	if err != nil || set == nil || !set.VatEnabled {
		return OutletTaxFallback{}
	}
	code, _ := set.Metadata[MetaKeyFallbackTaxCode].(string)
	return OutletTaxFallback{
		CodeID: strings.TrimSpace(code),
		Rate:   decimal.NewFromFloat(set.VatRate).Div(decimal.NewFromInt(100)),
	}
}

// ResolveOutletWarehouseID returns the outlet's configured default warehouse id
// (OutletSetting.DefaultWarehouseID), or "" when unset/unconfigured. This is the SAME
// resolution payments.Service's sale-finalize path (publishSaleFinalized) already uses to route
// the original sale's inventory backflush to the outlet's own warehouse instead of inventory-api's
// tenant-default fallback (which silently shortfalls on a multi-outlet tenant whose item has no
// balance in the tenant-default warehouse). Exported so saleedit.applyInPlaceIncrease's in-place
// consumption call can attribute an Edit-Sale increase to the correct outlet too.
func (s *Service) ResolveOutletWarehouseID(ctx context.Context, outletID uuid.UUID) string {
	set, err := s.client.OutletSetting.Query().
		Where(entoutletsetting.OutletID(outletID)).
		Only(ctx)
	if err != nil || set == nil || set.DefaultWarehouseID == nil {
		return ""
	}
	return set.DefaultWarehouseID.String()
}

// outletCurrency returns the outlet's configured ISO 4217 currency (OutletSetting.currency —
// the same Settings > General field the till reads via usePOSSettings), else the service-level
// env default. Same query shape as outletFallbackTaxRate — the single place order-creation and
// every money-movement call site derived from an order (refunds, exchanges, reversals, layaway)
// should resolve currency from, instead of each hardcoding "KES" independently.
func (s *Service) outletCurrency(ctx context.Context, outletID uuid.UUID) string {
	if set, err := s.client.OutletSetting.Query().
		Where(entoutletsetting.OutletID(outletID)).
		Only(ctx); err == nil && set != nil && set.Currency != "" {
		return set.Currency
	}
	return s.defaultCurrency
}

// outletUseCase returns the outlet's raw use case ("" when unknown, which outletpolicy treats as
// retail).
func (s *Service) outletUseCase(ctx context.Context, outletID uuid.UUID) string {
	o, err := s.client.Outlet.Query().Where(entoutlet.ID(outletID)).Select(entoutlet.FieldUseCase).Only(ctx)
	if err != nil || o.UseCase == nil {
		return ""
	}
	return *o.UseCase
}

// orderWorkflow is the single per-use-case decision of where an order goes when it is placed or
// released (kitchen, production board, pickup or delivery queue); see outletpolicy.WorkflowFor.
func (s *Service) orderWorkflow(ctx context.Context, outletID uuid.UUID, subtype string) outletpolicy.OrderWorkflow {
	return outletpolicy.WorkflowFor(s.outletUseCase(ctx, outletID), subtype)
}

// routeNewOrder sends an order that just went live to its boards and printers, per its workflow:
// kitchen orders get KDS tickets and kitchen/bar chits, services jobs get production tickets,
// and pickup/delivery orders at a shop go straight to the counter queue (the customer bill still
// prints when the outlet auto-prints orders, as the pick list).
func (s *Service) routeNewOrder(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, wf outletpolicy.OrderWorkflow) {
	if wf.Kitchen || wf.Production {
		_ = s.createKDSTicketsForOrder(ctx, tenantID, order)
	}
	if wf.OpenOnCreate {
		s.enqueueAutoPrintJobs(ctx, tenantID, order, wf.Kitchen || wf.Production)
	}
}

// calculateTotalsWithTaxes computes order totals from per-line tax resolutions, mirroring the
// till's cart math exactly (pos-ui src/lib/pos/cart-tax.ts): subtotal is the gross rung-up
// amount; TaxTotal is only the tax ADDED on top (exclusive lines, including the ones that only
// resolved via the outlet's flat fallback — see ResolveLineTaxes, which now applies that fallback
// itself so every line's resolvedLineTax.HasInfo/Amount already reflects it); inclusive lines
// contribute their embedded tax to the per-line record but never inflate the total. Order-level
// tax edits and additional charges land on top, and the payable is ceiled via finalizeTotals:
// total = subtotal + added tax − discount + charges + round_off.
//
// taxes MUST come from ResolveLineTaxes (same lines, same order) — this function no longer
// applies the outlet fallback itself (it used to, independently of ResolveLineTaxes, which is
// exactly how a fallback-taxed line's tax could end up in the order total but never on the line
// row — see ResolveLineTaxes's own doc comment for the live bug this fixed).
func (s *Service) calculateTotalsWithTaxes(policy RoundOffPolicy, lines []OrderLineInput, taxes []resolvedLineTax, discountAmount, chargesTotal, orderTax decimal.Decimal) OrderTotals {
	subtotal := decimal.Zero
	addedTax := decimal.Zero

	for i, line := range lines {
		lineTotal := decimal.NewFromFloat(line.TotalPrice)
		if lineTotal.IsZero() {
			lineTotal = decimal.NewFromFloat(line.UnitPrice).Mul(decimal.NewFromFloat(line.Quantity))
		}
		subtotal = subtotal.Add(lineTotal)

		t := taxes[i]
		if t.HasInfo && !t.Inclusive && t.Amount > 0 {
			addedTax = addedTax.Add(decimal.NewFromFloat(t.Amount))
		}
	}

	return finalizeTotals(policy, subtotal, addedTax, discountAmount, chargesTotal, orderTax)
}

// GenerateOrderNumber creates a unique order number using the legacy time-based format. It is
// the FALLBACK used when no document-sequence service is wired (see GenerateOrderNumberCtx).
func (s *Service) GenerateOrderNumber() string {
	return fmt.Sprintf("%s-%d", s.orderPrefix, time.Now().UnixMilli())
}

// GenerateOrderNumberCtx mints an order number through the tenant-configurable document sequence
// (numeric by default; see documents.DocTypeOrder), falling back to the legacy time-based
// GenerateOrderNumber when no sequence service is wired or it errors. Used for both online and
// offline-synced orders alike — the receipt printed for an order always shows this same number
// (see http/handlers/receipt.go ensureReceiptNumber), so order number and receipt number stay
// uniformly derived from the one document sequence.
func (s *Service) GenerateOrderNumberCtx(ctx context.Context, tenantID uuid.UUID) string {
	if s.seq != nil {
		if n, err := s.seq.GenerateNumber(ctx, tenantID, documents.DocTypeOrder); err == nil && n != "" {
			return n
		}
	}
	return s.GenerateOrderNumber()
}

// DefaultCurrency returns the configured default currency.
func (s *Service) DefaultCurrency() string {
	return s.defaultCurrency
}

// CreateOrder creates a new POS order with proper tax/discount calculation.
//
// Idempotency: when req.ClientReference is set (an offline-created sale), this is
// get-or-create. If an order already exists for (tenant_id, client_reference) we return
// it unchanged BEFORE any side effects (lines, commit, order.created event, stock
// deduction), so a replayed sync never duplicates the order, double-deducts stock, or
// double-publishes. The unique (tenant_id, client_reference) index is the final backstop.
func (s *Service) CreateOrder(ctx context.Context, req CreateOrderRequest) (*ent.POSOrder, error) {
	if req.ClientReference != "" {
		if existing, qerr := s.client.POSOrder.Query().
			Where(posorder.TenantID(req.TenantID), posorder.ClientReference(req.ClientReference)).
			WithLines().
			Only(ctx); qerr == nil && existing != nil {
			return existing, nil
		}
	}

	// Admin/manager backdate-at-entry (the caller already checked pos.orders.manage before
	// forwarding a non-empty value). Fail fast, before opening the transaction, on a malformed
	// or out-of-range date — same bounds MoveOrderDate enforces for the retroactive tool.
	var businessDate *time.Time
	if strings.TrimSpace(req.BusinessDate) != "" {
		loc := s.tenantLocation(ctx, req.TenantID)
		parsed, err := parseAndValidateEffectiveDate(loc, req.BusinessDate)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidBusinessDate, err.Error())
		}
		businessDate = &parsed
	}

	currency := req.Currency
	if currency == "" {
		currency = s.outletCurrency(ctx, req.OutletID)
	}
	orderNumber := req.OrderNumber
	if orderNumber == "" {
		// Online and offline-synced orders alike mint through the same tenant document
		// sequence — the client-reference idempotency lookup above already guarantees this
		// only runs once per real sale, so there's no need for a client-ref-derived hash here.
		orderNumber = s.GenerateOrderNumberCtx(ctx, req.TenantID)
	}

	// Non-billable / complimentary lines (free accompaniments like ugali, supplies like
	// packaging — flagged by the catalog) are NEVER charged, even if a client sends a
	// price: force them to zero before totals/tax so the payable can't include them.
	// Their stock still deducts (the inventory consumer deducts by SKU regardless of price).
	for i := range req.Lines {
		if lineIsNonBillable(req.Lines[i].Metadata) {
			req.Lines[i].UnitPrice = 0
			req.Lines[i].TotalPrice = 0
		}
	}

	// Variant children (size, colour) get the server's metadata.variant snapshot; the line's
	// own SKU already drives stock, cost, tax and eTIMS.
	s.StampLineVariants(ctx, req.TenantID, req.Lines)

	discount := decimal.NewFromFloat(req.DiscountAmount)
	// Auto-apply the best happy-hour / negotiated-meal discount (scope-enforced) on top of any
	// explicit discount. Capture the winning promo so we can write the audit row after save AND
	// stamp each scoped line with its per-item saving + label (shown on bill/receipt).
	var appliedPromoID uuid.UUID
	var appliedPromoAmount decimal.Decimal
	var hhBySKU map[string]HappyHourLine
	var hhPromoName string
	var hhContributingPromos []uuid.UUID
	var hhPerPromoAmount map[uuid.UUID]decimal.Decimal
	// At create time every line is added NOW, so pass a zero AddedAt (the evaluator treats it as
	// now). AddOrderLines (below) passes each existing line's real created_at so items added later
	// during a happy-hour window still earn the deal.
	createdAt := time.Now()
	if s.happyHourFn != nil && !req.SkipAutoDiscounts {
		timed := make([]TimedOrderLine, len(req.Lines))
		for i, l := range req.Lines {
			timed[i] = TimedOrderLine{OrderLineInput: l, AddedAt: createdAt}
		}
		if outcome := s.happyHourFn(ctx, req.TenantID, req.OutletID, timed); outcome.Discount.IsPositive() {
			discount = discount.Add(outcome.Discount)
			appliedPromoID = outcome.PromoID
			appliedPromoAmount = outcome.Discount
			hhBySKU = outcome.BySKU
			hhPromoName = outcome.PromoName
			hhContributingPromos = outcome.ContributingPromoIDs
			hhPerPromoAmount = outcome.PerPromoAmount
		}
	}
	// Per-SKU cart totals so a SKU split across several lines shares its saving proportionally.
	hhSkuTotal := map[string]decimal.Decimal{}
	if len(hhBySKU) > 0 {
		for _, l := range req.Lines {
			if _, ok := hhBySKU[l.SKU]; ok {
				t := decimal.NewFromFloat(l.TotalPrice)
				if t.IsZero() {
					t = decimal.NewFromFloat(l.UnitPrice).Mul(decimal.NewFromFloat(l.Quantity))
				}
				hhSkuTotal[l.SKU] = hhSkuTotal[l.SKU].Add(t)
			}
		}
	}
	// Resolve every line's tax BEFORE computing totals so the order header and its lines can
	// never disagree — the historical flat-16%-on-top header math made every sale under a
	// tax-inclusive tenant "partially paid" by exactly the phantom tax.
	lineTaxes := s.ResolveLineTaxes(ctx, req.TenantID, req.TenantSlug, req.Lines, s.OutletFallbackTax(ctx, req.OutletID))
	orderTax := decimal.NewFromFloat(req.OrderTaxAmount)
	totals := s.calculateTotalsWithTaxes(s.roundOff(ctx, req.TenantID, req.TenantSlug), req.Lines, lineTaxes, discount, sumCharges(req.Charges), orderTax)

	// Resolve order subtype, defaulting to dine_in. "draft" is a status, not a subtype —
	// the Save-as-Draft flows send it here, so normalize it to retail (retail orders start
	// in draft status anyway, see initialStatus below). Anything else outside the enum is a
	// client error, surfaced as ErrInvalidOrderSubtype instead of a 500 from Ent validation.
	useCase := s.outletUseCase(ctx, req.OutletID)
	subtype := strings.ToLower(strings.TrimSpace(req.OrderSubtype))
	switch {
	case subtype == "":
		subtype = outletpolicy.DefaultOrderSubtype(useCase)
	case subtype == "draft":
		subtype = "retail"
	default:
		if _, ok := validOrderSubtypes[subtype]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidOrderSubtype, req.OrderSubtype)
		}
	}

	// Carry table_id in metadata (no dedicated DB column yet).
	meta := req.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	var seatTableID uuid.UUID
	if req.TableID != "" {
		meta["table_id"] = req.TableID
		if parsed, perr := uuid.Parse(req.TableID); perr == nil {
			seatTableID = parsed
		}
	}
	// One open bill per table (outlet setting table_guard, default warn). A sale synced from an
	// offline queue is never rejected here: it was already rung up, maybe paid, and nobody is at
	// the till to answer. It is seated anyway and flagged so a manager can review the overlap.
	if seatTableID != uuid.Nil && !req.HoldForAcceptance {
		separate, _ := meta["separate_bill"].(bool)
		if gerr := tableseat.CheckGuard(ctx, s.client, req.TenantID, req.OutletID, seatTableID, separate); gerr != nil {
			var conflict *tableseat.ConflictError
			if req.OfflineCreatedAt != nil && errors.As(gerr, &conflict) {
				meta["table_conflict_order_id"] = conflict.OrderID.String()
				meta["table_conflict_order_number"] = conflict.OrderNumber
			} else {
				return nil, gerr
			}
		}
	}
	// Services job orders: validate the job header (due date, brief, attachments) and stamp the
	// first production stage of the outlet's service profile.
	if subtype == SubtypeServiceJob {
		rawJob, _ := meta["job"].(map[string]any)
		job, jobErr := NormalizeNewJob(rawJob, s.OutletServiceProfile(ctx, req.OutletID), req.UserID, time.Now())
		if jobErr != nil {
			return nil, jobErr
		}
		meta["job"] = job
	}
	// Record the applied happy-hour discount at order level (amount + promo name) so the bill,
	// receipt, and reports can attribute the saving even for storewide promos with no per-line
	// scope. Per-line detail (label + item saving) is stamped on each line below.
	if appliedPromoAmount.IsPositive() {
		meta["happy_hour_discount"] = appliedPromoAmount.InexactFloat64()
		if hhPromoName != "" {
			meta["happy_hour_promo"] = hhPromoName
		}
	}
	// Order-level adjustments audit trail: per-charge breakdown + the manual order-tax edit
	// (the amounts themselves are inside charges_total / tax_total).
	if totals.ChargesTotal.IsPositive() && req.Charges != nil {
		charges := map[string]any{}
		for k, v := range req.Charges {
			if v > 0 {
				charges[k] = v
			}
		}
		meta["charges"] = charges
	}
	if orderTax.IsPositive() {
		meta["order_tax"] = map[string]any{"amount": orderTax.InexactFloat64()}
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// The outlet's use case and the subtype decide where the order goes (outletpolicy.WorkflowFor):
	// kitchen orders and services jobs open at once onto their boards, shop collect/delivery orders
	// open straight into the counter queue, and a plain counter sale stays a draft until paid.
	initialStatus := StatusDraft
	workflow := outletpolicy.WorkflowFor(useCase, subtype)
	if workflow.OpenOnCreate {
		initialStatus = StatusOpen
	}
	if req.HoldForAcceptance {
		initialStatus = StatusAwaitingAcceptance
	}

	// source defaults to pos_terminal; the back-office Add Sale flow passes "back_office".
	source := req.Source
	if source == "" {
		source = "pos_terminal"
	}

	// servedByUserID defaults to the creating user — the historical, still-correct behavior for
	// every normal (non-supersede) order. Only the resume-and-modify supersede flow ever passes a
	// different, explicit ServedByUserID (the original drafter), so the finalized sale keeps
	// crediting them instead of the cashier who happened to finish it.
	servedByUserID := req.UserID
	if req.ServedByUserID != uuid.Nil {
		servedByUserID = req.ServedByUserID
	}

	orderBuilder := tx.POSOrder.Create().
		SetTenantID(req.TenantID).
		SetOutletID(req.OutletID).
		SetDeviceID(req.DeviceID).
		SetUserID(req.UserID).
		SetServedByUserID(servedByUserID).
		SetOrderNumber(orderNumber).
		SetStatus(initialStatus).
		SetSource(source).
		SetSubtotal(totals.Subtotal.InexactFloat64()).
		SetTaxTotal(totals.TaxTotal.InexactFloat64()).
		SetDiscountTotal(totals.DiscountTotal.InexactFloat64()).
		SetChargesTotal(totals.ChargesTotal.InexactFloat64()).
		SetRoundOff(totals.RoundOff.InexactFloat64()).
		SetTotalAmount(totals.TotalAmount.InexactFloat64()).
		SetCurrency(currency).
		SetOrderSubtype(posorder.OrderSubtype(subtype)).
		SetMetadata(meta)
	if req.CustomerPhone != "" {
		orderBuilder = orderBuilder.SetCustomerPhone(req.CustomerPhone)
	}
	if req.CustomerName != "" {
		orderBuilder = orderBuilder.SetCustomerName(req.CustomerName)
	}
	if req.ClientReference != "" {
		orderBuilder = orderBuilder.SetClientReference(req.ClientReference)
	}
	if req.OfflineCreatedAt != nil {
		orderBuilder = orderBuilder.SetOfflineCreatedAt(*req.OfflineCreatedAt)
	}
	if businessDate != nil {
		orderBuilder = orderBuilder.SetBusinessDate(*businessDate)
	}
	order, err := orderBuilder.Save(ctx)
	if err != nil {
		// Lost a race against a concurrent replay of the same offline sale: the unique
		// (tenant_id, client_reference) index rejected the duplicate. Return the winner.
		if req.ClientReference != "" && ent.IsConstraintError(err) {
			_ = tx.Rollback()
			if existing, qerr := s.client.POSOrder.Query().
				Where(posorder.TenantID(req.TenantID), posorder.ClientReference(req.ClientReference)).
				WithLines().
				Only(ctx); qerr == nil && existing != nil {
				return existing, nil
			}
		}
		return nil, fmt.Errorf("orders: create order: %w", err)
	}

	// Batch-resolve KDS station IDs from catalog overrides for all line SKUs.
	// This is the primary routing mechanism: managers assign items to stations in POS settings.
	skus := make([]string, 0, len(req.Lines))
	for _, l := range req.Lines {
		if l.SKU != "" {
			skus = append(skus, l.SKU)
		}
	}
	kdsOverrideBySKU := make(map[string]uuid.UUID)
	if len(skus) > 0 {
		overrides, _ := s.client.POSCatalogOverride.Query().
			Where(
				entoverride.TenantID(req.TenantID),
				entoverride.InventorySkuIn(skus...),
			).All(ctx)
		for _, o := range overrides {
			if o.KdsStationID != nil {
				kdsOverrideBySKU[o.InventorySku] = *o.KdsStationID
			}
		}
	}
	// Every line is stamped with its resolved station (not just override-derived ones) so
	// sales-by-station reporting and the daily-close breakdown can aggregate directly off
	// pos_order_lines without recomputing routing after the fact.
	kdsRouter := s.kdsRouter(ctx, req.TenantID, order.OutletID)

	for li, line := range req.Lines {
		lineTotal := decimal.NewFromFloat(line.TotalPrice)
		if lineTotal.IsZero() {
			lineTotal = decimal.NewFromFloat(line.UnitPrice).Mul(decimal.NewFromFloat(line.Quantity))
		}
		meta := line.Metadata
		if meta == nil {
			meta = map[string]any{}
		}

		// Stamp the happy-hour annotation on scoped lines: the deal label ("Buy 1 Get 1 Free",
		// "20% off"), the per-item KES saving (this line's proportional share of the SKU saving),
		// and BOGO free units. Read back by the bill/receipt/order-detail to show the deal per line.
		if hh, ok := hhBySKU[line.SKU]; ok {
			share := decimal.NewFromFloat(hh.Amount)
			if skuTotal := hhSkuTotal[line.SKU]; skuTotal.IsPositive() {
				share = decimal.NewFromFloat(hh.Amount).Mul(lineTotal).Div(skuTotal).Round(2)
			}
			meta["happy_hour"] = map[string]any{
				"promo":           hhPromoName,
				"type":            hh.Type,
				"label":           hh.Label,
				"discount_amount": share.InexactFloat64(),
				"free_qty":        hh.FreeQty,
			}
			// Also expose a flat discount_amount so the order-line DTO/receipt column can read it
			// without unpacking the nested object.
			meta["discount_amount"] = share.InexactFloat64()
		}

		// Tax was resolved up-front (resolveLineTaxes) — the same numbers the header totals used.
		lt := lineTaxes[li]
		taxCodeID, taxKraCode := lt.CodeID, lt.KRACode
		taxRate, taxAmt := lt.Rate, lt.Amount
		priceIncludesTax := lt.Inclusive

		lineCreate := tx.POSOrderLine.Create().
			SetOrderID(order.ID).
			SetCreatedAt(createdAt).
			SetCatalogItemID(line.CatalogItemID).
			SetSku(line.SKU).
			SetName(line.Name).
			SetCategory(line.Category).
			SetQuantity(line.Quantity).
			SetUnitPrice(line.UnitPrice).
			SetTotalPrice(lineTotal.InexactFloat64()).
			SetPriceIncludesTax(priceIncludesTax).
			SetCourseNumber(line.CourseNumber).
			SetMetadata(meta)

		if taxCodeID != "" {
			lineCreate = lineCreate.SetTaxCodeID(taxCodeID)
		}
		if taxKraCode != "" {
			lineCreate = lineCreate.SetTaxKraCode(taxKraCode)
		}
		if taxRate > 0 {
			lineCreate = lineCreate.SetTaxRate(taxRate)
		}
		if taxAmt > 0 {
			lineCreate = lineCreate.SetTaxAmount(taxAmt)
		}
		// Stamp the KDS station on the line so routing in createKDSTicketsForOrder is O(1) and
		// sales-by-station reports have a station for every line, not just override-derived ones.
		var overrideID *uuid.UUID
		if stationID, ok := kdsOverrideBySKU[line.SKU]; ok {
			overrideID = &stationID
		}
		if stationID := kdsRouter.OwnerOrFallback(line.Name, line.Category, overrideID); stationID != nil {
			lineCreate = lineCreate.SetKdsStationID(*stationID)
		}

		createdLine, saveErr := lineCreate.Save(ctx)
		if saveErr != nil {
			err = fmt.Errorf("orders: create line: %w", saveErr)
			return nil, err
		}
		if err = s.createLineModifiers(ctx, tx, req.TenantID, createdLine.ID, line.Modifiers); err != nil {
			return nil, err
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("orders: commit: %w", err)
	}

	// Seat the order at its table on the server, so an order synced from an offline queue lands on
	// the table exactly like one placed online. Seat is idempotent, so the till's own assign call
	// (older builds) cannot stack a second assignment. Best effort: seating never fails the sale.
	if seatTableID != uuid.Nil {
		if _, serr := tableseat.Seat(ctx, s.client, req.TenantID, seatTableID, order.ID); serr != nil {
			s.log.Warn("seat order at table failed", zap.Error(serr),
				zap.String("order_id", order.ID.String()), zap.String("table_id", seatTableID.String()))
		}
	}

	// Audit the applied auto-discount (PromotionApplication) now that the order id exists — one row
	// per contributing promo when several stacked, else the single applied promo.
	if s.recordPromoFn != nil {
		s.recordPromoApplications(ctx, order.ID, appliedPromoID, appliedPromoAmount, hhContributingPromos, hhPerPromoAmount)
	}

	// Re-query with edges loaded
	result, err := s.client.POSOrder.Query().
		Where(posorder.ID(order.ID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: reload: %w", err)
	}

	// Publish order created event
	if s.publisher != nil {
		_ = s.publisher.PublishOrderCreated(ctx, req.TenantID, map[string]any{
			"order_id":     order.ID.String(),
			"order_number": orderNumber,
			"outlet_id":    req.OutletID.String(),
			"total_amount": totals.TotalAmount.String(),
			"currency":     currency,
			"item_count":   len(req.Lines),
		})
	}

	// A live order goes to its boards and printers now; an order held for acceptance goes when it
	// is accepted (ReleaseHeldOrder). Printing is queued for the outlet's Local Print Agent so the
	// till never blocks on it.
	if !req.HoldForAcceptance {
		s.routeNewOrder(ctx, req.TenantID, result, workflow)
	}

	return result, nil
}

// ReleaseHeldOrder moves an accepted online order out of StatusAwaitingAcceptance: it opens (a
// takeaway/delivery goes to the kitchen) and its KDS tickets and kitchen chits are created exactly
// as for an order that was never held. Returns false when the order was not held (already
// released, cancelled, or never held), so repeated acceptance signals are harmless.
func (s *Service) ReleaseHeldOrder(ctx context.Context, tenantID, orderID uuid.UUID) bool {
	n, err := s.client.POSOrder.Update().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID), posorder.Status(StatusAwaitingAcceptance)).
		SetStatus(StatusOpen).
		Save(ctx)
	if err != nil || n == 0 {
		return false
	}
	order, err := s.client.POSOrder.Query().Where(posorder.ID(orderID)).WithLines().Only(ctx)
	if err != nil {
		return true
	}
	s.routeNewOrder(ctx, tenantID, order, s.orderWorkflow(ctx, order.OutletID, string(order.OrderSubtype)))
	s.log.Info("held online order accepted and released to the kitchen",
		zap.String("order_id", orderID.String()), zap.String("order_number", order.OrderNumber))
	return true
}

// ValidateStatusTransition checks if a status transition is allowed.
func (s *Service) ValidateStatusTransition(current, next string) error {
	allowed, ok := validTransitions[current]
	if !ok {
		return fmt.Errorf("orders: unknown current status %q", current)
	}
	for _, a := range allowed {
		if a == next {
			return nil
		}
	}
	return fmt.Errorf("orders: invalid transition from %q to %q", current, next)
}

// UpdateStatus transitions an order to a new status with validation.
func (s *Service) UpdateStatus(ctx context.Context, tenantID, orderID uuid.UUID, newStatus string) (*ent.POSOrder, error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: not found: %w", err)
	}

	if err := s.ValidateStatusTransition(order.Status, newStatus); err != nil {
		return nil, err
	}

	updated, err := order.Update().SetStatus(newStatus).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: update status: %w", err)
	}

	// A terminal transition must never strand live kitchen tickets: settled orders force-serve
	// whatever the board never bumped (e.g. the exchange-settle path completes orders through
	// here), voided/cancelled orders void theirs so the kitchen stops preparing a dead bill.
	switch newStatus {
	case StatusCompleted:
		s.AutoClearKDSTicketsForOrder(ctx, tenantID, orderID)
	case StatusVoided, StatusCancelled:
		s.VoidKDSTicketsForOrder(ctx, tenantID, orderID)
	}

	// Publish order status changed event
	if s.publisher != nil {
		_ = s.publisher.PublishOrderStatusChanged(ctx, tenantID, map[string]any{
			"order_id":        orderID.String(),
			"order_number":    order.OrderNumber,
			"previous_status": order.Status,
			"new_status":      newStatus,
		})
	}

	// Create KDS tickets when a POS-native order is opened (sent to kitchen)
	if newStatus == StatusOpen {
		_ = s.createKDSTicketsForOrder(ctx, tenantID, updated)
	}

	return updated, nil
}

// receiptDownloadLink builds the durable, unauthenticated receipt-share download link (the
// order's own public_token is the auth — see receipt_public.go). Returns "" if the service
// cannot determine a public origin; the share flow will still work for the in-app action if the
// client can fall back to the authenticated receipt endpoint, but the public link is preferred for
// WhatsApp because it opens directly in the customer's browser without needing the POS session.
// Prefers shortLinkBase (e.g. https://r.codevertexafrica.com/{code}) — a branded host that
// doesn't expose the raw posapi.<domain>/api/v1 API shape to a customer reading a WhatsApp/SMS
// message — falling back to publicAPIBase's own /api/v1/r/{code} route if shortLinkBase isn't
// wired. Either way it's the SAME ~22-char base58 encoding of the same public_token (see
// internal/shorttoken + receipt_short.go), not a new/weaker secret. The long-form
// /api/v1/public/receipts/{token}/pdf route keeps serving unchanged for any already-sent links.
func (s *Service) receiptDownloadLink(order *ent.POSOrder) string {
	if order == nil {
		return ""
	}
	code := shorttoken.Encode(order.PublicToken)
	if s.shortLinkBase != "" {
		return fmt.Sprintf("%s/%s", s.shortLinkBase, code)
	}
	base := strings.TrimRight(s.publicAPIBase, "/")
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/api/v1/r/%s", base, code)
}

// ReceiptLink is receiptDownloadLink for other modules: the automatic receipt after a sale
// (pos.sale.finalized) carries it, so the customer's email has a working receipt button.
func (s *Service) ReceiptLink(order *ent.POSOrder) string { return s.receiptDownloadLink(order) }

// GetReceiptShareLink resolves an order's durable public receipt-download link and customer
// phone — used by the pos-ui "Share via WhatsApp" wa.me quick action, which needs the link
// client-side to build the wa.me deep link WITHOUT going through notifications-service (no
// message is queued/sent server-side for this path; the cashier's own WhatsApp app sends it).
func (s *Service) GetReceiptShareLink(ctx context.Context, tenantID, orderID uuid.UUID) (link, phone string, err error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return "", "", fmt.Errorf("orders: not found: %w", err)
	}
	if order.CustomerPhone != nil {
		phone = *order.CustomerPhone
	}
	return s.receiptDownloadLink(order), phone, nil
}

// RequestSaleNotification publishes pos.sale.notification_requested for an order — the
// All-Sales "New Sale Notification" action. notifications-service consumes it and sends the
// customer their receipt/invoice by email or WhatsApp. It does NOT re-post to the ledger.
// overridePhone/overrideEmail let the cashier redirect the notification if the order has none.
// channel is resolved by ResolveReceiptChannel; a WhatsApp receipt the tenant has no plan or
// credit for is refused with *ErrMessagingNotActive and nothing is published.
func (s *Service) RequestSaleNotification(ctx context.Context, tenantID, orderID uuid.UUID, overridePhone, overrideEmail, channel string) (*ent.POSOrder, error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: not found: %w", err)
	}

	phone := overridePhone
	if phone == "" && order.CustomerPhone != nil {
		phone = *order.CustomerPhone
	}
	email := overrideEmail
	name := ""
	if order.CustomerName != nil {
		name = *order.CustomerName
	}
	items := make([]map[string]any, 0, len(order.Edges.Lines))
	for _, l := range order.Edges.Lines {
		items = append(items, map[string]any{
			"name": l.Name, "quantity": l.Quantity, "total_price": l.TotalPrice,
		})
	}

	// Durable, unauthenticated download link for the receipt PDF — the order's own
	// public_token IS the auth (see receipt_public.go). Empty when publicAPIBase isn't wired
	// (e.g. a dev environment without HTTP_PUBLIC_BASE_URL set) so the notification still sends,
	// just without the link.
	downloadLink := s.receiptDownloadLink(order)

	channel = ResolveReceiptChannel(channel, phone, email)
	if channel == "" {
		return nil, ErrNoReceiptContact
	}
	if channel == "whatsapp" && s.messagingAllowed != nil {
		if allowed, known, reason := s.messagingAllowed(ctx, tenantID, "whatsapp"); known && !allowed {
			return nil, &ErrMessagingNotActive{Channel: channel, Reason: reason}
		}
	}

	if s.publisher != nil {
		// A CRM-linked customer travels as crm_contact_id (plus anything the cashier typed for
		// this send); an unlinked one keeps name, phone and email. See addSaleNoticeRecipient.
		_ = s.publisher.PublishSaleNotificationRequested(ctx, tenantID, addSaleNoticeRecipient(map[string]any{
			"order_id":             orderID.String(),
			"order_number":         order.OrderNumber,
			"tenant_id":            tenantID.String(),
			"outlet_id":            order.OutletID.String(),
			"total_amount":         order.TotalAmount,
			"currency":             order.Currency,
			"items":                items,
			"etims_invoice_number": derefStr(order.EtimsInvoiceNumber),
			"download_link":        downloadLink,
			"channel":              channel,
		}, s.saleCustomerContactID(ctx, tenantID, order), name, phone, email, overridePhone, overrideEmail))
	}
	return order, nil
}

// ErrNoReceiptContact means the sale has no phone or email and none was typed in.
var ErrNoReceiptContact = errors.New("the sale has no phone number or email: enter one to send the receipt")

// derefStr returns the pointed-to string or "" for a nil pointer.
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// parseTableRef extracts the table reference string from an order's metadata.
func parseTableRef(order *ent.POSOrder) string {
	if v, ok := order.Metadata["table_number"].(string); ok && v != "" {
		return v
	}
	if v, ok := order.Metadata["table_name"].(string); ok && v != "" {
		return v
	}
	return ""
}

// kdsRouter builds the KDS station router for one outlet: its active stations plus the tenant's
// cached inventory category tree (see kdsroute). Every routing decision in this package goes
// through it, so stamping a line, issuing its ticket and printing its chit always agree.
func (s *Service) kdsRouter(ctx context.Context, tenantID, outletID uuid.UUID) *kdsroute.Router {
	stations, _ := s.client.KDSStation.Query().
		Where(kdsstation.TenantID(tenantID), kdsstation.OutletID(outletID), kdsstation.IsActive(true)).
		Order(ent.Asc(kdsstation.FieldSortOrder)).
		All(ctx)
	var tree *kdsroute.Tree
	if len(stations) > 0 {
		tree = s.kdsTrees.Tree(ctx, tenantID)
	}
	return kdsroute.New(stations, tree)
}

// SetKDSCategorySource wires the cached inventory category tree used for KDS routing, so a
// sub-category inherits its parent section's station.
func (s *Service) SetKDSCategorySource(src *kdsroute.Source) {
	s.kdsTrees = src
}

// routeLinesToStations groups order lines into per-station ticket items. A line goes to the
// station that owns it (kdsroute.Router.Owner: its stamped kds_station_id first, then its
// category). A line nothing owns goes to every expo/all station as a secondary copy, or to the
// first station when the outlet has none.
func routeLinesToStations(lines []*ent.POSOrderLine, router *kdsroute.Router) map[uuid.UUID][]map[string]any {
	stations := router.Stations()
	stationItems := make(map[uuid.UUID][]map[string]any, len(stations))
	copies := router.CopyStations()

	for _, l := range lines {
		item := kdsTicketItem(l)
		if target := router.Owner(l.Name, l.Category, l.KdsStationID); target != nil {
			stationItems[*target] = append(stationItems[*target], item)
			continue
		}
		if len(copies) > 0 {
			for _, eid := range copies {
				stationItems[eid] = append(stationItems[eid], item)
			}
		} else if len(stations) > 0 {
			stationItems[stations[0].ID] = append(stationItems[stations[0].ID], item)
		}
	}

	return stationItems
}

// createKDSTicketsForOrder creates the order's first round of KDS tickets: one per station that has
// items, never twice for the same order and station (acceptance, a status change to open and order
// creation can all reach here for the same order).
func (s *Service) createKDSTicketsForOrder(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder) error {
	lines, err := s.client.POSOrderLine.Query().
		Where(posorderline.OrderID(order.ID)).
		WithModifiers().
		All(ctx)
	if err != nil {
		return err
	}
	return s.issueKDSTickets(ctx, tenantID, order, lines, kdsIssue{firstRound: true})
}

// kdsIssue says which round of tickets is being issued for an order.
type kdsIssue struct {
	// firstRound tickets are deduplicated per order and station. Later rounds (items added to
	// the bill, a fired course) always create new tickets so the station sees only the delta.
	firstRound bool
	// course is set when a held course is fired, so screens can label it.
	course int
}

// kdsEnabledForOutlet reports whether the outlet runs a kitchen display. A printer-only kitchen
// (enable_kds=false) gets no persistent tickets: there is no screen to bump them, so they would
// pile up forever; the kitchen works off the printed chit and the order is settled at the till.
// A missing settings row keeps tickets on.
func (s *Service) kdsEnabledForOutlet(ctx context.Context, outletID uuid.UUID) bool {
	setting, err := s.client.OutletSetting.Query().Where(entoutletsetting.OutletID(outletID)).Only(ctx)
	return err != nil || setting.EnableKds
}

// issueKDSTickets is the single place KDS tickets are created. It routes the given lines to the
// outlet's active stations (routeLinesToStations), stores one ticket per station that received
// items, and pushes each new ticket to the outlet's live boards with the same payload whichever
// path issued it (new order, items added to the bill, fired course).
func (s *Service) issueKDSTickets(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, lines []*ent.POSOrderLine, opt kdsIssue) error {
	if len(lines) == 0 || !s.kdsEnabledForOutlet(ctx, order.OutletID) {
		return nil
	}
	// Only kitchen orders and services jobs have a board; a shop's collect or delivery order is
	// handed over from the counter queue, whatever path tried to ticket it.
	if wf := s.orderWorkflow(ctx, order.OutletID, string(order.OrderSubtype)); !wf.Kitchen && !wf.Production {
		return nil
	}
	router := s.kdsRouter(ctx, tenantID, order.OutletID)
	stations := router.Stations()
	if len(stations) == 0 {
		return nil
	}

	stationItems := routeLinesToStations(lines, router)
	tableRef := parseTableRef(order)
	subtype := string(order.OrderSubtype)
	source := orderchannel.Source(order.Metadata)
	channel := orderchannel.Of(subtype, order.Metadata)

	// One round trip for the stations that already hold a ticket for this order.
	ticketed := map[uuid.UUID]bool{}
	if opt.firstRound {
		existing, qErr := s.client.KDSTicket.Query().
			Where(kdsticket.OrderID(order.ID)).
			Select(kdsticket.FieldStationID).
			Strings(ctx)
		if qErr == nil {
			for _, id := range existing {
				if sid, pErr := uuid.Parse(id); pErr == nil {
					ticketed[sid] = true
				}
			}
		}
	}

	for _, station := range stations {
		items := stationItems[station.ID]
		if len(items) == 0 || ticketed[station.ID] {
			continue
		}
		create := s.client.KDSTicket.Create().
			SetTenantID(tenantID).
			SetStationID(station.ID).
			SetOrderID(order.ID).
			SetOrderNumber(order.OrderNumber).
			SetStatus(kdsticket.StatusPending).
			SetOrderSubtype(subtype).
			SetItems(items)
		if tableRef != "" {
			create = create.SetTableReference(tableRef)
		}
		ticket, cErr := create.Save(ctx)
		if cErr != nil {
			s.log.Warn("kds: ticket creation failed",
				zap.String("order_id", order.ID.String()),
				zap.String("station_id", station.ID.String()),
				zap.Int("course", opt.course),
				zap.Error(cErr))
			continue
		}
		if s.kdsHub == nil {
			continue
		}
		payload := map[string]any{
			"ticket_id":       ticket.ID,
			"order_id":        order.ID,
			"order_number":    order.OrderNumber,
			"station_id":      station.ID,
			"table_reference": tableRef,
			"status":          string(kdsticket.StatusPending),
			"items":           items,
			"order_subtype":   subtype,
			"order_source":    source,
			"channel":         string(channel),
		}
		if opt.course > 0 {
			payload["course"] = opt.course
		}
		s.kdsHub.BroadcastToOutlet(tenantID, order.OutletID, kdsmod.Message{Type: "ticket_created", Payload: payload})
	}
	return nil
}

// AutoClearKDSTicketsForOrder force-serves any of an order's KDS tickets still sitting in
// pending/in_progress/ready once the order itself has settled (fully paid → completed).
//
// Normally a ticket is bumped to "served" by kitchen/bar staff on the KDS board, which is what
// advances the order to pending_payment ahead of payment (see syncOrderOnAllTicketsServed in
// kds.go) — so by the time an order is paid its tickets are usually already served. But several
// legitimate flows settle an order WITHOUT that board interaction ever happening: quick/counter
// service that takes payment immediately, a printer-only kitchen station with no screen to bump,
// or a ticket a busy kitchen simply never got to marking served before the bill was closed. Left
// alone those tickets sit on the live KDS board forever for food that has already gone out and
// been paid for. This is the automatic counterpart to the manual "Clear Board" action
// (KDSHandler.ClearTickets), scoped to one order and fired the moment it settles.
//
// Called from payments.Service.completeOrderIfFullyPaid — the single place a POSOrder transitions
// to StatusCompleted — so every settlement path (cash, card, M-Pesa, split, staff credit, etc.)
// is covered without each caller needing to remember it. Also fired for an already-completed
// order that still has open tickets (idempotent: only open tickets are touched), and by the
// exchange-settle path (handlers/returns_exchange.go), which completes orders directly.
func (s *Service) AutoClearKDSTicketsForOrder(ctx context.Context, tenantID, orderID uuid.UUID) {
	s.closeKDSTicketsForOrder(ctx, tenantID, orderID, kdsticket.StatusServed)
}

// VoidKDSTicketsForOrder voids any of an order's still-open KDS tickets when the ORDER itself is
// voided/cancelled — the kitchen must stop preparing food for a bill that no longer exists, and
// the dead tickets must drop off the live board (previously they sat there until staff voided
// each one by hand via the KDS UI). The voided (not served) terminal status keeps the audit story
// straight: this food was never handed over.
func (s *Service) VoidKDSTicketsForOrder(ctx context.Context, tenantID, orderID uuid.UUID) {
	s.closeKDSTicketsForOrder(ctx, tenantID, orderID, kdsticket.StatusVoided)
}

// closeKDSTicketsForOrder transitions every still-open (pending/in_progress/ready) ticket of an
// order to the given terminal status and broadcasts the update to the outlet's live KDS boards.
func (s *Service) closeKDSTicketsForOrder(ctx context.Context, tenantID, orderID uuid.UUID, to kdsticket.Status) {
	closeOrderKDSTickets(ctx, s.client, s.kdsHub, s.log, tenantID, orderID, to)
}

// closeOrderKDSTickets is the one implementation behind every "close this order's open tickets"
// path (settled, voided, handed over, mirrored from ordering): one update for all open tickets,
// then a ticket_updated push per ticket to the outlet's live boards.
func closeOrderKDSTickets(ctx context.Context, client *ent.Client, hub *kdsmod.Hub, log *zap.Logger, tenantID, orderID uuid.UUID, to kdsticket.Status) {
	tickets, err := client.KDSTicket.Query().
		Where(
			kdsticket.TenantID(tenantID),
			kdsticket.OrderID(orderID),
			kdsticket.StatusIn(kdsticket.StatusPending, kdsticket.StatusInProgress, kdsticket.StatusReady),
		).
		WithStation().
		All(ctx)
	if err != nil || len(tickets) == 0 {
		return
	}

	now := time.Now()
	ids := make([]uuid.UUID, 0, len(tickets))
	for _, t := range tickets {
		ids = append(ids, t.ID)
	}
	if _, err := client.KDSTicket.Update().
		Where(kdsticket.IDIn(ids...)).
		SetStatus(to).
		SetCompletedAt(now).
		Save(ctx); err != nil {
		log.Warn("orders: close kds tickets failed",
			zap.String("order_id", orderID.String()), zap.String("to", string(to)), zap.Error(err))
		return
	}

	if hub == nil {
		return
	}
	for _, t := range tickets {
		if t.Edges.Station == nil {
			continue
		}
		hub.BroadcastToOutlet(tenantID, t.Edges.Station.OutletID, kdsmod.Message{
			Type: "ticket_updated",
			Payload: map[string]any{
				"ticket_id":    t.ID,
				"order_id":     t.OrderID,
				"order_number": t.OrderNumber,
				"station_id":   t.StationID,
				"status":       string(to),
				"completed_at": now,
			},
		})
	}
}

// createLineModifiers persists the resolved modifier selections for one order line as
// POSLineModifier rows, in the same transaction as the line itself. This is the ONLY writer
// of this table today — previously modifier selections only ever reached the generic
// Metadata JSON blob, so publishSaleFinalized (which reads the Modifiers ent edge, not
// Metadata) always saw an empty list and inventory-api never got anything to deduct against.
func (s *Service) createLineModifiers(ctx context.Context, tx *ent.Tx, tenantID, lineID uuid.UUID, mods []LineModifierInput) error {
	if len(mods) == 0 {
		return nil
	}
	builders := make([]*ent.POSLineModifierCreate, 0, len(mods))
	for _, m := range mods {
		if m.OptionID == uuid.Nil {
			continue
		}
		localModifierID, err := s.resolveLocalModifier(ctx, tx, tenantID, m)
		if err != nil {
			s.log.Warn("orders: resolve local modifier failed, skipping",
				zap.String("option_id", m.OptionID.String()), zap.Error(err))
			continue
		}
		name := m.OptionName
		if name == "" {
			name = m.GroupName
		}
		builders = append(builders, tx.POSLineModifier.Create().
			SetLineID(lineID).
			SetModifierID(localModifierID).
			SetName(name).
			SetPriceApplied(m.PriceAdjustment))
	}
	if len(builders) == 0 {
		return nil
	}
	if _, err := tx.POSLineModifier.CreateBulk(builders...).Save(ctx); err != nil {
		return fmt.Errorf("orders: create line modifiers: %w", err)
	}
	return nil
}

// resolveLocalModifier finds — or lazily creates — the LOCAL Modifier row mirroring
// inventory-api's real ModifierOption (m.OptionID), returning its id for POSLineModifier.
// pos-api's Modifier/ModifierGroup tables exist specifically as a sync mirror
// (inventory_modifier_option_id / inventory_modifier_group_id — see the ent schema comments)
// but nothing has ever populated them: there is no event consumer syncing modifier catalog
// changes from inventory-api into pos-api the way items/categories are synced. Rather than
// building that whole consumer up front, create the mirror row on first reference — the
// group/option names/ids pos-ui already sent (resolved from the live inventory-api catalog
// at selection time) are enough to satisfy the FK the rest of the pipeline expects.
func (s *Service) resolveLocalModifier(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, m LineModifierInput) (uuid.UUID, error) {
	if existing, err := tx.Modifier.Query().
		Where(entmodifier.InventoryModifierOptionID(m.OptionID)).
		Only(ctx); err == nil {
		return existing.ID, nil
	} else if !ent.IsNotFound(err) {
		return uuid.Nil, err
	}

	groupUUID, err := uuid.Parse(m.GroupID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid group_id %q: %w", m.GroupID, err)
	}
	group, err := tx.ModifierGroup.Query().
		Where(entmodifiergroup.InventoryModifierGroupID(groupUUID)).
		Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			return uuid.Nil, err
		}
		groupName := m.GroupName
		if groupName == "" {
			groupName = "Modifiers"
		}
		group, err = tx.ModifierGroup.Create().
			SetTenantID(tenantID).
			SetName(groupName).
			SetInventoryModifierGroupID(groupUUID).
			Save(ctx)
		if err != nil {
			return uuid.Nil, fmt.Errorf("create local modifier group: %w", err)
		}
	}

	created, err := tx.Modifier.Create().
		SetModifierGroupID(group.ID).
		SetName(m.OptionName).
		SetPriceOverride(m.PriceAdjustment).
		SetInventoryModifierOptionID(m.OptionID).
		Save(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("create local modifier: %w", err)
	}
	return created.ID, nil
}

// RecomputeTotals re-derives an order's monetary totals from its CURRENT persisted lines,
// void-aware: each line contributes only its still-active (non-voided) fraction, so a soft-voided
// or partially-voided line drops out of subtotal, tax AND the payable. This is the same identity
// AddOrderLines applies, centralized so VoidOrderLine (and any future line mutation) keeps
// subtotal/tax_total/total_amount consistent — instead of hand-subtracting a single figure and
// leaving tax_total stale, which over-stated the payable for tax-exclusive lines and desynced the
// GL at finalization (per-item revenue+tax would not sum to the cash receipt). Returns the updated
// order.
func (s *Service) RecomputeTotals(ctx context.Context, tenantID, orderID uuid.UUID) (*ent.POSOrder, error) {
	return RecomputeTotalsWithClient(ctx, s.client, tenantID, orderID)
}

// RecomputeTotalsWithClient is RecomputeTotals against an explicit *ent.Client rather than a
// bound Service — the recompute logic reads only order/line fields (no currency/tax-rate/
// publisher config), so it needs nothing else off Service. This lets a caller pass a
// transaction-scoped client (tx.Client()) to make the recompute part of a larger atomic
// write — e.g. reversals.stepPOSTotals wrapping void-lines + recompute + netPayments in one
// ent.Tx (see that function's doc comment).
func RecomputeTotalsWithClient(ctx context.Context, client *ent.Client, tenantID, orderID uuid.UUID) (*ent.POSOrder, error) {
	order, err := client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: recompute totals: load order: %w", err)
	}
	var subtotal, taxTotal decimal.Decimal
	for _, ol := range order.Edges.Lines {
		activeFraction := 1.0
		if ol.VoidedQty != nil && ol.Quantity > 0 {
			activeFraction = (ol.Quantity - *ol.VoidedQty) / ol.Quantity
			if activeFraction < 0 {
				activeFraction = 0
			}
		}
		subtotal = subtotal.Add(decimal.NewFromFloat(ol.TotalPrice * activeFraction))
		// Inclusive lines already carry their tax inside total_price; only additive (exclusive)
		// tax is summed into tax_total, matching finalizeTotals' ceiling identity.
		if ol.TaxAmount != nil && !ol.PriceIncludesTax {
			taxTotal = taxTotal.Add(decimal.NewFromFloat(*ol.TaxAmount * activeFraction))
		}
	}
	orderTax := decimal.Zero
	if ot, ok := order.Metadata["order_tax"].(map[string]any); ok {
		if amt, ok := ot["amount"].(float64); ok && amt > 0 {
			orderTax = decimal.NewFromFloat(amt)
		}
	}
	totals := finalizeTotals(roundOffFor(ctx, order.TenantID), subtotal, taxTotal, decimal.NewFromFloat(order.DiscountTotal), decimal.NewFromFloat(order.ChargesTotal), orderTax)
	updated, err := client.POSOrder.UpdateOneID(order.ID).
		SetSubtotal(totals.Subtotal.InexactFloat64()).
		SetTaxTotal(totals.TaxTotal.InexactFloat64()).
		SetRoundOff(totals.RoundOff.InexactFloat64()).
		SetTotalAmount(totals.TotalAmount.InexactFloat64()).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: recompute totals: update: %w", err)
	}
	return updated, nil
}

// hhAmountFromMeta reads the previously-applied happy-hour discount amount off an order's metadata
// (0 when none), so a recompute can separate the happy-hour portion of discount_total from any
// manual discount and replace only the former.
func hhAmountFromMeta(meta map[string]any) decimal.Decimal {
	if meta == nil {
		return decimal.Zero
	}
	if v, ok := meta["happy_hour_discount"].(float64); ok && v > 0 {
		return decimal.NewFromFloat(v)
	}
	return decimal.Zero
}

// timedLinesFromPersisted converts persisted order lines into evaluator input, using each line's
// created_at (fallback: the order's created_at, for rows predating per-line timestamps) as its
// add-time and scaling value/quantity by the still-active (non-voided) fraction so voided units
// never earn a deal.
func timedLinesFromPersisted(order *ent.POSOrder, lines []*ent.POSOrderLine) []TimedOrderLine {
	out := make([]TimedOrderLine, 0, len(lines))
	for _, ol := range lines {
		activeQty := ol.Quantity
		if ol.VoidedQty != nil {
			activeQty = ol.Quantity - *ol.VoidedQty
		}
		if activeQty <= 0 {
			continue // fully voided — excluded from the deal
		}
		frac := 1.0
		if ol.Quantity > 0 {
			frac = activeQty / ol.Quantity
		}
		addedAt := order.CreatedAt
		if ol.CreatedAt != nil {
			addedAt = *ol.CreatedAt
		}
		out = append(out, TimedOrderLine{
			OrderLineInput: OrderLineInput{
				SKU:        ol.Sku,
				Category:   ol.Category,
				Quantity:   activeQty,
				UnitPrice:  ol.UnitPrice,
				TotalPrice: ol.TotalPrice * frac,
			},
			AddedAt: addedAt,
		})
	}
	return out
}

// recomputeStackedHappyHour re-evaluates the combined (stacked, time-aware) happy-hour discount over
// ALL of an order's lines and re-stamps each line's per-item happy_hour annotation (setting it on
// newly-covered lines, clearing it from lines that no longer qualify). Returns the new happy-hour
// discount total and the updated order-level metadata (happy_hour_discount / happy_hour_promo) for
// the caller to persist. Used by AddOrderLines so a deal applies to items added during the window.
func (s *Service) recomputeStackedHappyHour(ctx context.Context, tx *ent.Tx, order *ent.POSOrder, allLines []*ent.POSOrderLine) (decimal.Decimal, map[string]any, error) {
	orderMeta := order.Metadata
	if orderMeta == nil {
		orderMeta = map[string]any{}
	}
	if s.happyHourFn == nil {
		return hhAmountFromMeta(orderMeta), orderMeta, nil
	}

	outcome := s.happyHourFn(ctx, order.TenantID, order.OutletID, timedLinesFromPersisted(order, allLines))

	// Per-SKU active totals so a SKU split across lines shares its saving proportionally.
	skuActiveTotal := map[string]decimal.Decimal{}
	for _, ol := range allLines {
		if _, ok := outcome.BySKU[ol.Sku]; !ok {
			continue
		}
		activeQty := ol.Quantity
		if ol.VoidedQty != nil {
			activeQty = ol.Quantity - *ol.VoidedQty
		}
		if activeQty <= 0 {
			continue
		}
		frac := 1.0
		if ol.Quantity > 0 {
			frac = activeQty / ol.Quantity
		}
		skuActiveTotal[ol.Sku] = skuActiveTotal[ol.Sku].Add(decimal.NewFromFloat(ol.TotalPrice * frac))
	}

	for _, ol := range allLines {
		meta := ol.Metadata
		if meta == nil {
			meta = map[string]any{}
		}
		hh, covered := outcome.BySKU[ol.Sku]
		if covered {
			activeQty := ol.Quantity
			if ol.VoidedQty != nil {
				activeQty = ol.Quantity - *ol.VoidedQty
			}
			frac := 1.0
			if ol.Quantity > 0 {
				frac = activeQty / ol.Quantity
			}
			lineTotal := decimal.NewFromFloat(ol.TotalPrice * frac)
			share := decimal.NewFromFloat(hh.Amount)
			if st := skuActiveTotal[ol.Sku]; st.IsPositive() {
				share = decimal.NewFromFloat(hh.Amount).Mul(lineTotal).Div(st).Round(2)
			}
			meta["happy_hour"] = map[string]any{
				"promo":           outcome.PromoName,
				"type":            hh.Type,
				"label":           hh.Label,
				"discount_amount": share.InexactFloat64(),
				"free_qty":        hh.FreeQty,
			}
			meta["discount_amount"] = share.InexactFloat64()
		} else {
			if _, had := meta["happy_hour"]; !had {
				continue // nothing to change on this line
			}
			delete(meta, "happy_hour")
			delete(meta, "discount_amount")
		}
		if _, uerr := tx.POSOrderLine.UpdateOneID(ol.ID).SetMetadata(meta).Save(ctx); uerr != nil {
			return decimal.Zero, orderMeta, fmt.Errorf("orders: re-stamp happy-hour line: %w", uerr)
		}
	}

	if outcome.Discount.IsPositive() {
		orderMeta["happy_hour_discount"] = outcome.Discount.InexactFloat64()
		if outcome.PromoName != "" {
			orderMeta["happy_hour_promo"] = outcome.PromoName
		}
	} else {
		delete(orderMeta, "happy_hour_discount")
		delete(orderMeta, "happy_hour_promo")
	}
	return outcome.Discount, orderMeta, nil
}

// AddOrderLines appends new lines to an existing open order, recalculates totals,
// and creates KDS tickets for the new course_number=0 lines (always-fire items).
func (s *Service) AddOrderLines(ctx context.Context, tenantID uuid.UUID, tenantSlug string, orderID uuid.UUID, lines []OrderLineInput) (*ent.POSOrder, error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: order not found: %w", err)
	}
	// Allow adding to any unpaid, non-terminal order (draft / open / pending_payment) — "add to bill"
	// works as long as the order isn't already settled or closed. A bill awaiting payment is re-opened
	// when new items are added (there is now more to pay).
	switch order.Status {
	case StatusCompleted, StatusCancelled, StatusVoided, StatusRefunded:
		return nil, fmt.Errorf("orders: cannot add items to a %s order", order.Status)
	}

	// Exactly-once add-to-bill: the till stamps every new line with metadata.client_line_id, so a
	// retry after a lost reply (or a replay from the offline queue) skips lines already on the
	// bill instead of adding them twice. Lines without the id (older builds) are always added.
	lines = dropKnownClientLines(order.Edges.Lines, lines)
	if len(lines) == 0 {
		return order, nil
	}

	s.StampLineVariants(ctx, tenantID, lines)

	// Resolve KDS station IDs from catalog overrides for new line SKUs.
	skus := make([]string, 0, len(lines))
	for _, l := range lines {
		if l.SKU != "" {
			skus = append(skus, l.SKU)
		}
	}
	kdsOverrideBySKU := make(map[string]uuid.UUID)
	if len(skus) > 0 {
		overrides, _ := s.client.POSCatalogOverride.Query().
			Where(
				entoverride.TenantID(tenantID),
				entoverride.InventorySkuIn(skus...),
				entoverride.KdsStationIDNotNil(),
			).All(ctx)
		for _, o := range overrides {
			if o.KdsStationID != nil {
				kdsOverrideBySKU[o.InventorySku] = *o.KdsStationID
			}
		}
	}
	// Every line is stamped with its resolved station (see CreateOrder) so reporting never
	// depends on re-deriving routing for add-to-bill lines after the fact.
	kdsRouter := s.kdsRouter(ctx, tenantID, order.OutletID)

	// Resolve tax for the new lines the same way CreateOrder does, so add-to-bill lines carry
	// their VAT and the recomputed header stays consistent with the till — including the outlet's
	// flat fallback VAT rate for a line with no catalog tax code, which (before this fix) an
	// added-to-bill line never got charged at all.
	lineTaxes := s.ResolveLineTaxes(ctx, tenantID, tenantSlug, lines, s.OutletFallbackTax(ctx, order.OutletID))

	newLines := make([]*ent.POSOrderLine, 0, len(lines))
	addedAt := time.Now() // these lines are added NOW — drives their happy-hour window eligibility
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	for li, l := range lines {
		lineTotal := decimal.NewFromFloat(l.TotalPrice)
		if lineTotal.IsZero() {
			lineTotal = decimal.NewFromFloat(l.UnitPrice).Mul(decimal.NewFromFloat(l.Quantity))
		}
		meta := l.Metadata
		if meta == nil {
			meta = map[string]any{}
		}
		lt := lineTaxes[li]
		lc := tx.POSOrderLine.Create().
			SetOrderID(order.ID).
			SetCreatedAt(addedAt).
			SetCatalogItemID(l.CatalogItemID).
			SetSku(l.SKU).
			SetName(l.Name).
			SetCategory(l.Category).
			SetQuantity(l.Quantity).
			SetUnitPrice(l.UnitPrice).
			SetTotalPrice(lineTotal.InexactFloat64()).
			SetPriceIncludesTax(lt.Inclusive).
			SetCourseNumber(l.CourseNumber).
			SetMetadata(meta)
		if lt.CodeID != "" {
			lc = lc.SetTaxCodeID(lt.CodeID)
		}
		if lt.KRACode != "" {
			lc = lc.SetTaxKraCode(lt.KRACode)
		}
		if lt.Rate > 0 {
			lc = lc.SetTaxRate(lt.Rate)
		}
		if lt.Amount > 0 {
			lc = lc.SetTaxAmount(lt.Amount)
		}
		var overrideID *uuid.UUID
		if stationID, ok := kdsOverrideBySKU[l.SKU]; ok {
			overrideID = &stationID
		}
		if stationID := kdsRouter.OwnerOrFallback(l.Name, l.Category, overrideID); stationID != nil {
			lc = lc.SetKdsStationID(*stationID)
		}
		saved, saveErr := lc.Save(ctx)
		if saveErr != nil {
			err = fmt.Errorf("orders: create line: %w", saveErr)
			return nil, err
		}
		if err = s.createLineModifiers(ctx, tx, tenantID, saved.ID, l.Modifiers); err != nil {
			return nil, err
		}
		newLines = append(newLines, saved)
	}

	// Recalculate totals from all lines (existing + new). Only tax on EXCLUSIVE lines is added
	// on top — an inclusive line's tax_amount is already inside its total_price, and adding it
	// again would inflate the payable above what the till charged. The order's stored discount,
	// charges and manual order-tax edit are carried through finalizeTotals so the ceiling
	// identity (total = subtotal + tax − discount + charges + round_off) keeps holding.
	//
	// order.Edges.Lines (loaded via WithLines()) includes SOFT-VOIDED lines (VoidOrderLine /
	// SetAsideLine keep them for audit rather than deleting) — each of THOSE handlers correctly
	// decrements the order's totals by the voided value at the time of voiding, but this recompute
	// previously summed every line's FULL total_price regardless of voided_qty, silently restoring
	// the already-deducted voided value back into the order total on the next "Add to Bill" call.
	// That left the order permanently overstated relative to its actual payable lines, which
	// completeOrderIfFullyPaid could then never reach (confirmed live 2026-07-09: order
	// POS-2B2633CDA87A stuck at total_amount=2150 with only 1700 of active, collectible line
	// value — exactly the value of one soft-voided line). Scale each line by its still-active
	// fraction (1.0 when never voided, 0.0 when fully voided, partial otherwise) so a voided
	// line contributes nothing here, matching what the void handlers already assume.
	allLines := append(order.Edges.Lines, newLines...)
	var newSubtotal, newTaxTotal decimal.Decimal
	for _, ol := range allLines {
		activeFraction := 1.0
		if ol.VoidedQty != nil && ol.Quantity > 0 {
			activeFraction = (ol.Quantity - *ol.VoidedQty) / ol.Quantity
			if activeFraction < 0 {
				activeFraction = 0
			}
		}
		newSubtotal = newSubtotal.Add(decimal.NewFromFloat(ol.TotalPrice * activeFraction))
		if ol.TaxAmount != nil && !ol.PriceIncludesTax {
			newTaxTotal = newTaxTotal.Add(decimal.NewFromFloat(*ol.TaxAmount * activeFraction))
		}
	}
	orderTax := decimal.Zero
	if ot, ok := order.Metadata["order_tax"].(map[string]any); ok {
		if amt, ok := ot["amount"].(float64); ok && amt > 0 {
			orderTax = decimal.NewFromFloat(amt)
		}
	}

	// RE-EVALUATE happy hour over ALL lines using each line's own add-time. This is what makes a
	// deal apply to items added to a bill AFTER it was opened (e.g. a tab opened at 15:30, cocktails
	// rung up at 19:00 during the window) — the prior code carried the stored discount unchanged, so
	// those items never earned the deal. The order's stored discount = explicit (manual) + happy
	// hour; we recompute only the happy-hour part and keep any manual discount intact.
	prevHH := hhAmountFromMeta(order.Metadata)
	explicit := decimal.NewFromFloat(order.DiscountTotal).Sub(prevHH)
	if explicit.IsNegative() {
		explicit = decimal.Zero
	}
	newHH, orderMeta, hhErr := s.recomputeStackedHappyHour(ctx, tx, order, allLines)
	if hhErr != nil {
		err = hhErr
		return nil, err
	}
	newDiscount := explicit.Add(newHH)

	totals := finalizeTotals(roundOffFor(ctx, order.TenantID), newSubtotal, newTaxTotal, newDiscount, decimal.NewFromFloat(order.ChargesTotal), orderTax)

	upd := tx.POSOrder.UpdateOneID(order.ID).
		SetSubtotal(totals.Subtotal.InexactFloat64()).
		SetTaxTotal(totals.TaxTotal.InexactFloat64()).
		SetDiscountTotal(newDiscount.InexactFloat64()).
		SetMetadata(orderMeta).
		SetRoundOff(totals.RoundOff.InexactFloat64()).
		SetTotalAmount(totals.TotalAmount.InexactFloat64())
	// Adding items to a bill that was awaiting payment re-opens it — there is now more to pay, so
	// it must not stay pending. A still-draft order is only promoted to "open" for hospitality
	// subtypes (mirrors CreateOrder's own initial-status rule): a plain retail cart is meant to
	// stay "draft" until it's actually checked out, and "open" (unlike "draft") is treated as a
	// committed, reportable sale everywhere downstream (NonCommittedStatus, All-Sales due/
	// outstanding totals, the Record-Payment action) — promoting a never-checked-out retail cart
	// to "open" the moment its price is edited pre-checkout made it falsely appear as a due/
	// outstanding sale (confirmed live: order 000278, a still-uncompleted retail cart, showed
	// "Outstanding: 215,000" and offered Record Payment, which correctly rejected it since no
	// credit sale was ever actually finalized).
	if order.Status == StatusPendingPayment ||
		(order.Status == StatusDraft && s.orderWorkflow(ctx, order.OutletID, string(order.OrderSubtype)).OpenOnCreate) {
		upd = upd.SetStatus(StatusOpen)
	}
	if _, err = upd.Save(ctx); err != nil {
		return nil, fmt.Errorf("orders: update totals: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("orders: commit: %w", err)
	}

	// Reload order with all lines.
	result, err := s.client.POSOrder.Query().
		Where(posorder.ID(order.ID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: reload: %w", err)
	}

	// All lines added to an existing open order fire to KDS immediately.
	// Course-number gating only applies to the initial order submission — once
	// a waiter taps "Add to Bill" on a live order, the kitchen needs to know now.
	if len(newLines) > 0 {
		_ = s.createKDSTicketsForNewLines(ctx, tenantID, result, newLines)
		// Delta kitchen/bar chits for ONLY the added lines (batch-tagged by the first
		// new line's ID so a retried request dedupes but a later add still prints).
		s.enqueueStationTicketsForLines(ctx, tenantID, result, newLines,
			newLines[0].ID.String(), "*** ADDITIONAL ITEMS ***")
	}

	return result, nil
}

// EditOrderLineInput holds the admin-editable fields for a single order line correction.
// Nil fields are left unchanged.
type EditOrderLineInput struct {
	UnitPrice *float64
	Quantity  *float64
}

// EditOrderLineResult carries the pre-edit snapshot alongside the updated rows so the
// caller (HTTP handler) can write a complete before/after audit entry.
type EditOrderLineResult struct {
	Order       *ent.POSOrder
	Line        *ent.POSOrderLine
	BeforePrice float64
	BeforeQty   float64
	BeforeTotal float64
}

// EditOrderLine directly corrects a persisted line's unit price and/or quantity — the
// manager/admin tool for fixing a line that was rung up wrong (e.g. a stale cached
// price), without voiding and re-adding it. Recomputes the order's headline totals the
// same way AddOrderLines does (finalizeTotals), so the ceiling/round-off identity keeps
// holding. Unlike VoidOrderLine's ad-hoc subtract, this path also keeps the line's own
// tax_amount consistent with its (possibly changed) price, at its existing tax_rate.
func (s *Service) EditOrderLine(ctx context.Context, tenantID, orderID, lineID uuid.UUID, input EditOrderLineInput) (*EditOrderLineResult, error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: order not found: %w", err)
	}
	switch order.Status {
	case StatusCompleted, StatusCancelled, StatusVoided, StatusRefunded:
		return nil, fmt.Errorf("orders: cannot edit lines on a %s order", order.Status)
	}

	var target *ent.POSOrderLine
	for _, l := range order.Edges.Lines {
		if l.ID == lineID {
			target = l
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("orders: line not found")
	}
	if target.VoidedQty != nil {
		return nil, fmt.Errorf("orders: cannot edit a voided line")
	}

	beforePrice, beforeQty, beforeTotal := target.UnitPrice, target.Quantity, target.TotalPrice

	newUnitPrice := target.UnitPrice
	if input.UnitPrice != nil {
		if *input.UnitPrice < 0 {
			return nil, fmt.Errorf("orders: unit_price cannot be negative")
		}
		newUnitPrice = *input.UnitPrice
	}
	newQty := target.Quantity
	if input.Quantity != nil {
		if *input.Quantity <= 0 {
			return nil, fmt.Errorf("orders: quantity must be positive")
		}
		newQty = *input.Quantity
	}
	newTotal := decimal.NewFromFloat(newUnitPrice).Mul(decimal.NewFromFloat(newQty))

	// Re-derive tax from the line's existing rate against the NEW total, rather than
	// carrying the stale absolute tax_amount forward — mirrors how CreateOrder/
	// AddOrderLines compute tax_amount from rate × total in the first place.
	newTaxAmount := target.TaxAmount
	if target.TaxRate != nil && *target.TaxRate > 0 {
		rate := decimal.NewFromFloat(*target.TaxRate).Div(decimal.NewFromInt(100))
		amt := newTotal.Mul(rate)
		if target.PriceIncludesTax {
			amt = newTotal.Sub(newTotal.Div(decimal.NewFromInt(1).Add(rate)))
		}
		v := amt.InexactFloat64()
		newTaxAmount = &v
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	lineUpd := tx.POSOrderLine.UpdateOneID(lineID).
		SetUnitPrice(newUnitPrice).
		SetQuantity(newQty).
		SetTotalPrice(newTotal.InexactFloat64())
	if newTaxAmount != nil {
		lineUpd = lineUpd.SetTaxAmount(*newTaxAmount)
	}
	updatedLine, saveErr := lineUpd.Save(ctx)
	if saveErr != nil {
		err = fmt.Errorf("orders: update line: %w", saveErr)
		return nil, err
	}

	// Recompute totals off ALL non-voided lines (the edited line's fresh values substituted
	// in). Voided lines are deliberately excluded here — their own total_price is left
	// untouched by VoidOrderLine (which only adjusts the order headline directly), so
	// summing them back in would silently un-void them the next time totals are rebuilt.
	var newSubtotal, newTaxTotal decimal.Decimal
	for _, l := range order.Edges.Lines {
		if l.VoidedQty != nil {
			continue
		}
		lp, ta, inclusive := l.TotalPrice, l.TaxAmount, l.PriceIncludesTax
		if l.ID == lineID {
			lp, ta, inclusive = updatedLine.TotalPrice, updatedLine.TaxAmount, updatedLine.PriceIncludesTax
		}
		newSubtotal = newSubtotal.Add(decimal.NewFromFloat(lp))
		if ta != nil && !inclusive {
			newTaxTotal = newTaxTotal.Add(decimal.NewFromFloat(*ta))
		}
	}
	orderTax := decimal.Zero
	if ot, ok := order.Metadata["order_tax"].(map[string]any); ok {
		if amt, ok := ot["amount"].(float64); ok && amt > 0 {
			orderTax = decimal.NewFromFloat(amt)
		}
	}
	totals := finalizeTotals(roundOffFor(ctx, order.TenantID), newSubtotal, newTaxTotal, decimal.NewFromFloat(order.DiscountTotal), decimal.NewFromFloat(order.ChargesTotal), orderTax)

	updatedOrder, saveErr := tx.POSOrder.UpdateOneID(order.ID).
		SetSubtotal(totals.Subtotal.InexactFloat64()).
		SetTaxTotal(totals.TaxTotal.InexactFloat64()).
		SetRoundOff(totals.RoundOff.InexactFloat64()).
		SetTotalAmount(totals.TotalAmount.InexactFloat64()).
		Save(ctx)
	if saveErr != nil {
		err = fmt.Errorf("orders: update totals: %w", saveErr)
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("orders: commit: %w", err)
	}

	return &EditOrderLineResult{
		Order:       updatedOrder,
		Line:        updatedLine,
		BeforePrice: beforePrice,
		BeforeQty:   beforeQty,
		BeforeTotal: beforeTotal,
	}, nil
}

// SetOrderDiscountResult carries the pre-edit snapshot alongside the updated order so the
// caller (HTTP handler) can write a complete before/after audit entry.
type SetOrderDiscountResult struct {
	Order          *ent.POSOrder
	BeforeDiscount float64
	BeforeTotal    float64
}

// SetOrderDiscount directly corrects an UNSETTLED order's order-level discount and
// recomputes the headline totals through finalizeTotals — the same identity CreateOrder,
// AddOrderLines and EditOrderLine use — so the discount lands on the order BEFORE payment
// is taken. This is the server side of the resume-sale "✓ save discount" affordance: the
// old flow only carried the typed discount through the create-order payload, so editing
// the discount on a resumed draft silently settled at the stale stored total (root cause
// of the POS-64E2E2E92BF7 over-collection + POS-D3E0CE5CB245 duplicate on 2026-07-14).
func (s *Service) SetOrderDiscount(ctx context.Context, tenantID, orderID uuid.UUID, discount float64) (*SetOrderDiscountResult, error) {
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: order not found: %w", err)
	}
	switch order.Status {
	case StatusCompleted, StatusCancelled, StatusVoided, StatusRefunded:
		return nil, fmt.Errorf("orders: cannot change the discount on a %s order", order.Status)
	}
	if discount < 0 {
		return nil, fmt.Errorf("orders: discount cannot be negative")
	}

	// Same voided-line-aware aggregation as EditOrderLine: voided lines' own total_price is
	// left untouched by VoidOrderLine, so summing them back in would silently un-void them.
	var newSubtotal, newTaxTotal decimal.Decimal
	for _, l := range order.Edges.Lines {
		if l.VoidedQty != nil {
			continue
		}
		newSubtotal = newSubtotal.Add(decimal.NewFromFloat(l.TotalPrice))
		if l.TaxAmount != nil && !l.PriceIncludesTax {
			newTaxTotal = newTaxTotal.Add(decimal.NewFromFloat(*l.TaxAmount))
		}
	}
	orderTax := decimal.Zero
	if ot, ok := order.Metadata["order_tax"].(map[string]any); ok {
		if amt, ok := ot["amount"].(float64); ok && amt > 0 {
			orderTax = decimal.NewFromFloat(amt)
		}
	}
	if decimal.NewFromFloat(discount).GreaterThan(newSubtotal.Add(newTaxTotal).Add(orderTax).Add(decimal.NewFromFloat(order.ChargesTotal))) {
		return nil, fmt.Errorf("orders: discount exceeds the order amount")
	}
	totals := finalizeTotals(roundOffFor(ctx, order.TenantID), newSubtotal, newTaxTotal, decimal.NewFromFloat(discount), decimal.NewFromFloat(order.ChargesTotal), orderTax)

	updated, err := s.client.POSOrder.UpdateOneID(order.ID).
		SetDiscountTotal(discount).
		SetSubtotal(totals.Subtotal.InexactFloat64()).
		SetTaxTotal(totals.TaxTotal.InexactFloat64()).
		SetRoundOff(totals.RoundOff.InexactFloat64()).
		SetTotalAmount(totals.TotalAmount.InexactFloat64()).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: update discount: %w", err)
	}

	return &SetOrderDiscountResult{
		Order:          updated,
		BeforeDiscount: order.DiscountTotal,
		BeforeTotal:    order.TotalAmount,
	}, nil
}

// EffectiveOrderDate returns the calendar day an order counts toward in reports: the
// admin-set business_date override when present, else the offline device-clock time
// (offline_created_at) when the order was rung up offline and synced later, else created_at
// (server ingestion time). Without the offline_created_at step, an order (including a parked
// draft) rung up while offline and only synced once connectivity returns — possibly days
// later, e.g. a draft parked offline today and completed/synced a week later — would report
// under its sync day instead of the day it actually happened, since created_at is stamped at
// server-write time, not real device time. Report/list queries that need to honor a moved sale
// should filter on this precedence rather than raw created_at — see dateRangePredicate in the
// handlers package for the equivalent SQL-level predicate.
func EffectiveOrderDate(o *ent.POSOrder) time.Time {
	if o.BusinessDate != nil {
		return *o.BusinessDate
	}
	if o.OfflineCreatedAt != nil {
		return *o.OfflineCreatedAt
	}
	return o.CreatedAt
}

// MoveOrderDateResult carries the pre-move snapshot so the caller can write a
// complete before/after audit entry.
type MoveOrderDateResult struct {
	Order      *ent.POSOrder
	BeforeDate time.Time
	AfterDate  time.Time
}

// maxMoveDateBackDays bounds how far into the past a sale's reporting date may be
// moved (relative to today in the tenant timezone). A year of slack comfortably
// covers legitimate late-sync/late-settlement corrections while rejecting obvious
// typos (e.g. a wrong year) that would silently corrupt historical reports.
const maxMoveDateBackDays = 366

// tenantLocation resolves the tenant's IANA timezone (projected from auth-api into
// the local tenants table, default Africa/Nairobi) to a *time.Location. Falls back
// through Africa/Nairobi to UTC so date math never fails on a bad/missing zone.
func (s *Service) tenantLocation(ctx context.Context, tenantID uuid.UUID) *time.Location {
	tz := "Africa/Nairobi"
	if t, err := s.client.Tenant.Query().Where(enttenant.ID(tenantID)).Only(ctx); err == nil && t != nil {
		if strings.TrimSpace(t.Timezone) != "" {
			tz = t.Timezone
		}
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	if loc, err := time.LoadLocation("Africa/Nairobi"); err == nil {
		return loc
	}
	return time.UTC
}

// parseAndValidateEffectiveDate parses a "YYYY-MM-DD" calendar day in the given tenant
// timezone and bounds it to a sane window: not in the future, and not more than
// maxMoveDateBackDays before today (both computed against the tenant-local calendar
// day). Shared by MoveOrderDate (retroactive correction) and CreateOrder's optional
// admin/manager backdate-at-entry field — both need the identical "well-formed,
// backdate-only, capped" contract, so the validation lives in exactly one place.
func parseAndValidateEffectiveDate(loc *time.Location, dateStr string) (time.Time, error) {
	newDate, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(dateStr), loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("orders: date must be YYYY-MM-DD")
	}
	nowLocal := time.Now().In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	if newDate.After(today) {
		return time.Time{}, fmt.Errorf("orders: date cannot be in the future")
	}
	if newDate.Before(today.AddDate(0, 0, -maxMoveDateBackDays)) {
		return time.Time{}, fmt.Errorf("orders: date is too far in the past (more than %d days before today)", maxMoveDateBackDays)
	}
	return newDate, nil
}

// MoveOrderDate sets the admin override of which calendar day an order counts toward
// in reports — the tool for correcting a sale that was rung up/settled late (e.g.
// blocked by a missing recipe, or synced from an offline device the next day) so it
// reports under the day it actually happened instead of the day it landed in the
// system. newDateStr is a "YYYY-MM-DD" calendar day interpreted in the TENANT's
// timezone (so the stored business_date lands on the correct absolute instant for a
// non-UTC tenant). Deliberately does NOT touch created_at (immutable server-ingestion
// audit timestamp), amounts, payments, or stock — moving the reporting date carries
// none of the reconciliation risk EditOrderLine's completed-order guard exists for,
// so it is allowed on any order status. Every move is logged on the order itself
// (date_moved_by/at/reason) in addition to the central audit trail the caller writes.
//
// Validation (all in the tenant timezone): the date must be well-formed, must not be
// in the future, and must not be more than maxMoveDateBackDays before today.
func (s *Service) MoveOrderDate(ctx context.Context, tenantID, orderID, actorID uuid.UUID, newDateStr, reason string) (*MoveOrderDateResult, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("orders: reason is required")
	}
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: order not found: %w", err)
	}

	loc := s.tenantLocation(ctx, tenantID)
	newDate, err := parseAndValidateEffectiveDate(loc, newDateStr)
	if err != nil {
		return nil, err
	}

	before := EffectiveOrderDate(order).In(loc)

	now := time.Now().UTC()
	updated, err := s.client.POSOrder.UpdateOneID(orderID).
		SetBusinessDate(newDate).
		SetDateMovedReason(reason).
		SetDateMovedBy(actorID).
		SetDateMovedAt(now).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: move date: %w", err)
	}

	return &MoveOrderDateResult{
		Order:      updated,
		BeforeDate: before,
		AfterDate:  newDate,
	}, nil
}

// UpdateSaleInfoInput is the body for the admin/manager "Edit Sale Info" tool — deliberately
// narrow (never totals/lines/discounts/tax/payment; those stay guarded by the immutability
// checks elsewhere in this file, keyed to eTIMS fiscal signing and GL postings). Pointers
// distinguish "not sent" from "clear to empty" (customer name/phone may be intentionally blanked).
type UpdateSaleInfoInput struct {
	ServedByUserID *uuid.UUID
	CustomerName   *string
	CustomerPhone  *string
	Reason         string
}

// UpdateSaleInfoResult carries the pre-edit snapshot for a complete before/after audit entry.
type UpdateSaleInfoResult struct {
	Order  *ent.POSOrder
	Before map[string]any
	After  map[string]any
}

// updateSaleInfoBlockedStatuses — the ONLY statuses this tool refuses. Unlike EditOrderLine/
// SetOrderDiscount (which lock out at completion because they touch money), served-by/customer
// are non-financial attribution fields safe to correct on a draft, an open bill, OR a completed
// sale — voided/cancelled/refunded sales are reversed/dead records not worth correcting.
var updateSaleInfoBlockedStatuses = map[string]bool{
	StatusVoided: true, StatusCancelled: true, StatusRefunded: true,
}

// UpdateSaleInfo lets an admin/manager (pos.orders.manage — enforced at the route) correct WHO
// served a sale and the customer on file, e.g. a cashier forgot to log in as themselves, or a
// walk-in's name/phone was mistyped. Deliberately narrow: never totals, line items, discounts,
// tax, or payments — those remain immutable once completed (see EditOrderLine/SetOrderDiscount's
// status guards, keyed to eTIMS fiscal signing and GL postings). Unlike MoveOrderDate, this tool
// has no dedicated *_by/*_at/*_reason columns on the order itself — the caller writes a complete
// audit.Entry from this result's Before/After instead, which is sufficient since no OTHER code
// path needs to read "who last corrected the served-by/customer fields" back off the order.
//
// CustomerPhone is NOT actually a non-financial field on an on-account order: recordCreditSale
// already posted a treasury AR debt keyed on the ORIGINAL phone/CRM contact by the time this tool
// can run. Silently repointing the local order's phone here orphans that already-posted invoice —
// treasury keeps billing the old customer forever, the new (correct) customer is never charged,
// and the mismatch is invisible from either customer's own account (each nets out fine on its own,
// so it only surfaces as a fleet-wide aggregate discrepancy). Confirmed live 2026-09-14
// (boi-enterprises order 002426): billed to MR MUNA WEBUYE at creation, corrected to MR MESHARK
// WEBUYE 46 minutes later via this exact endpoint (reason "k") — the 11,390 KES credit-sale invoice
// stayed on Muna's account, never moved. Same failure shape a prior session hit once before and
// couldn't root-cause (MR SAMMON MALABA / MR SOLOMON NG'ETHE, 2026-09-11) — this is that bug,
// finally pinned down. So: reject a phone change outright once the order is on_account (a real AR
// debt exists under the current phone) — moving that debt to the new customer needs a deliberate
// treasury-side transfer (write off the old customer, re-post to the new one), not a silent field
// edit through an admin tool whose whole design assumes customer identity has no GL consequence.
func (s *Service) UpdateSaleInfo(ctx context.Context, tenantID, orderID uuid.UUID, input UpdateSaleInfoInput) (*UpdateSaleInfoResult, error) {
	if strings.TrimSpace(input.Reason) == "" {
		return nil, fmt.Errorf("orders: reason is required")
	}
	order, err := s.client.POSOrder.Query().
		Where(posorder.ID(orderID), posorder.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: order not found: %w", err)
	}
	if input.CustomerPhone != nil && IsOnAccount(order.Metadata) {
		currentPhone := ""
		if order.CustomerPhone != nil {
			currentPhone = strings.TrimSpace(*order.CustomerPhone)
		}
		if strings.TrimSpace(*input.CustomerPhone) != currentPhone {
			return nil, fmt.Errorf("orders: cannot reassign the customer on an on-account sale — a treasury AR debt is already posted to %s; contact support to transfer the debt before correcting the customer", currentPhone)
		}
	}
	if updateSaleInfoBlockedStatuses[string(order.Status)] {
		return nil, fmt.Errorf("orders: cannot edit sale info on a %s order", order.Status)
	}

	before := map[string]any{
		"served_by_user_id": order.ServedByUserID,
		"customer_name":     order.CustomerName,
		"customer_phone":    order.CustomerPhone,
	}
	after := map[string]any{}

	upd := s.client.POSOrder.UpdateOneID(orderID)
	changed := false
	if input.ServedByUserID != nil {
		upd = upd.SetServedByUserID(*input.ServedByUserID)
		after["served_by_user_id"] = *input.ServedByUserID
		changed = true
	}
	if input.CustomerName != nil {
		upd = upd.SetCustomerName(*input.CustomerName)
		after["customer_name"] = *input.CustomerName
		changed = true
	}
	if input.CustomerPhone != nil {
		upd = upd.SetCustomerPhone(*input.CustomerPhone)
		after["customer_phone"] = *input.CustomerPhone
		changed = true
	}
	if !changed {
		return nil, fmt.Errorf("orders: nothing to update")
	}

	updated, err := upd.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("orders: update sale info: %w", err)
	}
	return &UpdateSaleInfoResult{Order: updated, Before: before, After: after}, nil
}

// createKDSTicketsForNewLines creates KDS tickets for a specific subset of lines
// (used when adding items to an existing bill — always creates new tickets, never deduplicates).
func (s *Service) createKDSTicketsForNewLines(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, newLines []*ent.POSOrderLine) error {
	return s.issueKDSTickets(ctx, tenantID, order, newLines, kdsIssue{})
}

// FireCourseKDS creates KDS tickets for order lines with course_number == course,
// routing each line to the correct station based on kds_station_id / category_filter.
// The order must be queried with WithLines() before calling.
func (s *Service) FireCourseKDS(ctx context.Context, tenantID uuid.UUID, order *ent.POSOrder, course int) error {
	courseLines := make([]*ent.POSOrderLine, 0)
	for _, l := range order.Edges.Lines {
		if l.CourseNumber == course {
			courseLines = append(courseLines, l)
		}
	}
	if len(courseLines) == 0 {
		return nil
	}

	if err := s.issueKDSTickets(ctx, tenantID, order, courseLines, kdsIssue{course: course}); err != nil {
		return err
	}
	// Printer-only stations get the fired course as a delta chit too (same gap as
	// add-to-bill: KDS screens got the ticket, paper kitchens got nothing). A re-fire
	// of the same course intentionally dedupes on the course-number batch tag.
	s.enqueueStationTicketsForLines(ctx, tenantID, order, courseLines,
		fmt.Sprintf("course-%d", course), fmt.Sprintf("*** COURSE %d FIRED ***", course))
	return nil
}

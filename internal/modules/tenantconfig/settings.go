package tenantconfig

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ── Cashier limits (C32) ──────────────────────────────────────────────────────────────────────

// Cashier actions a limit can cover.
const (
	ActionDiscount         = "discount"
	ActionPriceOverride    = "price_override"
	ActionVoid             = "void"
	ActionReturn           = "return"
	ActionCreditSale       = "credit_sale"
	ActionDrawerOpen       = "drawer_open"
	ActionCreditAboveLimit = "credit_above_limit"
	ActionSupplierPayment  = "supplier_payment"
	ActionRuleChange       = "rule_change"
)

// Limits is what one till's cashier may do alone. A nil field adds no limit beyond the outlet's
// existing settings; a limit of 0 means every such action needs approval.
type Limits struct {
	MaxDiscountPercent  *float64 `json:"max_discount_percent,omitempty"`
	PriceOverride       string   `json:"price_override,omitempty"` // "" or "allowed": no extra gate; "approval"
	VoidMaxAmount       *float64 `json:"void_max_amount,omitempty"`
	ReturnMaxAmount     *float64 `json:"return_max_amount,omitempty"`
	CreditSaleMaxAmount *float64 `json:"credit_sale_max_amount,omitempty"`
	DrawerOpen          string   `json:"drawer_open,omitempty"` // "" or "allowed"; "approval" for a no-sale open
}

// CashierLimits is the tenant setting. Outlets and Terminals (keyed by outlet id and device id)
// override the default field by field; the terminal settings screen edits the Terminals entry.
type CashierLimits struct {
	Enabled   bool              `json:"enabled"`
	Default   Limits            `json:"default"`
	Outlets   map[string]Limits `json:"outlets,omitempty"`
	Terminals map[string]Limits `json:"terminals,omitempty"`
}

// DefaultCashierLimits is off: today's outlet settings and manager gates apply unchanged.
func DefaultCashierLimits() CashierLimits {
	return CashierLimits{Enabled: false, Outlets: map[string]Limits{}, Terminals: map[string]Limits{}}
}

func overlay(base, top Limits) Limits {
	if top.MaxDiscountPercent != nil {
		base.MaxDiscountPercent = top.MaxDiscountPercent
	}
	if top.PriceOverride != "" {
		base.PriceOverride = top.PriceOverride
	}
	if top.VoidMaxAmount != nil {
		base.VoidMaxAmount = top.VoidMaxAmount
	}
	if top.ReturnMaxAmount != nil {
		base.ReturnMaxAmount = top.ReturnMaxAmount
	}
	if top.CreditSaleMaxAmount != nil {
		base.CreditSaleMaxAmount = top.CreditSaleMaxAmount
	}
	if top.DrawerOpen != "" {
		base.DrawerOpen = top.DrawerOpen
	}
	return base
}

// For returns the limits of one till: the default, then the outlet's, then the terminal's.
func (c CashierLimits) For(outletID, deviceID string) Limits {
	l := c.Default
	if o, ok := c.Outlets[outletID]; ok && outletID != "" {
		l = overlay(l, o)
	}
	if t, ok := c.Terminals[deviceID]; ok && deviceID != "" {
		l = overlay(l, t)
	}
	return l
}

// Exceeds reports whether an action of this size is beyond the till's limit and, if so, a short
// description of the limit hit. amount is money; percent is used by the discount ceiling.
func (c CashierLimits) Exceeds(outletID, deviceID, action string, amount, percent float64) (bool, string) {
	if !c.Enabled {
		return false, ""
	}
	l := c.For(outletID, deviceID)
	over := func(max *float64, v float64) bool { return max != nil && v > *max+0.001 }
	switch action {
	case ActionDiscount:
		if over(l.MaxDiscountPercent, percent) {
			return true, fmt.Sprintf("discount above %.2f%%", *l.MaxDiscountPercent)
		}
	case ActionPriceOverride:
		if l.PriceOverride == "approval" {
			return true, "price changes need approval on this till"
		}
	case ActionVoid:
		if over(l.VoidMaxAmount, amount) {
			return true, fmt.Sprintf("void above %.2f", *l.VoidMaxAmount)
		}
	case ActionReturn:
		if over(l.ReturnMaxAmount, amount) {
			return true, fmt.Sprintf("return above %.2f", *l.ReturnMaxAmount)
		}
	case ActionCreditSale:
		if over(l.CreditSaleMaxAmount, amount) {
			return true, fmt.Sprintf("credit sale above %.2f", *l.CreditSaleMaxAmount)
		}
	case ActionDrawerOpen:
		if l.DrawerOpen == "approval" {
			return true, "opening the drawer without a sale needs approval on this till"
		}
	}
	return false, ""
}

// ── Approval ladder (C32) ─────────────────────────────────────────────────────────────────────

// Level is one rung of the ladder and the staff roles that approve at it.
type Level struct {
	Key   string   `json:"key"`
	Label string   `json:"label"`
	Roles []string `json:"roles"`
}

// Rule routes an action at or above MinAmount to its levels, in order. Action "*" matches any.
type Rule struct {
	Action            string   `json:"action"`
	MinAmount         float64  `json:"min_amount"`
	Levels            []string `json:"levels"`
	ApprovalsPerLevel int      `json:"approvals_per_level,omitempty"`
}

// ApprovalLadder is the tenant setting.
type ApprovalLadder struct {
	Levels          []Level  `json:"levels"`
	Rules           []Rule   `json:"rules"`
	CriticalActions []string `json:"critical_actions"`
	OwnerLevel      string   `json:"owner_level"`
	ExpiryMinutes   int      `json:"expiry_minutes"`
}

// DefaultApprovalLadder: a branch manager approves everything; critical actions also need the owner.
func DefaultApprovalLadder() ApprovalLadder {
	return ApprovalLadder{
		Levels: []Level{
			{Key: "branch_manager", Label: "Branch manager", Roles: []string{"manager", "store_manager", "pos_admin", "outlet_manager"}},
			{Key: "hq_accounts", Label: "HQ accounts or brand manager", Roles: []string{"accountant", "finance", "hq_accounts", "brand_manager"}},
			{Key: "owner", Label: "Owner", Roles: []string{"owner", "admin", "super_admin", "superuser"}},
		},
		Rules:           []Rule{{Action: "*", MinAmount: 0, Levels: []string{"branch_manager"}}},
		CriticalActions: []string{ActionCreditAboveLimit, ActionSupplierPayment, ActionRuleChange},
		OwnerLevel:      "owner",
		ExpiryMinutes:   240,
	}
}

// Route returns the levels an action of this amount must pass, how many approvals each level
// needs, and whether the action is critical (owner as final approver).
func (l ApprovalLadder) Route(action string, amount float64) (levels []string, perLevel int, critical bool) {
	var best *Rule
	rules := append([]Rule(nil), l.Rules...)
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].MinAmount < rules[j].MinAmount })
	for i := range rules {
		r := rules[i]
		if r.Action != action && r.Action != "*" {
			continue
		}
		if amount+0.001 < r.MinAmount {
			continue
		}
		// A specific rule beats "*" at the same threshold; a higher threshold beats a lower one.
		if best == nil || r.MinAmount > best.MinAmount || (r.MinAmount == best.MinAmount && best.Action == "*" && r.Action != "*") {
			best = &rules[i]
		}
	}
	perLevel = 1
	if best != nil {
		levels = append(levels, best.Levels...)
		if best.ApprovalsPerLevel > 1 {
			perLevel = best.ApprovalsPerLevel
		}
	}
	for _, c := range l.CriticalActions {
		if c == action {
			critical = true
		}
	}
	owner := l.OwnerLevel
	if owner == "" {
		owner = "owner"
	}
	if critical && (len(levels) == 0 || levels[len(levels)-1] != owner) {
		levels = append(levels, owner)
	}
	if len(levels) == 0 {
		levels = []string{l.firstLevel()}
	}
	return levels, perLevel, critical
}

// validate checks what would otherwise fail later at the till.
func (l ApprovalLadder) validate() error {
	known := map[string]bool{}
	for _, lv := range l.Levels {
		if lv.Key == "" || len(lv.Roles) == 0 {
			return errors.New("every ladder level needs a key and at least one role")
		}
		known[lv.Key] = true
	}
	for _, rule := range l.Rules {
		for _, lv := range rule.Levels {
			if !known[lv] {
				return fmt.Errorf("rule for %s names an unknown level %s", rule.Action, lv)
			}
		}
	}
	if l.OwnerLevel != "" && !known[l.OwnerLevel] {
		return errors.New("owner level must be one of the ladder levels")
	}
	return nil
}

func (l ApprovalLadder) firstLevel() string {
	if len(l.Levels) > 0 {
		return l.Levels[0].Key
	}
	return "branch_manager"
}

// CanApprove reports whether a staff role approves at level.
func (l ApprovalLadder) CanApprove(level, role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	for _, lv := range l.Levels {
		if lv.Key != level {
			continue
		}
		for _, r := range lv.Roles {
			if strings.EqualFold(r, role) {
				return true
			}
		}
	}
	return false
}

// LevelLabel names a level for people.
func (l ApprovalLadder) LevelLabel(level string) string {
	for _, lv := range l.Levels {
		if lv.Key == level && lv.Label != "" {
			return lv.Label
		}
	}
	return level
}

// ── Paybill account reference (C12) ───────────────────────────────────────────────────────────

// C2BAccountRef decides the account reference printed on a credit sale. A customer who pays the
// paybill with that reference settles the sale automatically.
type C2BAccountRef struct {
	Enabled   bool   `json:"enabled"`
	Format    string `json:"format"`    // tokens: {order_number}, {outlet_code}
	Shortcode string `json:"shortcode"` // paybill the reference is valid on; empty = any of the tenant's own
}

// DefaultC2BAccountRef is off; when enabled the reference is the sale's number.
func DefaultC2BAccountRef() C2BAccountRef {
	return C2BAccountRef{Enabled: false, Format: "{order_number}"}
}

// validate renders the format for a sample sale.
func (c C2BAccountRef) validate() error {
	_, err := c.Reference("000001", "HQ")
	return err
}

var nonRef = regexp.MustCompile(`[^A-Za-z0-9-]`)

// Reference renders the format for one sale. Safaricom accepts at most 20 characters, so longer
// results are refused rather than cut.
func (c C2BAccountRef) Reference(orderNumber, outletCode string) (string, error) {
	f := c.Format
	if strings.TrimSpace(f) == "" {
		f = "{order_number}"
	}
	if !strings.Contains(f, "{order_number}") {
		return "", fmt.Errorf("account reference format must contain {order_number}")
	}
	out := strings.NewReplacer("{order_number}", orderNumber, "{outlet_code}", outletCode).Replace(f)
	out = strings.ToUpper(nonRef.ReplaceAllString(out, ""))
	if out == "" || len(out) > 20 {
		return "", fmt.Errorf("account reference %q must be 1 to 20 letters or digits", out)
	}
	return out, nil
}

// ── Off-system receipts (C11) ─────────────────────────────────────────────────────────────────

// OffSystemReceipts switches hand-written sales capture on for a tenant.
type OffSystemReceipts struct {
	Enabled      bool `json:"enabled"`
	RequirePhoto bool `json:"require_photo"`
	// Tolerance is how far sheet, lines and bank totals may differ before Reconcile flags them.
	Tolerance float64 `json:"tolerance"`
}

// DefaultOffSystemReceipts is off.
func DefaultOffSystemReceipts() OffSystemReceipts {
	return OffSystemReceipts{Enabled: false, RequirePhoto: true, Tolerance: 1}
}

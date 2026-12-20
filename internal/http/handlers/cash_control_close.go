package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
	"github.com/bengobox/pos-service/internal/modules/docs"
)

// Close-of-day deposit instruction (C10) and variance reason codes (C6), shared by the drawer,
// shift and day closes. treasury-api owns both; a close never waits long or fails on them.

const (
	// depositInstructionKey holds the instruction on a closed drawer or shift (metadata).
	depositInstructionKey = "deposit_instruction"
	// varianceReasonKey holds the C6 reason code chosen for a close's variance.
	varianceReasonKey = "variance_reason_code"
)

// treasuryTenant is the tenant as treasury's S2S routes take it: the slug when known, else the
// tenant segment of the path (slug or id).
func treasuryTenant(r *http.Request) string {
	if s := httpware.GetTenantSlug(r.Context()); s != "" {
		return s
	}
	return chi.URLParam(r, "tenantID")
}

// closeDepositInstruction asks treasury for the outlet's instruction for the close's business day
// (in the tenant's time zone). nil when cash allocation is off, treasury is unreachable or slow.
func closeDepositInstruction(r *http.Request, db *ent.Client, cc *cashcontrol.Client, outletID uuid.UUID, at time.Time) map[string]any {
	if cc == nil || outletID == uuid.Nil {
		return nil
	}
	day := at.In(requestTenantLocation(r, db)).Format("2006-01-02")
	inst := cc.ForClose(r.Context(), treasuryTenant(r), outletID, day)
	if inst == nil {
		return nil
	}
	return inst.Summary()
}

// depositInstructionPairs renders a stored instruction for the printed close slip: one line per
// destination, then the shortfall carried forward and what is left for purchases.
func depositInstructionPairs(meta map[string]any) []docs.KV {
	inst, ok := meta[depositInstructionKey].(map[string]any)
	if !ok {
		return nil
	}
	num := func(v any) float64 {
		f, _ := v.(float64)
		return f
	}
	pairs := []docs.KV{}
	if lines, ok := inst["lines"].([]any); ok {
		for _, l := range lines {
			m, ok := l.(map[string]any)
			if !ok {
				continue
			}
			label, _ := m["label"].(string)
			v := fmtAmount(num(m["instructed"]))
			if s := num(m["shortfall"]); s > 0 {
				v += " (short " + fmtAmount(s) + ")"
			}
			pairs = append(pairs, docs.KV{Label: label, Value: v})
		}
	}
	if len(pairs) == 0 && num(inst["deposit_total"]) == 0 {
		return nil
	}
	pairs = append(pairs,
		docs.KV{Label: "Deposit Total", Value: fmtAmount(num(inst["deposit_total"])), Bold: true, Rule: true},
		docs.KV{Label: "Shortfall Carried Forward", Value: fmtAmount(num(inst["shortfall_total"]))},
		docs.KV{Label: "Available for Purchases", Value: fmtAmount(num(inst["available_for_purchases"])), Bold: true},
	)
	return pairs
}

// cleanReasonCode keeps a reason code to the shape treasury issues (short, no spaces).
func cleanReasonCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) > 64 || strings.ContainsAny(code, " \t\n") {
		return ""
	}
	return code
}

// CashControlHandler serves the till's read of treasury's variance reasons.
type CashControlHandler struct {
	log *zap.Logger
	cc  *cashcontrol.Client
}

func NewCashControlHandler(log *zap.Logger, cc *cashcontrol.Client) *CashControlHandler {
	return &CashControlHandler{log: log, cc: cc}
}

// RegisterRoutes mounts GET /{tenant}/pos/cash-control/variance-reasons.
func (h *CashControlHandler) RegisterRoutes(pos chi.Router) {
	pos.Get("/cash-control/variance-reasons", h.VarianceReasons)
}

// VarianceReasons handles GET /{tenant}/pos/cash-control/variance-reasons?applies_to=drawer_close:
// the tenant's active reason codes for a close's variance. An empty list when treasury has none or
// cannot be reached, so the close screen simply falls back to its free-text note.
func (h *CashControlHandler) VarianceReasons(w http.ResponseWriter, r *http.Request) {
	appliesTo := r.URL.Query().Get("applies_to")
	switch appliesTo {
	case "", "drawer_close", "daily_close":
	default:
		jsonError(w, "applies_to must be drawer_close or daily_close", http.StatusBadRequest)
		return
	}
	if h.cc == nil {
		jsonOK(w, map[string]any{"reasons": []any{}})
		return
	}
	reasons, err := h.cc.Reasons(r.Context(), treasuryTenant(r), appliesTo)
	if err != nil {
		h.log.Warn("variance reasons unavailable", zap.Error(err))
		jsonOK(w, map[string]any{"reasons": []any{}})
		return
	}
	jsonOK(w, map[string]any{"reasons": reasons})
}

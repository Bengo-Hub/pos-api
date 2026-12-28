package handlers

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	sharedcache "github.com/Bengo-Hub/cache"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	entcommrec "github.com/bengobox/pos-service/internal/ent/commissionrecord"
	"github.com/bengobox/pos-service/internal/ent/posdevicesession"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posorderline"
	"github.com/bengobox/pos-service/internal/ent/posrefund"
	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	ordersmod "github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/shifts"
)

type ReportsHandler struct {
	log       *zap.Logger
	db        *ent.Client
	inventory brandResolver
	rbac      outletmw.PermissionChecker
	cache     *sharedcache.Aside
	targets   salesTargets
	// recapS2S serves MarketFlow's Year in Review routes; the router mounts them behind the
	// service key when set.
	recapS2S RecapS2SRoutes
}

// RecapS2SRoutes are MarketFlow's Year in Review routes: one customer's year
// (RecapHandler.S2SCustomer) and the business's year (RecapHandler.S2SBusiness).
type RecapS2SRoutes struct {
	Customer http.HandlerFunc
	Business http.HandlerFunc
}

// SetCache wires the shared Redis cache used for the dashboard summary (nil disables caching).
func (h *ReportsHandler) SetCache(c *sharedcache.Aside) { h.cache = c }

// salesTargets answers the revenue planned for a period. Targets are revenue lines of treasury's
// budgets; the POS only shows them.
type salesTargets interface {
	SalesTarget(ctx context.Context, tenantSlug, outletID, from, to string) (float64, error)
}

// SetSalesTargets wires the treasury client that answers sales targets.
func (h *ReportsHandler) SetSalesTargets(t salesTargets) { h.targets = t }

// targetProgress adds the sales target of the window to the summary, with the net sales it is
// compared with. Nothing is added when no target is set or treasury does not answer in time: the
// summary never waits for it longer than two seconds.
func (h *ReportsHandler) targetProgress(ctx context.Context, summary map[string]any, tenantID, outletID uuid.UUID, from, to time.Time, orders []*ent.POSOrder) {
	if h.targets == nil {
		return
	}
	tenant, err := h.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return
	}
	outlet := ""
	if outletID != uuid.Nil {
		outlet = outletID.String()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// The window's end is exclusive, so midnight still belongs to the day before.
	target, err := h.targets.SalesTarget(ctx, tenant.Slug, outlet, from.Format(time.DateOnly), to.Add(-time.Second).Format(time.DateOnly))
	if err != nil {
		h.log.Warn("summary: sales target not shown", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return
	}
	if target <= 0 {
		return
	}
	var net float64
	for _, o := range orders {
		net += o.TotalAmount - o.TaxTotal
	}
	summary["sales_target"] = target
	summary["net_sales"] = math.Round(net*100) / 100
	summary["sales_target_pct"] = math.Round(net/target*1000) / 10
}

// SetRecapS2S wires the Year in Review routes for MarketFlow.
func (h *ReportsHandler) SetRecapS2S(routes RecapS2SRoutes) { h.recapS2S = routes }

// RecapS2S is MarketFlow's Year in Review routes; a nil field is a route not wired.
func (h *ReportsHandler) RecapS2S() RecapS2SRoutes {
	if h == nil {
		return RecapS2SRoutes{}
	}
	return h.recapS2S
}

// SetRBAC wires the permission checker so GetSummary can scope a cashier's KPI card to their own
// sales (same ownOrdersScope predicate ListOrders/OrdersSummary already use) instead of always
// showing the whole outlet's day totals regardless of role.
func (h *ReportsHandler) SetRBAC(rbac outletmw.PermissionChecker) { h.rbac = rbac }

// brandResolver resolves sku → brand name (satisfied by the inventory S2S client). Kept as a
// narrow interface so reports don't depend on the whole inventory client and it can be nil.
type brandResolver interface {
	GetBrandsBySKU(ctx context.Context, tenantID string, skus []string) (map[string]string, error)
}

// SetInventoryClient wires the inventory S2S client used to resolve brands for the
// register-details "products sold by brand" section.
func (h *ReportsHandler) SetInventoryClient(inv brandResolver) {
	h.inventory = inv
}

func NewReportsHandler(log *zap.Logger, db *ent.Client) *ReportsHandler {
	return &ReportsHandler{log: log, db: db}
}

// growthPctCap bounds the magnitude of a displayed period-over-period growth percentage. A
// near-zero (but nonzero) previous-period baseline — a brand-new tenant, a month with only a
// handful of migrated/backfilled records — produces a mathematically "correct" but meaningless
// figure (four-to-six-digit percentages observed live on boi-enterprises' Monthly view: 44366%,
// 147633%, 810501%). Past this bound the number no longer tells the owner anything about real
// growth, so it's suppressed (nil) rather than shown — the frontend's KPICard already omits the
// trend badge entirely when the value is nil, matching how it already omits it when there's no
// trend at all (e.g. "Items Sold").
const growthPctCap = 1000.0

// growthPct returns the percentage change from prev to cur, or nil when the result exceeds
// growthPctCap — see its doc comment. Caller must ensure prev > 0 (division by zero is the
// caller's existing guard, kept separate so this stays a pure "is this worth showing" helper).
func growthPct(cur, prev float64) *float64 {
	pct := (cur - prev) / prev * 100
	if math.Abs(pct) > growthPctCap {
		return nil
	}
	return &pct
}

// GetSummary handles GET /{tenantID}/pos/reports/summary
// Returns a KPI snapshot for the given window: total revenue, order count, avg ticket, active
// shifts, and growth vs. the immediately preceding period of equal length.
// Query params: from, to (RFC3339 or YYYY-MM-DD) — optional. Omitting both preserves the
// original "today vs. yesterday" behavior every existing caller (dashboard KPI cards, the
// cashier overview tab) already relies on. Passing an explicit range (the dashboard's new
// day/week/month/… filter) compares that range against an equal-length window immediately
// before it instead.
func (h *ReportsHandler) GetSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	loc := tenantLocation(r.Context(), h.db, tid)
	now := time.Now().In(loc)
	todayStart := startOfDayIn(now, loc)

	curFrom, curTo := todayStart, now
	var prevFrom, prevTo time.Time
	fromParam, toParam := r.URL.Query().Get("from"), r.URL.Query().Get("to")
	if fromParam == "" && toParam == "" {
		// Default: today-so-far vs. the whole of yesterday — unchanged from before this
		// endpoint accepted a range.
		prevFrom, prevTo = todayStart.AddDate(0, 0, -1), todayStart
	} else {
		if fromParam != "" {
			if t, perr := time.Parse(time.RFC3339, fromParam); perr == nil {
				curFrom = t
			} else if t, perr := parseDayStartIn(fromParam, loc); perr == nil {
				curFrom = t
			}
		}
		if toParam != "" {
			if t, perr := time.Parse(time.RFC3339, toParam); perr == nil {
				curTo = t
			} else if t, perr := parseDayStartIn(toParam, loc); perr == nil {
				curTo = t.Add(24*time.Hour - time.Second)
			}
		}
		if !curTo.After(curFrom) {
			curTo = curFrom.Add(24 * time.Hour)
		}
		// Comparison window: the equal-length period immediately preceding the selected range.
		dur := curTo.Sub(curFrom)
		prevFrom, prevTo = curFrom.Add(-dur), curFrom
	}

	var outletFilters []predicate.POSOrder
	outletKey := "all"
	if oid := parseOutletFilter(r); oid != uuid.Nil {
		outletFilters = []predicate.POSOrder{posorder.OutletID(oid)}
		outletKey = oid.String()
	}
	// A view_own-only principal (plain cashier, outlet not configured for outlet-wide visibility)
	// gets THEIR OWN sales summary here, not the whole outlet/tenant's day totals — the same
	// ownOrdersScope predicate ListOrders/OrdersSummary already apply to the sales list, so the
	// Dashboard KPI card a cashier lands on can never disagree with what they're allowed to see
	// on the Sales list itself.
	if ownPred, scoped := ownOrdersScope(r, h.rbac, h.db); scoped {
		outletFilters = append(outletFilters, ownPred)
	}

	// WithLines() so the same order fetch can also feed the gross-profit calculation below
	// (AttributeOrderLines + resolveUnitCostsBySKU — the exact cost/profit machinery
	// MostProfitableItems/SalesByHour already use) without a second query.
	// The KPI card is opened by every terminal and dashboard, and computing it loads every
	// completed order (with lines) for two periods. It is cached briefly (stale-while-
	// revalidate: one refresh at a time fleet-wide). The key carries every dimension the result
	// depends on: tenant, the outlet filter, the own-sales user when ownOrdersScope applies, and
	// the requested window (today's date for the default "today so far" view), so a cashier's
	// own figures are never served to a manager or another outlet.
	ownKey := "-"
	if _, scoped := ownOrdersScope(r, h.rbac, h.db); scoped {
		if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil {
			ownKey = claims.Subject
		}
	}
	window := fromParam + "|" + toParam
	if fromParam == "" && toParam == "" {
		window = "today:" + todayStart.Format("2006-01-02")
	}
	cacheKey := "pos:report:summary:" + tid.String() + ":" + outletKey + ":" + ownKey + ":" + window
	result, err := sharedcache.GetOrSetStale(r.Context(), h.cache, cacheKey, sharedcache.TTLOperational, time.Minute,
		func(ctx context.Context) (map[string]any, error) {
			queryOrders := func(from, to time.Time) ([]*ent.POSOrder, float64, error) {
				preds := append([]predicate.POSOrder{
					posorder.TenantID(tid),
					posorder.StatusEQ("completed"),
					effectiveDateGTE(from),
					effectiveDateLT(to),
				}, outletFilters...)
				orders, qErr := h.db.POSOrder.Query().Where(preds...).WithLines().All(ctx)
				if qErr != nil {
					return nil, 0, qErr
				}
				var total float64
				for _, o := range orders {
					total += o.TotalAmount
				}
				return orders, total, nil
			}

			curOrderList, curRev, err := queryOrders(curFrom, curTo)
			if err != nil {
				h.log.Error("summary: current-period revenue query failed", zap.Error(err))
				return nil, err
			}
			curOrders := len(curOrderList)

			prevOrderList, prevRev, err := queryOrders(prevFrom, prevTo)
			if err != nil {
				h.log.Error("summary: previous-period revenue query failed", zap.Error(err))
				return nil, err
			}
			prevOrders := len(prevOrderList)

			activeShifts, err := h.db.POSDeviceSession.Query().
				Where(
					posdevicesession.TenantID(tid),
					posdevicesession.SessionStatusEQ("open"),
				).Count(ctx)
			if err != nil {
				h.log.Warn("summary: active sessions query failed", zap.Error(err))
				activeShifts = 0
			}

			var avgTicket float64
			if curOrders > 0 {
				avgTicket = curRev / float64(curOrders)
			}

			var revenueGrowth, ordersGrowth *float64
			if prevRev > 0 {
				revenueGrowth = growthPct(curRev, prevRev)
			}
			if prevOrders > 0 {
				ordersGrowth = growthPct(float64(curOrders), float64(prevOrders))
			}

			// Total UNITS sold in the window (outlet-scoped, same completed-order predicate) — a
			// meaningful, never-misleading retail throughput stat that replaced the old tenant-wide
			// "items below reorder" card (which counted every catalogue item across all outlets and read
			// as a scary, meaningless 200). Best-effort: a query hiccup just yields 0.
			itemsSold, _ := h.db.POSOrderLine.Query().
				Where(posorderline.HasOrderWith(append([]predicate.POSOrder{
					posorder.TenantID(tid),
					posorder.StatusEQ("completed"),
					effectiveDateGTE(curFrom),
					effectiveDateLT(curTo),
				}, outletFilters...)...)).
				Aggregate(ent.Sum(posorderline.FieldQuantity)).
				Float64(ctx)

			// Gross profit (revenue - COGS) — the headline "how did this period actually go" number
			// owners check, replacing the old average-basket-value card that told them nothing about
			// profitability. Same void-aware attribution + real per-sku cost resolution (GOODS
			// cost_price vs RECIPE cost_per_portion) as MostProfitableItems/SalesByHour, so this figure
			// never disagrees with those reports.
			//
			// Cost lookup is scoped to only the SKUs actually sold in EITHER window (cheap, in-memory —
			// both order lists are already loaded via WithLines()) and resolved from the local
			// POSCatalogOverride cache, not a live inventory-api catalog walk — see resolveUnitCostsBySKU.
			costBySKU := resolveUnitCostsBySKU(ctx, h.db, tid, collectOrderSKUs(curOrderList, prevOrderList))
			// Same per-order Currency override pattern as MostProfitableItems/MostProfitablePDF — the
			// dashboard must label these figures with the tenant's actual currency, not assume KES.
			currency := "KES"
			var curLines, prevLines []AttributedLine
			for _, o := range curOrderList {
				if o.Currency != "" {
					currency = o.Currency
				}
				curLines = append(curLines, AttributeOrderLines(o)...)
			}
			for _, o := range prevOrderList {
				prevLines = append(prevLines, AttributeOrderLines(o)...)
			}
			// SumLineProfits nets VAT out of revenue before subtracting cost (see LineProfit) — the same
			// centralized formula MostProfitableItems/SalesByHour/SalesSummary/etc. use, so this figure can
			// never disagree with them, and can never again silently equal revenue just because a sold
			// SKU's cost never made it into the local cache (SKUsMissingCost surfaces that instead).
			curTotals := SumLineProfits(curLines, costBySKU)
			prevTotals := SumLineProfits(prevLines, costBySKU)
			var grossProfitGrowth *float64
			if prevTotals.Profit > 0 {
				grossProfitGrowth = growthPct(curTotals.Profit, prevTotals.Profit)
			}

			// Sales due: what customers still owe on POS sales made in the selected period, in the
			// same outlet and own-sales scope as the figures above. sales_due_all_open keeps the
			// figure for every unpaid sale up to the period end. Best-effort like items_sold: a
			// query hiccup yields 0.
			salesDue, dueErr := openSalesDue(ctx, h.db, h.log, tid, outletFilters, curFrom, curTo)
			if dueErr != nil {
				h.log.Warn("summary: sales due query failed", zap.String("tenant_id", tid.String()), zap.Error(dueErr))
			}
			allOpen, openErr := openSalesDue(ctx, h.db, h.log, tid, outletFilters, time.Time{}, curTo)
			if openErr != nil {
				h.log.Warn("summary: open sales due query failed", zap.String("tenant_id", tid.String()), zap.Error(openErr))
			}

			summary := map[string]any{
				"sales_due":           salesDue.Amount,
				"sales_due_count":     salesDue.Count,
				"sales_due_all_open":  allOpen.Amount,
				"sales_due_all_count": allOpen.Count,
				"total_revenue":       curRev,
				"total_orders":        curOrders,
				"avg_ticket":          avgTicket,
				"active_staff":        activeShifts,
				"items_sold":          itemsSold,
				"revenue_growth":      revenueGrowth,
				"orders_growth":       ordersGrowth,
				"gross_profit":        curTotals.Profit,
				"gross_margin_pct":    curTotals.MarginPct,
				"gross_profit_growth": grossProfitGrowth,
				"skus_missing_cost":   curTotals.SKUsMissingCost,
				"currency":            currency,
				"from":                curFrom.Format(time.RFC3339),
				"to":                  curTo.Format(time.RFC3339),
				"as_of":               now.Format(time.RFC3339),
			}
			// The target is the outlet's, so it says nothing about one cashier's own sales.
			if ownKey == "-" {
				h.targetProgress(ctx, summary, tid, parseOutletFilter(r), curFrom.In(loc), curTo.In(loc), curOrderList)
			}
			return summary, nil
		})
	if err != nil {
		jsonError(w, "failed to generate summary", http.StatusInternalServerError)
		return
	}
	jsonOK(w, result)
}

// SalesSummary handles GET /{tenantID}/pos/reports/sales-summary
// Query params: from (RFC3339 or YYYY-MM-DD), to, outlet_id (optional)
func (h *ReportsHandler) SalesSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	q := h.db.POSOrder.Query().
		Where(
			posorder.TenantID(tid),
			posorder.StatusEQ("completed"),
			effectiveDateGTE(from),
			effectiveDateLTE(to),
		)

	if oid := parseOutletFilter(r); oid != uuid.Nil {
		q = q.Where(posorder.OutletID(oid))
	}

	orders, err := q.WithLines().All(r.Context())
	if err != nil {
		h.log.Error("sales summary query failed", zap.Error(err))
		jsonError(w, "failed to generate sales summary", http.StatusInternalServerError)
		return
	}

	var totalRevenue, totalTax, totalDiscount float64
	// Same per-order Currency override pattern as MostProfitableItems/MostProfitablePDF.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		totalRevenue += o.TotalAmount
		totalTax += o.TaxTotal
		totalDiscount += o.DiscountTotal
	}

	var avgOrderValue float64
	if len(orders) > 0 {
		avgOrderValue = totalRevenue / float64(len(orders))
	}

	// Gross profit for the range — same centralized formula as GetSummary/MostProfitableItems/
	// SalesByHour (LineProfit/SumLineProfits: nets tax out of revenue, then subtracts cost
	// resolved from the local POSCatalogOverride cache scoped to only the SKUs in this range's
	// orders — see resolveUnitCostsBySKU).
	costBySKU := resolveUnitCostsBySKU(r.Context(), h.db, tid, collectOrderSKUs(orders))
	var lines []AttributedLine
	for _, o := range orders {
		lines = append(lines, AttributeOrderLines(o)...)
	}
	totals := SumLineProfits(lines, costBySKU)

	jsonOK(w, map[string]any{
		"from":              from.Format(time.RFC3339),
		"to":                to.Format(time.RFC3339),
		"order_count":       len(orders),
		"total_revenue":     totalRevenue,
		"total_tax":         totalTax,
		"total_discount":    totalDiscount,
		"avg_order_value":   avgOrderValue,
		"gross_profit":      totals.Profit,
		"gross_margin_pct":  totals.MarginPct,
		"skus_missing_cost": totals.SKUsMissingCost,
		"currency":          currency,
	})
}

// RefundSummary handles GET /{tenantID}/pos/reports/refund-summary
// Filters by occurred_at range; joined through orders for tenant scoping.
func (h *ReportsHandler) RefundSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	// Scope to this tenant's orders
	orderIDs, err := h.db.POSOrder.Query().
		Where(posorder.TenantID(tid)).
		IDs(r.Context())
	if err != nil {
		h.log.Error("refund summary: order id query failed", zap.Error(err))
		jsonError(w, "failed to generate refund summary", http.StatusInternalServerError)
		return
	}

	refunds, err := h.db.POSRefund.Query().
		Where(
			posrefund.OrderIDIn(orderIDs...),
			posrefund.OccurredAtGTE(from),
			posrefund.OccurredAtLTE(to),
		).
		All(r.Context())
	if err != nil {
		h.log.Error("refund summary query failed", zap.Error(err))
		jsonError(w, "failed to generate refund summary", http.StatusInternalServerError)
		return
	}

	var totalRefunded float64
	for _, ref := range refunds {
		totalRefunded += ref.Amount
	}

	jsonOK(w, map[string]any{
		"from":           from.Format(time.RFC3339),
		"to":             to.Format(time.RFC3339),
		"refund_count":   len(refunds),
		"total_refunded": totalRefunded,
	})
}

// DailyBreakdown handles GET /{tenantID}/pos/reports/daily-breakdown
// Returns per-day revenue totals within the date range.
func (h *ReportsHandler) DailyBreakdown(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	preds := []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("completed"),
		effectiveDateGTE(from),
		effectiveDateLTE(to),
	}
	if outletFilter := parseOutletFilter(r); outletFilter != uuid.Nil {
		preds = append(preds, posorder.OutletID(outletFilter))
	}
	orders, err := h.db.POSOrder.Query().
		Where(preds...).
		All(r.Context())
	if err != nil {
		h.log.Error("daily breakdown query failed", zap.Error(err))
		jsonError(w, "failed to generate daily breakdown", http.StatusInternalServerError)
		return
	}

	// Granularity drill-down: day | week | month | quarter | semiannual | year.
	// "bi_quarter"/"biannual" are accepted aliases for the 6-month (semiannual) bucket.
	gran := normalizeGranularity(r.URL.Query().Get("granularity"))

	type dayBucket struct {
		Revenue    float64
		OrderCount int
	}
	buckets := make(map[string]*dayBucket)
	for _, o := range orders {
		key := granularityBucketStart(ordersmod.EffectiveOrderDate(o).UTC(), gran).Format("2006-01-02")
		if _, ok := buckets[key]; !ok {
			buckets[key] = &dayBucket{}
		}
		buckets[key].Revenue += o.TotalAmount
		buckets[key].OrderCount++
	}

	type dayRow struct {
		Date        string  `json:"date"`
		Granularity string  `json:"granularity"`
		Revenue     float64 `json:"revenue"`
		OrderCount  int     `json:"order_count"`
	}
	var rows []dayRow
	// Walk the range one bucket at a time so gaps render as zero-revenue points.
	cur := granularityBucketStart(from.UTC(), gran)
	end := to.UTC()
	for !cur.After(end) {
		key := cur.Format("2006-01-02")
		b := buckets[key]
		row := dayRow{Date: key, Granularity: gran}
		if b != nil {
			row.Revenue = b.Revenue
			row.OrderCount = b.OrderCount
		}
		rows = append(rows, row)
		cur = granularityNext(cur, gran)
	}

	jsonOK(w, rows)
}

// normalizeGranularity maps the granularity query param onto a canonical bucket name,
// defaulting to "day". Accepts common aliases (weekly, monthly, bi_quarter, biannual…).
func normalizeGranularity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "week", "weekly":
		return "week"
	case "month", "monthly":
		return "month"
	case "quarter", "quarterly":
		return "quarter"
	case "semiannual", "semi_annual", "semi-annual", "biannual", "bi_annual", "bi_quarter", "bi-quarter", "biquarter", "half_year", "halfyear":
		return "semiannual"
	case "year", "yearly", "annual", "annually":
		return "year"
	default:
		return "day"
	}
}

// granularityBucketStart returns the start of the bucket that t falls into for a granularity.
func granularityBucketStart(t time.Time, gran string) time.Time {
	y, m, d := t.Date()
	loc := t.Location()
	switch gran {
	case "week":
		// ISO-ish week starting Monday.
		offset := (int(t.Weekday()) + 6) % 7 // Monday=0
		return time.Date(y, m, d, 0, 0, 0, 0, loc).AddDate(0, 0, -offset)
	case "month":
		return time.Date(y, m, 1, 0, 0, 0, 0, loc)
	case "quarter":
		qStartMonth := time.Month((int(m)-1)/3*3 + 1)
		return time.Date(y, qStartMonth, 1, 0, 0, 0, 0, loc)
	case "semiannual":
		hStartMonth := time.Month(1)
		if int(m) > 6 {
			hStartMonth = time.Month(7)
		}
		return time.Date(y, hStartMonth, 1, 0, 0, 0, 0, loc)
	case "year":
		return time.Date(y, 1, 1, 0, 0, 0, 0, loc)
	default: // day
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
}

// granularityNext advances a bucket-start time to the next bucket-start for a granularity.
func granularityNext(t time.Time, gran string) time.Time {
	switch gran {
	case "week":
		return t.AddDate(0, 0, 7)
	case "month":
		return t.AddDate(0, 1, 0)
	case "quarter":
		return t.AddDate(0, 3, 0)
	case "semiannual":
		return t.AddDate(0, 6, 0)
	case "year":
		return t.AddDate(1, 0, 0)
	default:
		return t.AddDate(0, 0, 1)
	}
}

// TopItems handles GET /{tenantID}/pos/reports/top-items
// Returns the top-selling items by quantity and revenue in the date range.
// Query params: from, to, limit (default 20)
func (h *ReportsHandler) TopItems(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	limit := 20
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, err2 := strconv.Atoi(ls); err2 == nil && n > 0 {
			limit = n
		}
	}

	preds := []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("completed"),
		effectiveDateGTE(from),
		effectiveDateLTE(to),
	}
	if outletFilter := parseOutletFilter(r); outletFilter != uuid.Nil {
		preds = append(preds, posorder.OutletID(outletFilter))
	}
	rows, err := h.salesBySKU(r.Context(), preds)
	if err != nil {
		h.log.Error("top items query failed", zap.Error(err))
		jsonError(w, "failed to generate top items report", http.StatusInternalServerError)
		return
	}
	sortSKURows(rows, "revenue")
	if len(rows) > limit {
		rows = rows[:limit]
	}
	jsonOK(w, rows)
}

// skuSales is one SKU's completed POS sales in a period.
type skuSales struct {
	SKU          string  `json:"sku"`
	Name         string  `json:"name"`
	QuantitySold float64 `json:"quantity_sold"`
	Revenue      float64 `json:"revenue"`
}

// salesBySKU sums completed order lines per SKU in the database, so the work and the rows
// returned grow with the number of distinct SKUs, not with the number of orders.
func (h *ReportsHandler) salesBySKU(ctx context.Context, orderPreds []predicate.POSOrder) ([]skuSales, error) {
	var rows []skuSales
	err := h.db.POSOrderLine.Query().
		Where(posorderline.HasOrderWith(orderPreds...)).
		GroupBy(posorderline.FieldSku).
		Aggregate(
			ent.As(ent.Max(posorderline.FieldName), "name"),
			ent.As(ent.Sum(posorderline.FieldQuantity), "quantity_sold"),
			ent.As(ent.Sum(posorderline.FieldTotalPrice), "revenue"),
		).
		Scan(ctx, &rows)
	if rows == nil {
		rows = []skuSales{}
	}
	return rows, err
}

// sortSKURows orders rows by revenue or by quantity, highest first, then by SKU so the order is stable.
func sortSKURows(rows []skuSales, by string) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].Revenue, rows[j].Revenue
		if by == "quantity" {
			a, b = rows[i].QuantitySold, rows[j].QuantitySold
		}
		if a != b {
			return a > b
		}
		return rows[i].SKU < rows[j].SKU
	})
}

// S2SSalesBySKU handles GET /api/v1/s2s/{tenant}/pos/sales/by-sku?from=&to=
// It returns POS units sold per SKU for completed orders in the range. Other services (e.g.
// inventory-api menu-engineering / variance) merge this with their own sales sources so POS-driven
// sales are counted, not just ordering-service orders. Authenticated by the internal service key.
func (h *ReportsHandler) S2SSalesBySKU(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(chi.URLParam(r, "tenant"))
	if err != nil {
		jsonError(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	rows, err := h.salesBySKU(r.Context(), []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("completed"),
		effectiveDateGTE(from),
		effectiveDateLTE(to),
	})
	if err != nil {
		h.log.Error("s2s sales-by-sku query failed", zap.Error(err))
		jsonError(w, "failed to aggregate sales", http.StatusInternalServerError)
		return
	}
	// Optional ranking for "best sellers" callers (marketflow onboarding); without limit every
	// SKU is returned, as inventory-api's variance report expects.
	if order := r.URL.Query().Get("order"); order == "revenue" || order == "quantity" {
		sortSKURows(rows, order)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < len(rows) {
		rows = rows[:n]
	}
	jsonOK(w, map[string]any{
		"from": from.Format("2006-01-02"),
		"to":   to.Format("2006-01-02"),
		"data": rows,
	})
}

// SalesByStaff handles GET /{tenantID}/pos/reports/sales-by-staff
// Groups orders by user_id: completed revenue + void_count + discount_total + avg_order_value.
func (h *ReportsHandler) SalesByStaff(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	outletFilter := parseOutletFilter(r)

	completedQ := h.db.POSOrder.Query().
		Where(posorder.TenantID(tid), posorder.StatusEQ("completed"),
			effectiveDateGTE(from), effectiveDateLTE(to))
	voidedQ := h.db.POSOrder.Query().
		Where(posorder.TenantID(tid), posorder.StatusEQ("voided"),
			effectiveDateGTE(from), effectiveDateLTE(to))
	if outletFilter != uuid.Nil {
		completedQ = completedQ.Where(posorder.OutletID(outletFilter))
		voidedQ = voidedQ.Where(posorder.OutletID(outletFilter))
	}

	completed, err := completedQ.All(r.Context())
	if err != nil {
		h.log.Error("sales by staff (completed) query failed", zap.Error(err))
		jsonError(w, "failed to generate sales-by-staff report", http.StatusInternalServerError)
		return
	}
	voided, err := voidedQ.All(r.Context())
	if err != nil {
		h.log.Error("sales by staff (voided) query failed", zap.Error(err))
		jsonError(w, "failed to generate sales-by-staff report", http.StatusInternalServerError)
		return
	}

	type staffBucket struct {
		UserID        uuid.UUID `json:"user_id"`
		StaffName     string    `json:"staff_name"`
		OrderCount    int       `json:"order_count"`
		Revenue       float64   `json:"revenue"`
		DiscountTotal float64   `json:"discount_total"`
		VoidCount     int       `json:"void_count"`
		AvgOrderValue float64   `json:"avg_order_value"`
	}
	buckets := make(map[uuid.UUID]*staffBucket)
	for _, o := range completed {
		if _, ok := buckets[o.UserID]; !ok {
			buckets[o.UserID] = &staffBucket{UserID: o.UserID}
		}
		buckets[o.UserID].OrderCount++
		buckets[o.UserID].Revenue += o.TotalAmount
		buckets[o.UserID].DiscountTotal += o.DiscountTotal
	}
	for _, o := range voided {
		if _, ok := buckets[o.UserID]; !ok {
			buckets[o.UserID] = &staffBucket{UserID: o.UserID}
		}
		buckets[o.UserID].VoidCount++
	}
	for _, b := range buckets {
		if b.OrderCount > 0 {
			b.AvgOrderValue = b.Revenue / float64(b.OrderCount)
		}
	}

	// Enrich each row with the staff member's name so the UI shows a human name, not a UUID.
	ids := make([]uuid.UUID, 0, len(buckets))
	for id := range buckets {
		ids = append(ids, id)
	}
	names := resolveStaffNames(r.Context(), h.db, h.log, tid, ids)
	for id, b := range buckets {
		if n := names[id]; n != "" {
			b.StaffName = n
		} else {
			b.StaffName = "Unknown"
		}
	}

	rows := make([]*staffBucket, 0, len(buckets))
	for _, b := range buckets {
		rows = append(rows, b)
	}
	for i := 0; i < len(rows)-1; i++ {
		for j := i + 1; j < len(rows); j++ {
			if rows[j].Revenue > rows[i].Revenue {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
	}

	jsonOK(w, rows)
}

// ExportDailyReport handles GET /{tenantID}/pos/reports/export
// Streams a CSV of daily sales totals for the requested date range.
// Query params: from, to (YYYY-MM-DD or RFC3339), format (default "csv")
func (h *ReportsHandler) ExportDailyReport(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	orders, err := h.db.POSOrder.Query().
		Where(
			posorder.TenantID(tid),
			posorder.StatusEQ("completed"),
			effectiveDateGTE(from),
			effectiveDateLTE(to),
		).
		WithLines().
		All(r.Context())
	if err != nil {
		h.log.Error("export report query failed", zap.Error(err))
		jsonError(w, "failed to export report", http.StatusInternalServerError)
		return
	}

	type dayRow struct {
		Date       string
		OrderCount int
		Revenue    float64
		Tax        float64
		Net        float64
		Cost       float64
		// Profit is computed via the centralized LineProfit formula (tax netted out of the
		// per-line attributed revenue, not row.Revenue-row.Cost) — so this column always agrees
		// with GetSummary/SalesSummary/MostProfitableItems, and reconciles with treasury's GL,
		// which books Revenue net of VAT.
		Profit float64
	}

	costBySKU := resolveUnitCostsBySKU(r.Context(), h.db, tid, collectOrderSKUs(orders))
	buckets := make(map[string]*dayRow)
	// Same per-order Currency override pattern as MostProfitableItems/MostProfitablePDF — the
	// column headers below must reflect the tenant's actual currency, not assume KES.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		// Bucket by the EFFECTIVE reporting date (business_date override when set), not raw
		// created_at — otherwise a backdated sale (admin/manager "Sale date" at entry, or a
		// MoveOrderDate correction) exports under the day it was keyed in instead of the day it
		// actually happened, disagreeing with every other report this same helper feeds.
		day := ordersmod.EffectiveOrderDate(o).UTC().Format("2006-01-02")
		if _, ok := buckets[day]; !ok {
			buckets[day] = &dayRow{Date: day}
		}
		buckets[day].OrderCount++
		buckets[day].Revenue += o.TotalAmount
		buckets[day].Tax += o.TaxTotal
		buckets[day].Net += o.Subtotal
		for _, al := range AttributeOrderLines(o) {
			_, cost, profit := LineProfit(al, costBySKU[al.SKU])
			buckets[day].Cost += cost
			buckets[day].Profit += profit
		}
	}

	// Build rows in date order
	var rows []*dayRow
	cur := from
	for !cur.After(to) {
		day := cur.UTC().Format("2006-01-02")
		if b, ok := buckets[day]; ok {
			rows = append(rows, b)
		} else {
			rows = append(rows, &dayRow{Date: day})
		}
		cur = cur.AddDate(0, 0, 1)
	}

	filename := fmt.Sprintf("sales-%s-%s.csv", from.Format("2006-01-02"), to.Format("2006-01-02"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))

	// A cashier at an outlet that hides profit gets the same file without the profit column.
	showProfit := !outletmw.ProfitHidden(r.Context())
	cw := csv.NewWriter(w)
	head := []string{
		"Date", "Orders",
		fmt.Sprintf("Net Sales (%s)", currency),
		fmt.Sprintf("VAT (%s)", currency),
		fmt.Sprintf("Gross Revenue (%s)", currency),
	}
	if showProfit {
		head = append(head, fmt.Sprintf("Gross Profit (%s)", currency))
	}
	_ = cw.Write(head)
	for _, row := range rows {
		line := []string{
			row.Date,
			strconv.Itoa(row.OrderCount),
			fmt.Sprintf("%.2f", row.Net),
			fmt.Sprintf("%.2f", row.Tax),
			fmt.Sprintf("%.2f", row.Revenue),
		}
		if showProfit {
			line = append(line, fmt.Sprintf("%.2f", row.Profit))
		}
		_ = cw.Write(line)
	}
	cw.Flush()
}

// ShiftReport handles GET /{tenantID}/pos/reports/shifts/{sessionID}
// Returns a per-session (device shift) sales summary: order count, revenue, tender breakdown, refunds, voids.
func (h *ReportsHandler) ShiftReport(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	sessionID, err := uuid.Parse(chi.URLParam(r, "sessionID"))
	if err != nil {
		jsonError(w, "invalid session_id", http.StatusBadRequest)
		return
	}

	session, err := h.db.POSDeviceSession.Get(r.Context(), sessionID)
	if err != nil || session.TenantID != tid {
		jsonError(w, "session not found", http.StatusNotFound)
		return
	}

	// Same scope as the live summary and the close variance: the shift user's sales and
	// takings inside the shift window (shifts.Summarize). Scoping by device_id counted every
	// cashier's sales on the shared outlet device, with no time bound at all.
	sum, err := shifts.Summarize(r.Context(), h.db, session)
	if err != nil {
		h.log.Error("shift report summary failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	jsonOK(w, map[string]any{
		"session_id":      sessionID,
		"device_id":       session.DeviceID,
		"user_id":         session.UserID,
		"started_at":      session.OpenedAt,
		"ended_at":        session.ClosedAt,
		"order_count":     sum.OrderCount,
		"void_count":      sum.VoidCount,
		"total_revenue":   sum.Revenue,
		"total_tax":       sum.Tax,
		"total_discounts": sum.Discount,
		"total_refunds":   sum.Refunds,
		"net_sales":       sum.Revenue - sum.Refunds,
		"opening_cash":    session.FloatAmount,
		"cash_taken":      sum.CashTaken,
		"cash_refunds":    sum.CashRefunds,
		"expected_cash":   sum.ExpectedCash,
		"closing_cash":    session.ClosingFloat,
		"variance":        session.Variance,
		"methods":         methodBreakdown(sum.Methods),
		"opened_from":     session.Metadata[audit.KeyOpenedFrom],
		"closed_from":     session.Metadata[audit.KeyClosedFrom],
	})
}

// ShiftReportList handles GET /{tenantID}/pos/reports/shifts
// Lists all device sessions with summary stats. Filter: device_id, from, to.
func (h *ReportsHandler) ShiftReportList(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	q := h.db.POSDeviceSession.Query().
		Where(posdevicesession.TenantID(tid),
			posdevicesession.OpenedAtGTE(from),
			posdevicesession.OpenedAtLTE(to))

	if devID := r.URL.Query().Get("device_id"); devID != "" {
		if did, parseErr := uuid.Parse(devID); parseErr == nil {
			q = q.Where(posdevicesession.DeviceID(did))
		}
	}

	sessions, err := q.Order(ent.Desc(posdevicesession.FieldOpenedAt)).All(r.Context())
	if err != nil {
		h.log.Error("shift list query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"data": sessions, "total": len(sessions)})
}

// CommissionReport handles GET /{tenantID}/pos/reports/commissions
// Returns unpaid (pending) commission totals per staff member.
func (h *ReportsHandler) CommissionReport(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	recs, err := h.db.CommissionRecord.Query().
		Where(
			entcommrec.TenantID(tid),
			entcommrec.StatusEQ("pending"),
			entcommrec.CreatedAtGTE(from),
			entcommrec.CreatedAtLTE(to),
		).
		All(r.Context())
	if err != nil {
		h.log.Error("commission report query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type staffSummary struct {
		StaffID       uuid.UUID `json:"staff_member_id"`
		PendingAmount float64   `json:"pending_amount"`
		RecordCount   int       `json:"record_count"`
	}
	byStaff := make(map[uuid.UUID]*staffSummary)
	for _, rec := range recs {
		if _, ok := byStaff[rec.StaffMemberID]; !ok {
			byStaff[rec.StaffMemberID] = &staffSummary{StaffID: rec.StaffMemberID}
		}
		byStaff[rec.StaffMemberID].PendingAmount += rec.CommissionAmount
		byStaff[rec.StaffMemberID].RecordCount++
	}

	rows := make([]*staffSummary, 0, len(byStaff))
	for _, s := range byStaff {
		rows = append(rows, s)
	}
	jsonOK(w, map[string]any{"data": rows, "total": len(rows)})
}

// TaxReport handles GET /{tenantID}/pos/reports/tax
// Returns tax collected by date range grouped by KRA code + VAT rate (eTIMS-ready).
func (h *ReportsHandler) TaxReport(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	lines, err := h.db.POSOrderLine.Query().
		Where(posorderline.HasOrderWith(
			posorder.TenantID(tid),
			posorder.StatusEQ("completed"),
			effectiveDateGTE(from),
			effectiveDateLTE(to),
		)).
		All(r.Context())
	if err != nil {
		h.log.Error("tax report query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type taxBucket struct {
		KRACode       string  `json:"kra_code"`
		TaxRate       float64 `json:"tax_rate"`
		TaxableAmount float64 `json:"taxable_amount"`
		TaxAmount     float64 `json:"tax_amount"`
	}
	type bucketKey struct {
		code string
		rate float64
	}
	buckets := make(map[bucketKey]*taxBucket)
	totalTaxable, totalTax := 0.0, 0.0

	for _, l := range lines {
		rate := 0.0
		if l.TaxRate != nil {
			rate = *l.TaxRate
		}
		lineTotal := l.UnitPrice * float64(l.Quantity)
		taxAmt := lineTotal * (rate / 100)
		k := bucketKey{code: l.TaxKraCode, rate: rate}
		if _, ok := buckets[k]; !ok {
			buckets[k] = &taxBucket{KRACode: l.TaxKraCode, TaxRate: rate}
		}
		buckets[k].TaxableAmount += lineTotal
		buckets[k].TaxAmount += taxAmt
		totalTaxable += lineTotal
		totalTax += taxAmt
	}

	breakdown := make([]*taxBucket, 0, len(buckets))
	for _, b := range buckets {
		breakdown = append(breakdown, b)
	}

	jsonOK(w, map[string]any{
		"from":                from.Format("2006-01-02"),
		"to":                  to.Format("2006-01-02"),
		"total_taxable_sales": totalTaxable,
		"total_tax_amount":    totalTax,
		"breakdown":           breakdown,
	})
}

// SalesByHour handles GET /{tenantID}/pos/reports/sales-by-hour?date=YYYY-MM-DD
// Returns hourly sales breakdown for a single day, including per-hour profit/margin computed from
// each line's real unit cost (GOODS Item.cost_price vs RECIPE cost_per_portion — see
// resolveUnitCostsBySKU), the same cost source MostProfitableItems uses.
func (h *ReportsHandler) SalesByHour(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	loc := tenantLocation(r.Context(), h.db, tid)
	dateStr := r.URL.Query().Get("date")
	if dateStr == "" {
		dateStr = time.Now().In(loc).Format("2006-01-02")
	}
	dayStart, err := parseDayStartIn(dateStr, loc)
	if err != nil {
		jsonError(w, "invalid date, use YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	dayEnd := dayStart.Add(24 * time.Hour)

	q := h.db.POSOrder.Query().
		Where(posorder.TenantID(tid), posorder.StatusEQ("completed"),
			effectiveDateGTE(dayStart), effectiveDateLT(dayEnd))
	if outletFilter := parseOutletFilter(r); outletFilter != uuid.Nil {
		q = q.Where(posorder.OutletID(outletFilter))
	}
	orders, err := q.WithLines().All(r.Context())
	if err != nil {
		h.log.Error("by-hour query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type hourBucket struct {
		Hour       int     `json:"hour"`
		OrderCount int     `json:"order_count"`
		Revenue    float64 `json:"revenue"`
		Cost       float64 `json:"cost"`
		Profit     float64 `json:"profit"`
		MarginPct  float64 `json:"margin_pct"`
		// netRevenue (VAT-excluded) is the correct margin-pct denominator — Revenue above stays
		// VAT-inclusive (matches what customers actually paid) for display, same as every other
		// report's headline "revenue" figure.
		netRevenue float64
	}
	buckets := make([]hourBucket, 24)
	for i := range buckets {
		buckets[i].Hour = i
	}

	costBySKU := resolveUnitCostsBySKU(r.Context(), h.db, tid, collectOrderSKUs(orders))
	for _, o := range orders {
		hr := o.CreatedAt.In(loc).Hour()
		buckets[hr].OrderCount++
		buckets[hr].Revenue += o.TotalAmount
		// Cost/profit use the centralized LineProfit formula (void-adjusted quantity, tax netted
		// out of revenue) — see report_attribution.go — so this never disagrees with GetSummary/
		// MostProfitableItems/SalesSummary.
		for _, al := range AttributeOrderLines(o) {
			netRevenue, cost, profit := LineProfit(al, costBySKU[al.SKU])
			buckets[hr].netRevenue += netRevenue
			buckets[hr].Cost += cost
			buckets[hr].Profit += profit
		}
	}
	for i := range buckets {
		if buckets[i].netRevenue != 0 {
			buckets[i].MarginPct = buckets[i].Profit / buckets[i].netRevenue * 100
		}
	}

	jsonOK(w, map[string]any{"date": dateStr, "hours": buckets})
}

// SalesByCategory handles GET /{tenantID}/pos/reports/sales-by-category
// Returns revenue and order count grouped by catalog item category.
func (h *ReportsHandler) SalesByCategory(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	from, to := parseDateRange(r, requestTenantLocation(r, h.db))

	// POSOrderLine has no tenant_id/created_at — filter through completed orders.
	q := h.db.POSOrder.Query().
		Where(posorder.TenantID(tid),
			posorder.StatusEQ("completed"),
			effectiveDateGTE(from),
			effectiveDateLTE(to))
	if outletFilter := parseOutletFilter(r); outletFilter != uuid.Nil {
		q = q.Where(posorder.OutletID(outletFilter))
	}
	orders, err := q.WithLines().All(r.Context())
	if err != nil {
		h.log.Error("by-category query failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	// JSON tags match the pos-ui CategoryRow type (category_name/quantity_sold) — a prior
	// mismatch (category/quantity) meant this endpoint's rows never rendered in the UI table.
	type catBucket struct {
		Category string  `json:"category_name"`
		Revenue  float64 `json:"revenue"`
		Quantity float64 `json:"quantity_sold"`
	}
	byCategory := make(map[string]*catBucket)
	for _, o := range orders {
		// AttributeOrderLines fixes the same two bugs found in KDS-station/product-mix: a
		// partially/fully voided line no longer contributes its pre-void gross, and revenue is
		// each line's prorated share of order.TotalAmount (net of discount/tax/charges/round-off)
		// rather than raw total_price — so this report's total now agrees with Sales-by-Staff.
		for i, al := range AttributeOrderLines(o) {
			line := o.Edges.Lines[i]
			// POSOrderLine.Category is the real, always-populated column (set at line
			// creation for KDS routing — see orders.Service AddOrderLines/CreateOrder).
			// line.Metadata never carries a "category" key, so reading it here silently
			// bucketed EVERY line as "Uncategorised" regardless of its true category.
			cat := line.Category
			if cat == "" {
				cat = "Uncategorised"
			}
			if _, ok := byCategory[cat]; !ok {
				byCategory[cat] = &catBucket{Category: cat}
			}
			byCategory[cat].Revenue += al.Revenue
			byCategory[cat].Quantity += al.Quantity
		}
	}

	rows := make([]*catBucket, 0, len(byCategory))
	for _, b := range byCategory {
		rows = append(rows, b)
	}
	jsonOK(w, map[string]any{"data": rows, "total": len(rows)})
}

// StockConsumptionReport handles GET /{tenantID}/pos/reports/stock-consumption
// Per-SKU net quantity that left stock through completed sales in the window: sold minus
// voided minus returned (completed returns dated in the window put goods back, so they no
// longer count as consumed). Honors ?outlet_id. Aggregated in SQL; the response keeps
// "quantity" as the net figure and adds sold/voided/returned beside it.
func (h *ReportsHandler) StockConsumptionReport(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	outlet := parseOutletFilter(r)
	ctx := r.Context()

	orderPreds := []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("completed"),
		effectiveDateGTE(from),
		effectiveDateLT(to),
	}
	if outlet != uuid.Nil {
		orderPreds = append(orderPreds, posorder.OutletID(outlet))
	}
	var sold []struct {
		Sku      string          `json:"sku"`
		Name     string          `json:"name"`
		Quantity sql.NullFloat64 `json:"quantity"`
		Voided   sql.NullFloat64 `json:"voided"`
	}
	if err := h.db.POSOrderLine.Query().
		Where(posorderline.HasOrderWith(orderPreds...)).
		GroupBy(posorderline.FieldSku, posorderline.FieldName).
		Aggregate(
			ent.As(ent.Sum(posorderline.FieldQuantity), "quantity"),
			ent.As(ent.Sum(posorderline.FieldVoidedQty), "voided"),
		).
		Scan(ctx, &sold); err != nil {
		h.log.Error("stock consumption report query failed", zap.Error(err))
		jsonError(w, "failed to query stock consumption", http.StatusInternalServerError)
		return
	}
	returned, err := returnedQtyBySKU(ctx, h.db, returnPreds(tid, outlet, from, to, posreturn.StatusCompleted))
	if err != nil {
		h.log.Error("stock consumption report returns query failed", zap.Error(err))
		jsonError(w, "failed to query stock consumption", http.StatusInternalServerError)
		return
	}

	type skuRow struct {
		SKU      string  `json:"sku"`
		Name     string  `json:"name"`
		Quantity float64 `json:"quantity"`
		Sold     float64 `json:"sold"`
		Voided   float64 `json:"voided"`
		Returned float64 `json:"returned"`
	}
	bysku := map[string]*skuRow{}
	for _, s := range sold {
		row, ok := bysku[s.Sku]
		if !ok {
			row = &skuRow{SKU: s.Sku, Name: s.Name}
			bysku[s.Sku] = row
		}
		row.Sold += s.Quantity.Float64
		row.Voided += s.Voided.Float64
	}
	rows := make([]*skuRow, 0, len(bysku))
	for sku, row := range bysku {
		row.Returned = returned[sku]
		row.Quantity = row.Sold - row.Voided - row.Returned
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Quantity > rows[j].Quantity })
	jsonOK(w, map[string]any{"data": rows, "from": from, "to": to})
}

// ReturnsSummary handles GET /{tenantID}/pos/reports/returns
// Completed returns in the window grouped by reason, plus a count/value per status. Only
// completed returns are refunds: pending/approved have moved nothing and rejected never will
// (all statuses used to be summed as refunded). Honors ?outlet_id. Aggregated in SQL.
func (h *ReportsHandler) ReturnsSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	outlet := parseOutletFilter(r)
	ctx := r.Context()

	type reasonRow struct {
		Reason      string  `json:"reason"`
		Count       int     `json:"count"`
		TotalRefund float64 `json:"total_refund"`
	}
	var grouped []struct {
		Reason string          `json:"reason"`
		Count  int             `json:"count"`
		Refund sql.NullFloat64 `json:"refund"`
	}
	if err := h.db.POSReturn.Query().
		Where(returnPreds(tid, outlet, from, to, posreturn.StatusCompleted)...).
		GroupBy(posreturn.FieldReason).
		Aggregate(ent.As(ent.Count(), "count"), ent.As(ent.Sum(posreturn.FieldRefundAmount), "refund")).
		Scan(ctx, &grouped); err != nil {
		h.log.Error("returns report query failed", zap.Error(err))
		jsonError(w, "failed to query returns", http.StatusInternalServerError)
		return
	}
	byReason := map[string]*reasonRow{}
	totalCount, totalRefund := 0, 0.0
	for _, g := range grouped {
		key := g.Reason
		if key == "" {
			key = "other"
		}
		row, ok := byReason[key]
		if !ok {
			row = &reasonRow{Reason: key}
			byReason[key] = row
		}
		row.Count += g.Count
		row.TotalRefund += g.Refund.Float64
		totalCount += g.Count
		totalRefund += g.Refund.Float64
	}
	rows := make([]*reasonRow, 0, len(byReason))
	for _, r := range byReason {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].TotalRefund > rows[j].TotalRefund })

	var statusRows []struct {
		Status string          `json:"status"`
		Count  int             `json:"count"`
		Amount sql.NullFloat64 `json:"amount"`
	}
	byStatus := map[string]map[string]any{}
	if err := h.db.POSReturn.Query().
		Where(returnPreds(tid, outlet, from, to)...).
		GroupBy(posreturn.FieldStatus).
		Aggregate(ent.As(ent.Count(), "count"), ent.As(ent.Sum(posreturn.FieldRefundAmount), "amount")).
		Scan(ctx, &statusRows); err == nil {
		for _, s := range statusRows {
			byStatus[s.Status] = map[string]any{"count": s.Count, "amount": s.Amount.Float64}
		}
	}

	jsonOK(w, map[string]any{
		"data":         rows,
		"total_count":  totalCount,
		"total_refund": totalRefund,
		"by_status":    byStatus,
		"from":         from,
		"to":           to,
	})
}

// ── helpers ──────────────────────────────────────────────────────────────────

// parseDateRange reads the ?from=/?to= window, interpreting date-only values
// (YYYY-MM-DD) in the tenant's timezone (loc) rather than UTC so day boundaries
// line up with the tenant's wall clock. RFC3339 values carry their own offset and
// are honored verbatim. The default 30-day window is anchored on "now" in loc.
func parseDateRange(r *http.Request, loc *time.Location) (from, to time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	from = now.AddDate(0, 0, -30)
	to = now

	if s := r.URL.Query().Get("from"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			from = t
		} else if t, err := parseDayStartIn(s, loc); err == nil {
			from = t
		}
	}
	if s := r.URL.Query().Get("to"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			to = t
		} else if t, err := parseDayStartIn(s, loc); err == nil {
			to = t.Add(24*time.Hour - time.Second)
		}
	}
	return
}

// parseOutletFilter resolves the outlet an analytics report is scoped to through the shared rule
// (outletmw.RequestOutletScope): ?outlet_id=all for every outlet (HQ-level callers), an outlet the
// caller may see, else the request's outlet context. uuid.Nil means every outlet.
func parseOutletFilter(r *http.Request) uuid.UUID {
	if oid := outletmw.RequestOutletScope(r); oid != nil {
		return *oid
	}
	return uuid.Nil
}

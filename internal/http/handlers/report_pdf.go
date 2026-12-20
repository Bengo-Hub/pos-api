package handlers

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	entoutlet "github.com/bengobox/pos-service/internal/ent/outlet"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	"github.com/bengobox/pos-service/internal/ent/posreturn"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	enttenant "github.com/bengobox/pos-service/internal/ent/tenant"
	enttender "github.com/bengobox/pos-service/internal/ent/tender"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/docs"
	ordersmod "github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/providerfooter"
	"github.com/bengobox/pos-service/internal/modules/shifts"
)

// ReportPDFHandler renders professional, tenant-branded POS report documents (PDF/CSV) via the
// docs engine. It wires the SAME ent queries the JSON report endpoints use (reports.go,
// reports_extended.go, reports_profitability.go, closings.go) into docs.Report so the printed
// figures match the JSON endpoints exactly.
type ReportPDFHandler struct {
	log     *zap.Logger
	db      *ent.Client
	cache   *sharedcache.Aside // tenant branding cache (auth-api source)
	authURL string
	// rbac backs the per-cashier visibility scoping on the All-Sales export (see SetRBAC /
	// ownOrdersScope in report_all_sales.go) — a view_own cashier exports only their own sales.
	rbac outletmw.PermissionChecker
	// readClient, when set, is used ONLY for the All-Sales export's heavy order fetch (see rc())
	// — a staleness-tolerant read routed to a replica when one is configured. Everything else on
	// this handler always uses db (primary), unchanged.
	readClient *ent.Client
}

// NewReportPDFHandler creates a new ReportPDFHandler.
func NewReportPDFHandler(log *zap.Logger, db *ent.Client, cache *sharedcache.Aside, authURL string) *ReportPDFHandler {
	return &ReportPDFHandler{log: log, db: db, cache: cache, authURL: authURL}
}

// SetReadClient wires an optional read-replica Ent client for the All-Sales export's heavy order
// fetch. Nil (the default) means rc() falls back to db (primary) — zero behavior change unset.
func (h *ReportPDFHandler) SetReadClient(c *ent.Client) { h.readClient = c }

// rc returns the read-replica client when one is configured, else the primary — see readClient.
func (h *ReportPDFHandler) rc() *ent.Client {
	if h.readClient != nil {
		return h.readClient
	}
	return h.db
}

// ── shared helpers ────────────────────────────────────────────────────────────

// branding fetches tenant branding (logo/name/primary-color) from the shared cache. This is an
// exact copy of ReceiptHandler.branding — best-effort, returns a zero-value brand on any failure.
func (h *ReportPDFHandler) branding(ctx context.Context, tenantID uuid.UUID) receiptBrand {
	var b receiptBrand
	// Read the local tenant name FIRST, independent of the cache lookup below — otherwise a report
	// generated while the cache/authURL isn't configured renders with a fully blank brand (no name
	// at all) even though the tenant's name is sitting right there in the local DB.
	t, err := h.db.Tenant.Query().Where(enttenant.ID(tenantID)).Only(ctx)
	if err != nil {
		return b
	}
	b.CompanyName = t.Name
	if h.cache == nil || h.authURL == "" {
		return b
	}
	td, err := sharedcache.GetTenantDetails(ctx, h.cache, h.authURL, t.Slug, sharedcache.DefaultTenantTTL)
	if err != nil {
		return b
	}
	tb := sharedcache.GetTenantBranding(td)
	if tb.Name != "" {
		b.CompanyName = tb.Name
	}
	b.LogoURL = tb.LogoURL
	b.PrimaryColor = tb.PrimaryColor
	b.Email = tb.Email
	b.Phone = tb.Phone
	return b
}

// outletScope resolves the outlet the report is scoped to through the shared rule
// (outletmw.RequestOutletScope). Returns nil when the report spans all outlets.
func (h *ReportPDFHandler) outletScope(r *http.Request) *uuid.UUID {
	return outletmw.RequestOutletScope(r)
}

// tenantAddress resolves a display address line from tenant metadata (street/city/country),
// mirroring inventory-api's addressLines — used as the fallback when a report isn't scoped to a
// single outlet (or the outlet has no address of its own), so tenant-wide reports (e.g. Shift
// Report with no outlet, or any report run without ?outlet_id=) still show a location instead of a
// blank address block.
func (h *ReportPDFHandler) tenantAddress(ctx context.Context, tid uuid.UUID) string {
	if h.cache == nil || h.authURL == "" {
		return ""
	}
	t, err := h.db.Tenant.Query().Where(enttenant.ID(tid)).Only(ctx)
	if err != nil {
		return ""
	}
	td, err := sharedcache.GetTenantDetails(ctx, h.cache, h.authURL, t.Slug, sharedcache.DefaultTenantTTL)
	if err != nil {
		return ""
	}
	meta := func(k string) string {
		if td.Metadata == nil {
			return ""
		}
		v, _ := td.Metadata[k].(string)
		return v
	}
	var cityParts []string
	for _, p := range []string{meta("postal_code"), meta("city")} {
		if p != "" {
			cityParts = append(cityParts, p)
		}
	}
	country := meta("country_name")
	if country == "" {
		country = td.Country
	}
	var parts []string
	for _, p := range []string{meta("address"), strings.Join(cityParts, " · "), country} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ", ")
}

// outletInfo resolves the display name + address line for an outlet in scope (empty when none).
func (h *ReportPDFHandler) outletInfo(ctx context.Context, tid uuid.UUID, oid *uuid.UUID) (name, addr string) {
	if oid == nil {
		return "", ""
	}
	o, err := h.db.Outlet.Query().Where(entoutlet.ID(*oid), entoutlet.TenantID(tid)).Only(ctx)
	if err != nil {
		return "", ""
	}
	name = o.Name
	if a := o.AddressJSON; a != nil {
		if street, ok := a["street"].(string); ok && street != "" {
			addr = street
		} else if city, ok := a["city"].(string); ok {
			addr = city
		}
	}
	return name, addr
}

// newReport builds a docs.Report pre-populated with tenant/outlet branding and the report meta.
func (h *ReportPDFHandler) newReport(ctx context.Context, tid uuid.UUID, oid *uuid.UUID, title, subtitle string, from, to time.Time, landscape bool) *docs.Report {
	brand := h.branding(ctx, tid)
	logo, logoType := fetchReceiptLogo(brand.LogoURL)
	outletName, outletAddr := h.outletInfo(ctx, tid, oid)
	addr := outletAddr
	if addr == "" {
		addr = h.tenantAddress(ctx, tid)
	}
	// branding() already fetches Phone/Email from the tenant cache, but docs.Report has no
	// dedicated fields for them — without this they'd be silently dropped even though the data is
	// right there. The meta box already renders arbitrary [][2]string rows, so surface them there.
	var meta [][2]string
	if brand.Phone != "" {
		meta = append(meta, [2]string{"Phone", brand.Phone})
	}
	if brand.Email != "" {
		meta = append(meta, [2]string{"Email", brand.Email})
	}
	return &docs.Report{
		Title:                 title,
		Subtitle:              subtitle,
		TenantName:            brand.CompanyName,
		OutletName:            outletName,
		Address:               addr,
		PrimaryColor:          brand.PrimaryColor,
		LogoPNG:               logo,
		LogoType:              logoType,
		ProviderFooterEnabled: providerfooter.Resolve(ctx, h.db, tid),
		Meta:                  meta,
		PeriodFrom:            from,
		PeriodTo:              to,
		GeneratedAt:           time.Now().UTC(),
		Currency:              "KES",
		Landscape:             landscape,
	}
}

// write generates the document in the requested format (?format=pdf|csv, default pdf) and streams
// it inline with a dated filename.
func (h *ReportPDFHandler) write(w http.ResponseWriter, r *http.Request, report *docs.Report, baseName string) {
	format, ferr := docs.FormatFromString(r.URL.Query().Get("format"))
	if ferr != nil {
		jsonError(w, ferr.Error(), http.StatusBadRequest)
		return
	}
	svc := &docs.DocumentService{}
	b, mime, err := svc.Generate(report, format)
	if err != nil {
		h.log.Error("generate report document", zap.String("report", baseName), zap.Error(err))
		jsonError(w, "failed to generate report", http.StatusInternalServerError)
		return
	}
	ext := "pdf"
	if format == docs.FormatCSV {
		ext = "csv"
	}
	filename := fmt.Sprintf("%s-%s.%s", baseName, time.Now().UTC().Format("2006-01-02"), ext)
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filename))
	_, _ = w.Write(b)
}

// completedOrders queries completed orders in [from,to] for the tenant, honoring outlet scope.
func (h *ReportPDFHandler) completedOrders(ctx context.Context, tid uuid.UUID, oid *uuid.UUID, from, to time.Time, withLines bool) ([]*ent.POSOrder, error) {
	preds := []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("completed"),
		// Honor the admin business_date reporting override (see orders.MoveOrderDate) so a
		// moved sale reports under its corrected day across every PDF sales report that
		// funnels through this helper.
		effectiveDateGTE(from),
		effectiveDateLTE(to),
	}
	if oid != nil {
		preds = append(preds, posorder.OutletID(*oid))
	}
	q := h.db.POSOrder.Query().Where(preds...)
	if withLines {
		q = q.WithLines()
	}
	return q.All(ctx)
}

// tenderBreakdown groups completed payments for the given order ids by tender, returning ordered
// AccuPOS-style rows ("NN - NAME" → amount) and the grand tender total. A payment is named by its
// configured tender when it references one, otherwise by its payment_data.method (the POS records
// every till payment by method with a zero tender_id, so grouping by tender_id alone used to
// collapse the whole breakdown into a single "Unknown" row).
func (h *ReportPDFHandler) tenderBreakdown(ctx context.Context, tid uuid.UUID, orderIDs []uuid.UUID) (rows []docs.KV, total float64) {
	if len(orderIDs) == 0 {
		return nil, 0
	}
	payments, err := h.db.POSPayment.Query().
		Where(pospayment.StatusEQ("completed"), pospayment.OrderIDIn(orderIDs...)).
		Select(pospayment.FieldTenderID, pospayment.FieldAmount, pospayment.FieldPaymentData).
		All(ctx)
	if err != nil {
		h.log.Warn("report: tender breakdown query failed", zap.Error(err))
		return nil, 0
	}
	tenderIDs := make([]uuid.UUID, 0)
	seen := map[uuid.UUID]bool{}
	for _, p := range payments {
		if p.TenderID != uuid.Nil && !seen[p.TenderID] {
			seen[p.TenderID] = true
			tenderIDs = append(tenderIDs, p.TenderID)
		}
	}
	names := make(map[uuid.UUID]string, len(tenderIDs))
	if len(tenderIDs) > 0 {
		if tenders, terr := h.db.Tender.Query().Where(enttender.TenantID(tid), enttender.IDIn(tenderIDs...)).All(ctx); terr == nil {
			for _, t := range tenders {
				names[t.ID] = t.Name
			}
		}
	}
	byLabel := make(map[string]float64)
	for _, p := range payments {
		label := names[p.TenderID]
		if label == "" {
			method, _ := p.PaymentData["method"].(string)
			label = paymentMethodLabel(shifts.NormalizeMethod(method), p.PaymentData)
		}
		byLabel[label] += p.Amount
		total += p.Amount
	}
	return tenderRows(byLabel), total
}

// tenderRows renders label totals as AccuPOS-style "NN - NAME" rows in a stable, alphabetical
// order so the codes are deterministic.
func tenderRows(byLabel map[string]float64) []docs.KV {
	labels := make([]string, 0, len(byLabel))
	for l := range byLabel {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	rows := make([]docs.KV, 0, len(labels))
	for i, l := range labels {
		rows = append(rows, docs.KV{Label: fmt.Sprintf("%02d - %s", i+1, strings.ToUpper(l)), Value: fmtAmount(byLabel[l])})
	}
	return rows
}

// ── amount/quantity formatting (display strings for docs cells) ─────────────────

// fmtAmount renders a money value as "1,234.56" (thousands separators, 2 decimals). The docs engine
// right-aligns Money columns and carries the currency code separately, matching the render tests.
func fmtAmount(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	dec := s[len(s)-3:]
	intPart := s[:len(s)-3]
	neg := strings.HasPrefix(intPart, "-")
	if neg {
		intPart = intPart[1:]
	}
	out := ""
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			out += ","
		}
		out += string(c)
	}
	if neg {
		out = "-" + out
	}
	return out + dec
}

// fmtQty renders a quantity trimming trailing zeros ("2", "2.5", "12").
func fmtQty(v float64) string {
	s := strconv.FormatFloat(v, 'f', 3, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" || s == "-0" {
		return "0"
	}
	return s
}

// parseReportRange parses ?from/?to (RFC3339 or YYYY-MM-DD), defaulting to today
// 00:00 → now in loc (the tenant timezone) so the printed PDF matches the JSON
// reports' tenant-local day boundaries rather than UTC.
func parseReportRange(r *http.Request, loc *time.Location) (from, to time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	from = startOfDayIn(now, loc)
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
	return from, to
}

// ── 1. Reset Summary Report ─────────────────────────────────────────────────────

// ResetSummary handles GET /{tenantID}/pos/reports/reset-summary — the AccuPOS "Reset Summary
// Report" (Z/reset): tender summary, item types, voids/returns, taxable/tax totals and servers.
func (h *ReportPDFHandler) ResetSummary(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("reset-summary: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate reset summary", http.StatusInternalServerError)
		return
	}
	orderIDs := make([]uuid.UUID, 0, len(orders))
	for _, o := range orders {
		orderIDs = append(orderIDs, o.ID)
	}

	// (a) Tender Summary.
	tenderSummary, tenderTotal := h.tenderBreakdown(ctx, tid, orderIDs)
	tenderSummary = append(tenderSummary, docs.KV{Label: "Tendering Total", Value: fmtAmount(tenderTotal), Bold: true, Rule: true})

	// (b) Item Types (grouped by catalog category) + totals (taxable/nontaxable/tax) + items sold.
	type catAgg struct {
		qty, amount float64
	}
	byCat := make(map[string]*catAgg)
	var itemsSold, totalTaxable, totalNontaxable, totalTax, grandTotal float64
	// Same per-order Currency override pattern as DailySales/MostProfitablePDF — a report is
	// generated for one tenant's orders, which may not be KES.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		grandTotal += o.TotalAmount
		for _, l := range o.Edges.Lines {
			// POSOrderLine.Category is the real, always-populated column — see the same
			// fix in reports.go SalesByCategory (l.Metadata never carries "category").
			cat := l.Category
			if cat == "" {
				cat = "Uncategorised"
			}
			if byCat[cat] == nil {
				byCat[cat] = &catAgg{}
			}
			byCat[cat].qty += l.Quantity
			byCat[cat].amount += l.TotalPrice
			itemsSold += l.Quantity

			// Taxable/tax split mirrors TaxReport: rate>0 ⇒ taxable, else nontaxable.
			lineTotal := l.UnitPrice * l.Quantity
			rate := 0.0
			if l.TaxRate != nil {
				rate = *l.TaxRate
			}
			if rate > 0 {
				totalTaxable += lineTotal
				totalTax += lineTotal * (rate / 100)
			} else {
				totalNontaxable += lineTotal
			}
		}
	}
	catNames := make([]string, 0, len(byCat))
	for name := range byCat {
		catNames = append(catNames, name)
	}
	sort.Slice(catNames, func(i, j int) bool { return byCat[catNames[i]].amount > byCat[catNames[j]].amount })
	itemTypeRows := make([][]docs.Cell, 0, len(catNames))
	for _, name := range catNames {
		a := byCat[name]
		itemTypeRows = append(itemTypeRows, []docs.Cell{docs.Text(strings.ToUpper(name)), docs.Text(fmtQty(a.qty)), docs.Text(fmtAmount(a.amount))})
	}

	// (c) Voids / Returns.
	voided, verr := h.db.POSOrder.Query().
		Where(voidedPreds(tid, oid, from, to)...).All(ctx)
	if verr != nil {
		h.log.Warn("reset-summary: voided query failed", zap.Error(verr))
	}
	var voidQty, voidAmount float64
	for _, o := range voided {
		voidAmount += o.TotalAmount
		voidQty++
	}
	// Completed returns of THIS outlet only: the Z report used to add every outlet's returns,
	// pending and rejected included, into "Returns Refunded".
	scopeOutlet := uuid.Nil
	if oid != nil {
		scopeOutlet = *oid
	}
	returnCount, returnAmount, rerr := returnTotals(ctx, h.db, returnPreds(tid, scopeOutlet, from, to, posreturn.StatusCompleted))
	if rerr != nil {
		h.log.Warn("reset-summary: returns query failed", zap.Error(rerr))
	}
	voidReturnPairs := []docs.KV{
		{Label: "Voided Orders (qty)", Value: fmtQty(voidQty)},
		{Label: "Voided Amount", Value: fmtAmount(voidAmount)},
		{Label: "Returns (count)", Value: strconv.Itoa(returnCount)},
		{Label: "Returns Refunded", Value: fmtAmount(returnAmount), Rule: true},
	}

	// (d) Totals.
	totalsPairs := []docs.KV{
		{Label: "Taxable", Value: fmtAmount(totalTaxable)},
		{Label: "Nontaxable", Value: fmtAmount(totalNontaxable)},
		{Label: "Tax", Value: fmtAmount(totalTax)},
		{Label: "Total", Value: fmtAmount(grandTotal), Bold: true, Rule: true},
	}

	// (e) Servers.
	byUser := make(map[uuid.UUID]float64)
	for _, o := range orders {
		byUser[o.UserID] += o.TotalAmount
	}
	uids := make([]uuid.UUID, 0, len(byUser))
	for id := range byUser {
		uids = append(uids, id)
	}
	names := resolveStaffNames(ctx, h.db, h.log, tid, uids)
	serverPairs := make([]docs.KV, 0, len(byUser))
	for id, net := range byUser {
		n := names[id]
		if n == "" {
			n = "Unknown"
		}
		serverPairs = append(serverPairs, docs.KV{Label: n, Value: fmtAmount(net)})
	}
	sort.Slice(serverPairs, func(i, j int) bool { return serverPairs[i].Label < serverPairs[j].Label })

	report := h.newReport(ctx, tid, oid, "Reset Summary Report", "Z / Reset", from, to, false)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Tendering Total", Value: currency + " " + fmtAmount(tenderTotal), Sub: fmt.Sprintf("%d order(s)", len(orders))},
		{Label: "Items Sold", Value: fmtQty(itemsSold), Sub: fmt.Sprintf("%d item type(s)", len(byCat))},
		{Label: "Voids", Value: fmtQty(voidQty), Sub: currency + " " + fmtAmount(voidAmount)},
	}
	report.Sections = []docs.Section{
		{Kind: docs.SectionKeyValue, Title: "Tender Summary", Pairs: tenderSummary},
		{
			Kind:    docs.SectionTable,
			Title:   "Item Types",
			Columns: []docs.Column{{Header: "Item Type", Weight: 2}, {Header: "Quantity", Weight: 1, Align: "R"}, {Header: "Amount", Weight: 1, Money: true}},
			Rows:    itemTypeRows,
			Total:   []docs.Cell{docs.BoldText("Report Total"), docs.BoldText(fmtQty(itemsSold)), docs.BoldText(fmtAmount(grandTotal))},
		},
		{Kind: docs.SectionKeyValue, Title: "Voids / Returns", Pairs: voidReturnPairs},
		{Kind: docs.SectionKeyValue, Title: "Totals", Pairs: totalsPairs},
		{Kind: docs.SectionKeyValue, Title: "Servers", Pairs: serverPairs},
	}
	h.write(w, r, report, "reset-summary")
}

// voidedPreds builds the predicate set for voided orders in range (outlet-scoped) — mirrors VoidSummary.
func voidedPreds(tid uuid.UUID, oid *uuid.UUID, from, to time.Time) []predicate.POSOrder {
	preds := []predicate.POSOrder{
		posorder.TenantID(tid),
		posorder.StatusEQ("voided"),
		posorder.CreatedAtGTE(from),
		posorder.CreatedAtLTE(to),
	}
	if oid != nil {
		preds = append(preds, posorder.OutletID(*oid))
	}
	return preds
}

// ── 2. Sales by Item Type ───────────────────────────────────────────────────────

// SalesByItemType handles GET /{tenantID}/pos/reports/sales-by-item-type — one table per item
// type/category (item, description, qty, amount) with per-group totals, a report total and a chart.
func (h *ReportPDFHandler) SalesByItemType(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("sales-by-item-type: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate sales by item type", http.StatusInternalServerError)
		return
	}

	type itemAgg struct {
		sku, name   string
		qty, amount float64
	}
	// category → sku → agg
	byCat := make(map[string]map[string]*itemAgg)
	catTotals := make(map[string]float64)
	var grandTotal float64
	// Same per-order Currency override pattern as DailySales/MostProfitablePDF — a report is
	// generated for one tenant's orders, which may not be KES.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		for _, l := range o.Edges.Lines {
			// POSOrderLine.Category is the real, always-populated column — see the same
			// fix in reports.go SalesByCategory (l.Metadata never carries "category").
			cat := l.Category
			if cat == "" {
				cat = "Uncategorised"
			}
			if byCat[cat] == nil {
				byCat[cat] = make(map[string]*itemAgg)
			}
			key := l.Sku
			if key == "" {
				key = l.Name
			}
			if byCat[cat][key] == nil {
				byCat[cat][key] = &itemAgg{sku: l.Sku, name: l.Name}
			}
			byCat[cat][key].qty += l.Quantity
			byCat[cat][key].amount += l.TotalPrice
			catTotals[cat] += l.TotalPrice
			grandTotal += l.TotalPrice
		}
	}

	catNames := make([]string, 0, len(byCat))
	for name := range byCat {
		catNames = append(catNames, name)
	}
	sort.Slice(catNames, func(i, j int) bool { return catTotals[catNames[i]] > catTotals[catNames[j]] })

	cols := []docs.Column{
		{Header: "Item", Weight: 1.2},
		{Header: "Description", Weight: 2.2},
		{Header: "Quantity", Weight: 1, Align: "R"},
		{Header: "Amount", Weight: 1.2, Money: true},
	}
	sections := make([]docs.Section, 0, len(catNames)+2)
	bars := make([]docs.Bar, 0, len(catNames))
	for _, cat := range catNames {
		items := byCat[cat]
		rows := make([][]docs.Cell, 0, len(items))
		var catQty float64
		itemsList := make([]*itemAgg, 0, len(items))
		for _, a := range items {
			itemsList = append(itemsList, a)
		}
		sort.Slice(itemsList, func(i, j int) bool { return itemsList[i].amount > itemsList[j].amount })
		for _, a := range itemsList {
			catQty += a.qty
			rows = append(rows, []docs.Cell{docs.Text(a.sku), docs.Text(a.name), docs.Text(fmtQty(a.qty)), docs.Text(fmtAmount(a.amount))})
		}
		sections = append(sections, docs.Section{
			Kind:    docs.SectionTable,
			Title:   strings.ToUpper(cat),
			Columns: cols,
			Rows:    rows,
			Total:   []docs.Cell{docs.BoldText("Subtotal"), docs.Text(""), docs.BoldText(fmtQty(catQty)), docs.BoldText(fmtAmount(catTotals[cat]))},
		})
		bars = append(bars, docs.Bar{Label: cat, Value: catTotals[cat]})
	}
	// Final report total.
	sections = append(sections, docs.Section{
		Kind:  docs.SectionKeyValue,
		Title: "Report Total",
		Pairs: []docs.KV{{Label: "All Item Types", Value: fmtAmount(grandTotal), Bold: true, Rule: true}},
	})
	// Chart of each group's amount.
	sections = append(sections, docs.Section{Kind: docs.SectionChart, Title: "Sales by Item Type", ValueUnit: currency, Bars: bars})

	report := h.newReport(ctx, tid, oid, "Sales by Item Type", "", from, to, false)
	report.Currency = currency
	report.Sections = sections
	h.write(w, r, report, "sales-by-item-type")
}

// ── 3. Daily Sales ──────────────────────────────────────────────────────────────

// DailySales handles GET /{tenantID}/pos/reports/daily-sales — cards + a per-day table (orders, net,
// VAT, gross). Mirrors ExportDailyReport's day-bucket computation.
func (h *ReportPDFHandler) DailySales(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("daily-sales: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate daily sales", http.StatusInternalServerError)
		return
	}

	type dayRow struct {
		orders                int
		net, tax, gross, cost float64
		netRevenue, profit    float64
	}
	// Same cost/attribution machinery as MostProfitableItems/SalesByHour/GetSummary, so the
	// Gross Profit card here always agrees with the on-screen dashboard and other reports.
	// Resolved from the local POSCatalogOverride cache — see resolveUnitCostsBySKU.
	costBySKU := resolveUnitCostsBySKU(ctx, h.db, tid, collectOrderSKUs(orders))
	buckets := make(map[string]*dayRow)
	var totOrders int
	var totNet, totTax, totGross, totCost, totNetRevenue, totProfit float64
	// Same per-order Currency override pattern as MostProfitablePDF/MostProfitableItems — a
	// report is generated for one tenant's orders, which may not be KES.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		// Bucket by the EFFECTIVE reporting date (business_date override when set), not raw
		// created_at — completedOrders already SELECTS rows by effective date range
		// (effectiveDateGTE/LTE above), so bucketing by raw created_at here would land a
		// backdated sale in the wrong day's row even though it was correctly included.
		day := ordersmod.EffectiveOrderDate(o).UTC().Format("2006-01-02")
		if buckets[day] == nil {
			buckets[day] = &dayRow{}
		}
		buckets[day].orders++
		buckets[day].net += o.Subtotal
		buckets[day].tax += o.TaxTotal
		buckets[day].gross += o.TotalAmount
		totOrders++
		totNet += o.Subtotal
		totTax += o.TaxTotal
		totGross += o.TotalAmount
		// LineProfit nets VAT out of revenue before subtracting cost — see report_attribution.go —
		// so "Profit" here always agrees with GetSummary/SalesSummary/MostProfitableItems instead
		// of subtracting cost from the VAT-inclusive gross column.
		for _, al := range AttributeOrderLines(o) {
			netRevenue, cost, profit := LineProfit(al, costBySKU[al.SKU])
			buckets[day].cost += cost
			buckets[day].netRevenue += netRevenue
			buckets[day].profit += profit
			totCost += cost
			totNetRevenue += netRevenue
			totProfit += profit
		}
	}
	days := make([]string, 0, len(buckets))
	for d := range buckets {
		days = append(days, d)
	}
	sort.Strings(days)
	rows := make([][]docs.Cell, 0, len(days))
	for _, d := range days {
		b := buckets[d]
		rows = append(rows, []docs.Cell{
			docs.Text(d),
			docs.Text(strconv.Itoa(b.orders)),
			docs.Text(fmtAmount(b.net)),
			docs.Text(fmtAmount(b.tax)),
			docs.Text(fmtAmount(b.gross)),
			docs.Text(fmtAmount(b.profit)),
		})
	}
	grossProfit := totProfit
	marginPct := 0.0
	if totNetRevenue != 0 {
		marginPct = grossProfit / totNetRevenue * 100
	}

	report := h.newReport(ctx, tid, oid, "Daily Sales", "", from, to, false)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Gross Revenue", Value: currency + " " + fmtAmount(totGross), Sub: fmt.Sprintf("%d order(s)", totOrders)},
		{Label: "Orders", Value: strconv.Itoa(totOrders)},
		{Label: "Gross Profit", Value: currency + " " + fmtAmount(grossProfit), Sub: fmt.Sprintf("%.1f%% margin", marginPct)},
	}
	report.Sections = []docs.Section{{
		Kind:  docs.SectionTable,
		Title: "Sales by Day",
		Columns: []docs.Column{
			{Header: "Date", Weight: 1.6},
			{Header: "Orders", Weight: 1, Align: "R"},
			{Header: "Net", Weight: 1.2, Money: true},
			{Header: "VAT", Weight: 1.2, Money: true},
			{Header: "Gross", Weight: 1.2, Money: true},
			{Header: "Profit", Weight: 1.2, Money: true},
		},
		Rows: rows,
		Total: []docs.Cell{
			docs.BoldText("Total"),
			docs.BoldText(strconv.Itoa(totOrders)),
			docs.BoldText(fmtAmount(totNet)),
			docs.BoldText(fmtAmount(totTax)),
			docs.BoldText(fmtAmount(totGross)),
			docs.BoldText(fmtAmount(grossProfit)),
		},
	}}
	if outletmw.ProfitHidden(r.Context()) {
		report.Cards = withoutProfitCards(report.Cards)
		hideProfitColumns(&report.Sections[0], 1) // Profit
	}
	h.write(w, r, report, "daily-sales")
}

// ── 4. Shift (X) Report ─────────────────────────────────────────────────────────

// ShiftReportPDF handles GET /{tenantID}/pos/reports/shift/{sessionID} — a per-shift X report:
// open/close, sales, tender breakdown and cash variance. Mirrors ReportsHandler.ShiftReport.
func (h *ReportPDFHandler) ShiftReportPDF(w http.ResponseWriter, r *http.Request) {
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
	ctx := r.Context()

	session, err := h.db.POSDeviceSession.Get(ctx, sessionID)
	if err != nil || session.TenantID != tid {
		jsonError(w, "session not found", http.StatusNotFound)
		return
	}
	// Resolve the device's outlet so the shift/X-report — inherently a single-drawer, single-outlet
	// document — carries its outlet name + address instead of rendering tenant-wide with a blank
	// scope.
	var shiftOutletID *uuid.UUID
	if device, derr := h.db.POSDevice.Get(ctx, session.DeviceID); derr == nil {
		shiftOutletID = &device.OutletID
	}

	// Same scope as the shift screen and the close variance (shifts.Summarize): the shift user's
	// sales and takings inside the shift window.
	sum, err := shifts.Summarize(ctx, h.db, session)
	if err != nil {
		h.log.Error("shift report: summary failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	currency := "KES"
	if sum.Currency != "" {
		currency = sum.Currency
	}
	totalRevenue, totalTax, totalDiscount, totalRefunds := sum.Revenue, sum.Tax, sum.Discount, sum.Refunds
	byLabel := make(map[string]float64, len(sum.Methods))
	for _, m := range sum.Methods {
		byLabel[exportMethodLabel(m.Method)] += m.Amount
	}
	shiftTenders := append(tenderRows(byLabel), docs.KV{Label: "Tendering Total", Value: fmtAmount(sum.PaymentsTotal), Bold: true, Rule: true})
	staffName := session.UserID.String()
	if names := staffNames(ctx, h.db, tid, []uuid.UUID{session.UserID}); names[session.UserID] != "" {
		staffName = names[session.UserID]
	}
	deviceLabel := session.DeviceID.String()
	if from, ok := session.Metadata[audit.KeyOpenedFrom].(map[string]any); ok {
		if l := clientLabel(from); l != "" {
			deviceLabel = l
		}
	}

	closedAt := "—"
	if session.ClosedAt != nil {
		closedAt = session.ClosedAt.UTC().Format("02 Jan 2006 15:04")
	}
	closingFloat := 0.0
	if session.ClosingFloat != nil {
		closingFloat = *session.ClosingFloat
	}
	variance := 0.0
	if session.Variance != nil {
		variance = *session.Variance
	}

	report := h.newReport(ctx, tid, shiftOutletID, "Shift Report", "X Report", session.OpenedAt.UTC(), timeOrNow(session.ClosedAt), false)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Net Sales", Value: currency + " " + fmtAmount(totalRevenue-totalRefunds), Sub: fmt.Sprintf("%d order(s)", sum.OrderCount)},
		{Label: "Refunds", Value: currency + " " + fmtAmount(totalRefunds)},
		{Label: "Cash Variance", Value: currency + " " + fmtAmount(variance)},
	}
	report.Sections = []docs.Section{
		{Kind: docs.SectionKeyValue, Title: "Shift", Pairs: []docs.KV{
			{Label: "Session", Value: session.ID.String()},
			{Label: "Staff", Value: staffName},
			{Label: "Device", Value: deviceLabel},
			{Label: "Opened", Value: session.OpenedAt.UTC().Format("02 Jan 2006 15:04")},
			{Label: "Closed", Value: closedAt},
			{Label: "Status", Value: strings.ToUpper(session.SessionStatus)},
		}},
		{Kind: docs.SectionKeyValue, Title: "Sales", Pairs: []docs.KV{
			{Label: "Orders", Value: strconv.Itoa(sum.OrderCount)},
			{Label: "Voids", Value: strconv.Itoa(sum.VoidCount)},
			{Label: "Gross Sales", Value: fmtAmount(totalRevenue)},
			{Label: "Tax", Value: fmtAmount(totalTax)},
			{Label: "Discounts", Value: fmtAmount(totalDiscount)},
			{Label: "Refunds", Value: fmtAmount(totalRefunds)},
			{Label: "Net Sales", Value: fmtAmount(totalRevenue - totalRefunds), Bold: true, Rule: true},
		}},
		{Kind: docs.SectionKeyValue, Title: "Tender Breakdown", Pairs: shiftTenders},
		{Kind: docs.SectionKeyValue, Title: "Cash", Pairs: []docs.KV{
			{Label: "Opening Float", Value: fmtAmount(session.FloatAmount)},
			{Label: "Cash Taken", Value: fmtAmount(sum.CashTaken)},
			{Label: "Cash Refunds", Value: fmtAmount(sum.CashRefunds)},
			{Label: "Expected Cash", Value: fmtAmount(sum.ExpectedCash), Bold: true},
			{Label: "Closing Float", Value: fmtAmount(closingFloat)},
			{Label: "Variance", Value: fmtAmount(variance), Bold: true, Rule: true},
		}},
	}
	// Close-of-day deposit instruction (C10), only when treasury gave one at close.
	if pairs := depositInstructionPairs(session.Metadata); len(pairs) > 0 {
		report.Sections = append(report.Sections, docs.Section{Kind: docs.SectionKeyValue, Title: "Deposit Instruction", Pairs: pairs})
	}
	h.write(w, r, report, "shift-report")
}

// timeOrNow returns the pointed-to time (UTC) or now when nil — used for an open shift's period end.
func timeOrNow(t *time.Time) time.Time {
	if t != nil {
		return t.UTC()
	}
	return time.Now().UTC()
}

// ── 5. Sales by Staff ───────────────────────────────────────────────────────────

// SalesByStaffPDF handles GET /{tenantID}/pos/reports/staff — landscape per-server sales table.
// Mirrors ReportsHandler.SalesByStaff.
func (h *ReportPDFHandler) SalesByStaffPDF(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	// withLines=true so cost/profit can be attributed per staff below — same cost/attribution
	// machinery as DailySales/MostProfitableItems/SalesByHour/GetSummary, so this report's
	// Gross Profit card always agrees with the on-screen dashboard and other reports.
	completed, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("staff report: completed query failed", zap.Error(err))
		jsonError(w, "failed to generate staff report", http.StatusInternalServerError)
		return
	}
	voidPreds := voidedPreds(tid, oid, from, to)
	voided, err := h.db.POSOrder.Query().Where(voidPreds...).All(ctx)
	if err != nil {
		h.log.Error("staff report: voided query failed", zap.Error(err))
		jsonError(w, "failed to generate staff report", http.StatusInternalServerError)
		return
	}

	costBySKU := resolveUnitCostsBySKU(ctx, h.db, tid, collectOrderSKUs(completed))

	type staffBucket struct {
		orders            int
		revenue, discount float64
		cost              float64
		// netRevenue/profit use the centralized LineProfit formula (VAT netted out of revenue) —
		// see report_attribution.go — so this report's Gross Profit card always agrees with
		// GetSummary/SalesSummary/MostProfitableItems.
		netRevenue, profit float64
		voids              int
	}
	buckets := make(map[uuid.UUID]*staffBucket)
	// Same per-order Currency override pattern as DailySales/MostProfitablePDF — a report is
	// generated for one tenant's orders, which may not be KES.
	currency := "KES"
	for _, o := range completed {
		if o.Currency != "" {
			currency = o.Currency
		}
		if buckets[o.UserID] == nil {
			buckets[o.UserID] = &staffBucket{}
		}
		buckets[o.UserID].orders++
		buckets[o.UserID].revenue += o.TotalAmount
		buckets[o.UserID].discount += o.DiscountTotal
		for _, al := range AttributeOrderLines(o) {
			netRevenue, cost, profit := LineProfit(al, costBySKU[al.SKU])
			buckets[o.UserID].cost += cost
			buckets[o.UserID].netRevenue += netRevenue
			buckets[o.UserID].profit += profit
		}
	}
	for _, o := range voided {
		if buckets[o.UserID] == nil {
			buckets[o.UserID] = &staffBucket{}
		}
		buckets[o.UserID].voids++
	}
	ids := make([]uuid.UUID, 0, len(buckets))
	for id := range buckets {
		ids = append(ids, id)
	}
	names := resolveStaffNames(ctx, h.db, h.log, tid, ids)

	type staffRow struct {
		name   string
		bucket *staffBucket
	}
	list := make([]staffRow, 0, len(buckets))
	for id, b := range buckets {
		n := names[id]
		if n == "" {
			n = "Unknown"
		}
		list = append(list, staffRow{name: n, bucket: b})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].bucket.revenue > list[j].bucket.revenue })

	rows := make([][]docs.Cell, 0, len(list))
	var totOrders, totVoids int
	var totRevenue, totDiscount, totNetRevenue, totProfit float64
	for _, s := range list {
		b := s.bucket
		rows = append(rows, []docs.Cell{
			docs.Text(s.name),
			docs.Text(strconv.Itoa(b.orders)),
			docs.Text(fmtAmount(b.revenue)),
			docs.Text(fmtAmount(b.discount)),
			docs.Text(strconv.Itoa(b.voids)),
			docs.Text(fmtAmount(b.profit)),
		})
		totOrders += b.orders
		totVoids += b.voids
		totRevenue += b.revenue
		totDiscount += b.discount
		totNetRevenue += b.netRevenue
		totProfit += b.profit
	}
	marginPct := 0.0
	if totNetRevenue != 0 {
		marginPct = totProfit / totNetRevenue * 100
	}

	// Chart: revenue by server. Capped at the top 12 so the bar labels stay readable — the
	// full breakdown (including everyone else) is still in the table above.
	chartList := list
	if len(chartList) > 12 {
		chartList = chartList[:12]
	}
	bars := make([]docs.Bar, 0, len(chartList))
	for _, s := range chartList {
		bars = append(bars, docs.Bar{Label: s.name, Value: s.bucket.revenue})
	}

	report := h.newReport(ctx, tid, oid, "Sales by Staff", "", from, to, true)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Total Revenue", Value: currency + " " + fmtAmount(totRevenue)},
		{Label: "Orders", Value: strconv.Itoa(totOrders)},
		{Label: "Gross Profit", Value: currency + " " + fmtAmount(totProfit), Sub: fmt.Sprintf("%.1f%% margin", marginPct)},
		{Label: "Voids", Value: strconv.Itoa(totVoids)},
	}
	report.Sections = []docs.Section{
		{
			Kind:  docs.SectionTable,
			Title: "Servers",
			Columns: []docs.Column{
				{Header: "Server", Weight: 2.2},
				{Header: "Orders", Weight: 1, Align: "R"},
				{Header: "Net Sales", Weight: 1.4, Money: true},
				{Header: "Discounts", Weight: 1.4, Money: true},
				{Header: "Voids", Weight: 1, Align: "R"},
				{Header: "Gross Profit", Weight: 1.4, Money: true},
			},
			Rows: rows,
			Total: []docs.Cell{
				docs.BoldText("Total"),
				docs.BoldText(strconv.Itoa(totOrders)),
				docs.BoldText(fmtAmount(totRevenue)),
				docs.BoldText(fmtAmount(totDiscount)),
				docs.BoldText(strconv.Itoa(totVoids)),
				docs.BoldText(fmtAmount(totProfit)),
			},
		},
		{Kind: docs.SectionChart, Title: "Revenue by Server", ValueUnit: currency, Bars: bars},
	}
	if outletmw.ProfitHidden(r.Context()) {
		report.Cards = withoutProfitCards(report.Cards)
		hideProfitColumns(&report.Sections[0], 1) // Gross Profit
	}
	h.write(w, r, report, "sales-by-staff")
}

// ── 6. Tax Report ───────────────────────────────────────────────────────────────

// TaxReportPDF handles GET /{tenantID}/pos/reports/tax-document — tax lines grouped by KRA code +
// rate with totals. Mirrors ReportsHandler.TaxReport.
func (h *ReportPDFHandler) TaxReportPDF(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("tax report: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate tax report", http.StatusInternalServerError)
		return
	}

	type bucketKey struct {
		code string
		rate float64
	}
	type taxBucket struct {
		code         string
		rate         float64
		taxable, tax float64
	}
	buckets := make(map[bucketKey]*taxBucket)
	var totalTaxable, totalTax float64
	// Same per-order Currency override pattern as DailySales/MostProfitablePDF — a report is
	// generated for one tenant's orders, which may not be KES.
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		for _, l := range o.Edges.Lines {
			rate := 0.0
			if l.TaxRate != nil {
				rate = *l.TaxRate
			}
			lineTotal := l.UnitPrice * l.Quantity
			taxAmt := lineTotal * (rate / 100)
			k := bucketKey{code: l.TaxKraCode, rate: rate}
			if buckets[k] == nil {
				buckets[k] = &taxBucket{code: l.TaxKraCode, rate: rate}
			}
			buckets[k].taxable += lineTotal
			buckets[k].tax += taxAmt
			totalTaxable += lineTotal
			totalTax += taxAmt
		}
	}
	list := make([]*taxBucket, 0, len(buckets))
	for _, b := range buckets {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].tax > list[j].tax })

	rows := make([][]docs.Cell, 0, len(list))
	for _, b := range list {
		code := b.code
		if code == "" {
			code = "—"
		}
		rows = append(rows, []docs.Cell{
			docs.Text(code),
			docs.Text(fmtQty(b.rate) + "%"),
			docs.Text(fmtAmount(b.taxable)),
			docs.Text(fmtAmount(b.tax)),
		})
	}

	report := h.newReport(ctx, tid, oid, "Tax Report", "eTIMS / VAT", from, to, false)
	report.Currency = currency
	report.Sections = []docs.Section{{
		Kind:  docs.SectionTable,
		Title: "Tax by Code & Rate",
		Columns: []docs.Column{
			{Header: "KRA Code", Weight: 1.4},
			{Header: "Rate", Weight: 1, Align: "R"},
			{Header: "Taxable Amount", Weight: 1.6, Money: true},
			{Header: "Tax Amount", Weight: 1.6, Money: true},
		},
		Rows: rows,
		Total: []docs.Cell{
			docs.BoldText("Total"),
			docs.Text(""),
			docs.BoldText(fmtAmount(totalTaxable)),
			docs.BoldText(fmtAmount(totalTax)),
		},
	}}
	h.write(w, r, report, "tax-document")
}

// ── 7. Most Profitable Items ────────────────────────────────────────────────────

// MostProfitablePDF handles GET /{tenantID}/pos/reports/most-profitable-document — items ranked by
// profit. Mirrors ReportsHandler.MostProfitableItems.
func (h *ReportPDFHandler) MostProfitablePDF(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	limit := 20
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, perr := strconv.Atoi(ls); perr == nil && n > 0 {
			limit = n
		}
	}

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("most-profitable: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate most profitable report", http.StatusInternalServerError)
		return
	}

	type itemAgg struct {
		sku, name                                              string
		units, revenue, unitCost, profit, marginPct, cost, tax float64
	}
	// Batched (not N+1), resolved from the local POSCatalogOverride cache — see
	// resolveUnitCostsBySKU for the GOODS-cost_price vs RECIPE-cost_per_portion split. Mirrors
	// ReportsHandler.MostProfitableItems exactly. Resolved BEFORE building buckets: each line's
	// cost is accumulated as it's attributed (preferring that line's own point-in-time
	// UnitCostAtSale snapshot over this live map — see report_attribution.go), not derived after
	// the fact from a single bucket-level unitCost*units, which is wrong the moment a SKU's cost
	// changed partway through the window.
	costBySKU := resolveUnitCostsBySKU(ctx, h.db, tid, collectOrderSKUs(orders))
	buckets := make(map[string]*itemAgg)
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		// AttributeOrderLines (see report_attribution.go) fixes a voided line contributing its
		// pre-void units, and prices revenue as each line's prorated share of order.TotalAmount
		// rather than quantity*unit_price — mirrors ReportsHandler.MostProfitableItems exactly.
		for i, al := range AttributeOrderLines(o) {
			l := o.Edges.Lines[i]
			b := buckets[al.SKU]
			if b == nil {
				b = &itemAgg{sku: al.SKU, name: l.Name}
				buckets[al.SKU] = b
			}
			if b.name == "" {
				b.name = l.Name
			}
			b.units += al.Quantity
			b.revenue += al.Revenue
			b.tax += al.Tax
			// netRevenue excludes VAT — same centralized basis as GetSummary/SalesSummary (see
			// LineProfit) — so this ranking's Profit/Margin never disagrees with the dashboard.
			_, cost, profit := LineProfit(al, costBySKU[al.SKU])
			b.cost += cost
			b.profit += profit
		}
	}
	for _, b := range buckets {
		if b.units != 0 {
			b.unitCost = b.cost / b.units
		}
		netRevenue := b.revenue - b.tax
		if netRevenue != 0 {
			b.marginPct = b.profit / netRevenue * 100
		}
	}
	list := make([]*itemAgg, 0, len(buckets))
	var totRevenue, totCost, totProfit, totNetRevenue float64
	for _, b := range buckets {
		list = append(list, b)
		totRevenue += b.revenue
		totCost += b.cost
		totProfit += b.profit
		totNetRevenue += b.revenue - b.tax
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].profit != list[j].profit {
			return list[i].profit > list[j].profit
		}
		return list[i].revenue > list[j].revenue
	})
	if len(list) > limit {
		list = list[:limit]
	}

	rows := make([][]docs.Cell, 0, len(list))
	for _, b := range list {
		name := b.name
		if name == "" {
			name = b.sku
		}
		rows = append(rows, []docs.Cell{
			docs.Text(name),
			docs.Text(fmtQty(b.units)),
			docs.Text(fmtAmount(b.revenue)),
			docs.Text(fmtAmount(b.cost)),
			docs.Text(fmtAmount(b.profit)),
			docs.Text(fmtQty(b.marginPct) + "%"),
		})
	}
	totMargin := 0.0
	if totNetRevenue != 0 {
		totMargin = totProfit / totNetRevenue * 100
	}

	report := h.newReport(ctx, tid, oid, "Most Profitable Items", "", from, to, true)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Total Revenue", Value: currency + " " + fmtAmount(totRevenue)},
		{Label: "Total Cost", Value: currency + " " + fmtAmount(totCost)},
		{Label: "Gross Profit", Value: currency + " " + fmtAmount(totProfit), Sub: fmt.Sprintf("%.1f%% margin", totMargin)},
	}
	report.Sections = []docs.Section{{
		Kind:  docs.SectionTable,
		Title: "Profitability Ranking",
		Columns: []docs.Column{
			{Header: "Item", Weight: 2.4},
			{Header: "Qty", Weight: 1, Align: "R"},
			{Header: "Revenue", Weight: 1.4, Money: true},
			{Header: "Cost", Weight: 1.4, Money: true},
			{Header: "Profit", Weight: 1.4, Money: true},
			{Header: "Margin", Weight: 1, Align: "R"},
		},
		Rows: rows,
		Total: []docs.Cell{
			docs.BoldText("Total"),
			docs.Text(""),
			docs.BoldText(fmtAmount(totRevenue)),
			docs.BoldText(fmtAmount(totCost)),
			docs.BoldText(fmtAmount(totProfit)),
			docs.BoldText(fmtQty(totMargin) + "%"),
		},
	}}
	h.write(w, r, report, "most-profitable-document")
}

// ProfitabilityGroupedDocument handles GET /{tenantID}/pos/reports/profitability-grouped-document
// ?group_by=manufacturer|category|brand|outlet|staff|day|customer — the PDF/CSV export (both
// rendered from the one `report` below via h.write) for the Profitability page's non-Products
// tabs. All 7 dimensions share one row shape ({group, units_sold, revenue, profit, margin_pct}),
// so this is ONE handler rather than one per dimension — reuses the EXACT SAME
// computeProfitabilityGroups (reports_profitability_groups.go) the JSON ?group_by= endpoint
// (MostProfitableItems) calls, so an exported PDF/CSV can never disagree with what's on screen.
// The ungrouped per-item ranking (Products tab) is unaffected — that's still MostProfitablePDF.
func (h *ReportPDFHandler) ProfitabilityGroupedDocument(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	oid := h.outletScope(r)
	from, to := parseReportRange(r, requestTenantLocation(r, h.db))

	groupBy := r.URL.Query().Get("group_by")

	limit := 20
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, perr := strconv.Atoi(ls); perr == nil && n > 0 {
			limit = n
		}
	}

	orders, err := h.completedOrders(ctx, tid, oid, from, to, true)
	if err != nil {
		h.log.Error("profitability grouped export: orders query failed", zap.Error(err))
		jsonError(w, "failed to generate profitability report", http.StatusInternalServerError)
		return
	}

	// Same per-sku attribution MostProfitableItems/MostProfitablePDF use — needed here too since
	// the manufacturer/category/brand dimensions roll UP from per-sku numbers, not per-order ones.
	// Cost is resolved BEFORE building buckets so each line can be accumulated with its own
	// resolved cost (preferring that line's point-in-time UnitCostAtSale snapshot — see
	// report_attribution.go), not derived after the fact from a single bucket-level unit cost.
	skus := collectOrderSKUs(orders)
	costBySKU := resolveUnitCostsBySKU(ctx, h.db, tid, skus)
	buckets := make(map[string]*itemAgg)
	currency := "KES"
	for _, o := range orders {
		if o.Currency != "" {
			currency = o.Currency
		}
		for i, al := range AttributeOrderLines(o) {
			l := o.Edges.Lines[i]
			b, ok := buckets[al.SKU]
			if !ok {
				b = &itemAgg{SKU: al.SKU, Name: l.Name}
				buckets[al.SKU] = b
			}
			b.UnitsSold += al.Quantity
			b.Revenue += al.Revenue
			b.tax += al.Tax
			_, cost, profit := LineProfit(al, costBySKU[al.SKU])
			b.cost += cost
			b.Profit += profit
		}
	}
	for _, b := range buckets {
		if b.UnitsSold != 0 {
			b.UnitCost = b.cost / b.UnitsSold
		}
	}

	groups, recognized := computeProfitabilityGroups(ctx, h.db, h.log, tid, groupBy, buckets, skus, orders, costBySKU, limit)
	if !recognized {
		jsonError(w, "invalid or missing group_by (want one of: manufacturer, category, brand, outlet, staff, day, customer)", http.StatusBadRequest)
		return
	}

	rows := make([][]docs.Cell, 0, len(groups))
	var totRevenue, totProfit float64
	for _, g := range groups {
		rows = append(rows, []docs.Cell{
			docs.Text(g.Group),
			docs.Text(fmtQty(g.UnitsSold)),
			docs.Text(fmtAmount(g.Revenue)),
			docs.Text(fmtAmount(g.Profit)),
			docs.Text(fmtQty(g.MarginPct) + "%"),
		})
		totRevenue += g.Revenue
		totProfit += g.Profit
	}
	totMargin := 0.0
	if totRevenue != 0 {
		totMargin = totProfit / totRevenue * 100
	}

	groupByLabel := map[string]string{
		"manufacturer": "Manufacturer", "category": "Category", "brand": "Brand",
		"outlet": "Location", "staff": "Service Staff", "day": "Date", "customer": "Customer",
	}[groupBy]

	report := h.newReport(ctx, tid, oid, "Profitability by "+groupByLabel, "", from, to, true)
	report.Currency = currency
	report.Cards = []docs.Card{
		{Label: "Total Revenue", Value: currency + " " + fmtAmount(totRevenue)},
		{Label: "Gross Profit", Value: currency + " " + fmtAmount(totProfit), Sub: fmt.Sprintf("%.1f%% margin", totMargin)},
	}
	report.Sections = []docs.Section{{
		Kind:  docs.SectionTable,
		Title: groupByLabel,
		Columns: []docs.Column{
			{Header: groupByLabel, Weight: 2.4},
			{Header: "Qty", Weight: 1, Align: "R"},
			{Header: "Revenue", Weight: 1.4, Money: true},
			{Header: "Profit", Weight: 1.4, Money: true},
			{Header: "Margin", Weight: 1, Align: "R"},
		},
		Rows: rows,
		Total: []docs.Cell{
			docs.BoldText("Total"),
			docs.Text(""),
			docs.BoldText(fmtAmount(totRevenue)),
			docs.BoldText(fmtAmount(totProfit)),
			docs.BoldText(fmtQty(totMargin) + "%"),
		},
	}}
	h.write(w, r, report, "profitability-"+groupBy)
}

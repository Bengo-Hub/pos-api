package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/offsystemsheet"
	"github.com/bengobox/pos-service/internal/ent/offsystemsheetline"
	"github.com/bengobox/pos-service/internal/ent/tender"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/offsystem"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

// mediaTypeOffSystemReceipts holds private photos of hand-written receipt sheets (C11). They are
// hard deleted when the sheet is approved.
const mediaTypeOffSystemReceipts = "off-system-receipts"

// OffSystemSheetHandler serves off-system receipt capture (C11): a photo of a hand-written receipt
// sheet plus its structured lines, an approval queue with Fix (audited before and after), Reconcile
// totals, new photo versions, Reject with a reason, and Approve, which posts each line as a sale on
// the sheet's business date through the sales import path and then deletes every photo version.
type OffSystemSheetHandler struct {
	log      *zap.Logger
	client   *ent.Client
	orders   *POSOrderHandler
	media    *objectstore.Store
	audit    *audit.Service
	rbac     outletmw.PermissionChecker
	finalize func(ctx context.Context, order *ent.POSOrder)
}

// NewOffSystemSheetHandler builds the handler. finalize posts an approved sale downstream (stock,
// ledger); nil leaves the sales as imported history.
func NewOffSystemSheetHandler(log *zap.Logger, client *ent.Client, orders *POSOrderHandler, media *objectstore.Store,
	auditSvc *audit.Service, rbac outletmw.PermissionChecker, finalize func(ctx context.Context, order *ent.POSOrder)) *OffSystemSheetHandler {
	return &OffSystemSheetHandler{log: log, client: client, orders: orders, media: media, audit: auditSvc, rbac: rbac, finalize: finalize}
}

// RegisterRoutes mounts the routes on the tenant's /pos group.
func (h *OffSystemSheetHandler) RegisterRoutes(pos chi.Router) {
	pos.Route("/off-system-sheets", func(s chi.Router) {
		s.Get("/", h.List)
		s.Post("/", h.Create)
		s.Get("/{id}", h.Get)
		s.Post("/{id}/photos", h.UploadPhoto)
		s.Post("/{id}/lines", h.AddLine)
		s.Patch("/{id}/lines/{lineID}", h.FixLine)
		s.Delete("/{id}/lines/{lineID}", h.DeleteLine)
		s.Patch("/{id}", h.UpdateSheet)
		s.Get("/{id}/reconcile", h.Reconcile)
		s.Post("/{id}/submit", h.Submit)
		s.Post("/{id}/request-version", h.RequestVersion)
		s.Post("/{id}/reject", h.Reject)
		s.Post("/{id}/approve", h.Approve)
	})
}

// ── helpers ──────────────────────────────────────────────────────────────────────────────────

func (h *OffSystemSheetHandler) settings(ctx context.Context, tid uuid.UUID) tenantconfig.OffSystemReceipts {
	c, err := tenantconfig.OffSystemReceiptsSetting.For(ctx, h.client, tid)
	if err != nil {
		h.log.Warn("off-system receipts: using default", zap.Error(err))
	}
	return c
}

// guard checks the tenant enabled the feature and the caller holds one of perms.
func (h *OffSystemSheetHandler) guard(w http.ResponseWriter, r *http.Request, perms ...string) (uuid.UUID, bool) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return uuid.Nil, false
	}
	if !h.settings(r.Context(), tid).Enabled {
		jsonError(w, "off-system receipts are not enabled for this business", http.StatusNotFound)
		return uuid.Nil, false
	}
	if !outletmw.HasServicePermission(r, h.rbac, perms...) {
		jsonError(w, "you do not have permission for this", http.StatusForbidden)
		return uuid.Nil, false
	}
	return tid, true
}

var (
	offSysCapturePerms = []string{"pos.orders.add", "pos.orders.change", "pos.orders.manage"}
	offSysApprovePerms = []string{"pos.orders.manage"}
)

func (h *OffSystemSheetHandler) load(ctx context.Context, tid uuid.UUID, idStr string) (*ent.OffSystemSheet, error) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, err
	}
	return h.client.OffSystemSheet.Query().
		Where(offsystemsheet.ID(id), offsystemsheet.TenantID(tid)).
		WithLines(func(q *ent.OffSystemSheetLineQuery) { q.Order(ent.Asc(offsystemsheetline.FieldCreatedAt)) }).
		Only(ctx)
}

func (h *OffSystemSheetHandler) record(r *http.Request, s *ent.OffSystemSheet, action, entityID, reason string, before, after map[string]any) {
	if h.audit == nil {
		return
	}
	actor, _ := callerID(r)
	oid := s.OutletID
	h.audit.Record(r.Context(), audit.Entry{
		TenantID: s.TenantID, OutletID: &oid, ActorUserID: actor, Action: action,
		EntityType: "off_system_sheet", EntityID: firstNonEmpty(entityID, s.ID.String()),
		Reason: reason, Before: before, After: after,
	})
}

func toCheckLines(lines []*ent.OffSystemSheetLine) []offsystem.Line {
	out := make([]offsystem.Line, 0, len(lines))
	for _, l := range lines {
		out = append(out, offsystem.Line{
			ID: l.ID.String(), ReceiptNumber: l.ReceiptNumber, CustomerName: l.CustomerName,
			CustomerPhone: l.CustomerPhone, Amount: l.Amount, Items: itemsOf(l.Items),
		})
	}
	return out
}

func itemsOf(raw []map[string]any) []offsystem.Item {
	b, _ := json.Marshal(raw)
	var items []offsystem.Item
	_ = json.Unmarshal(b, &items)
	return items
}

func itemsToMaps(items []offsystem.Item) []map[string]any {
	b, _ := json.Marshal(items)
	var out []map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

// postedKeys returns the dedupe keys of receipts already posted from other approved sheets.
func (h *OffSystemSheetHandler) postedKeys(ctx context.Context, tid, exclude uuid.UUID) map[string]bool {
	rows, err := h.client.OffSystemSheetLine.Query().
		Where(offsystemsheetline.TenantID(tid), offsystemsheetline.SheetIDNEQ(exclude),
			offsystemsheetline.PostedOrderIDNotNil()).All(ctx)
	out := map[string]bool{}
	if err != nil {
		return out
	}
	for _, l := range rows {
		out[offsystem.DedupeKey(l.ReceiptNumber, l.Amount, firstNonEmpty(l.CustomerPhone, l.CustomerName))] = true
	}
	return out
}

// refreshFlags recomputes and stores every line's flags; returns the reconciliation.
func (h *OffSystemSheetHandler) refreshFlags(ctx context.Context, s *ent.OffSystemSheet) (offsystem.Reconciliation, map[string][]string) {
	lines := s.Edges.Lines
	flags := offsystem.Flags(toCheckLines(lines), offsystem.Series{Start: s.SeriesStart, End: s.SeriesEnd}, h.postedKeys(ctx, s.TenantID, s.ID))
	for _, l := range lines {
		f := flags[l.ID.String()]
		if f == nil {
			f = []string{}
		}
		if fmt.Sprint(f) != fmt.Sprint(l.Flags) {
			_ = h.client.OffSystemSheetLine.UpdateOneID(l.ID).SetFlags(f).Exec(ctx)
			l.Flags = f
		}
	}
	tol := h.settings(ctx, s.TenantID).Tolerance
	return offsystem.Reconcile(s.SheetTotal, s.BankTotal, toCheckLines(lines), flags, tol), flags
}

func (h *OffSystemSheetHandler) view(r *http.Request, s *ent.OffSystemSheet, withLines bool) map[string]any {
	photos := make([]map[string]any, 0, len(s.Photos))
	for _, p := range s.Photos {
		key, _ := p["key"].(string)
		cp := map[string]any{}
		for k, v := range p {
			if k != "key" {
				cp[k] = v
			}
		}
		if key != "" && h.media != nil {
			cp["url"] = h.media.URL(key)
		}
		photos = append(photos, cp)
	}
	out := map[string]any{
		"id": s.ID, "outlet_id": s.OutletID, "business_date": s.BusinessDate.Format("2006-01-02"),
		"book_number": s.BookNumber, "series_start": s.SeriesStart, "series_end": s.SeriesEnd,
		"sheet_total": s.SheetTotal, "bank_total": s.BankTotal, "currency": s.Currency,
		"status": s.Status, "version": s.Version, "photos": photos, "note": s.Note,
		"reject_reason": s.RejectReason, "created_by": s.CreatedBy, "decided_by": s.DecidedBy,
		"decided_at": s.DecidedAt, "photos_deleted_at": s.PhotosDeletedAt, "created_at": s.CreatedAt,
	}
	if withLines {
		rec, _ := h.refreshFlags(r.Context(), s)
		lines := make([]map[string]any, 0, len(s.Edges.Lines))
		for _, l := range s.Edges.Lines {
			lines = append(lines, map[string]any{
				"id": l.ID, "receipt_number": l.ReceiptNumber, "customer_name": l.CustomerName,
				"customer_phone": l.CustomerPhone, "amount": l.Amount, "payment_method": l.PaymentMethod,
				"payment_reference": l.PaymentReference, "items": l.Items, "flags": l.Flags,
				"posted_order_number": l.PostedOrderNumber, "posted_order_id": l.PostedOrderID,
			})
		}
		out["lines"] = lines
		out["reconciliation"] = rec
	}
	return out
}

// ── input ────────────────────────────────────────────────────────────────────────────────────

type offSysLineInput struct {
	ReceiptNumber    *string           `json:"receipt_number"`
	CustomerName     *string           `json:"customer_name"`
	CustomerPhone    *string           `json:"customer_phone"`
	Amount           *float64          `json:"amount"`
	PaymentMethod    *string           `json:"payment_method"`
	PaymentReference *string           `json:"payment_reference"`
	Items            *[]offsystem.Item `json:"items"`
	Reason           string            `json:"reason"` // why the approver changed it (Fix)
}

type offSysSheetInput struct {
	OutletID     string            `json:"outlet_id"`
	BusinessDate string            `json:"business_date"`
	BookNumber   string            `json:"book_number"`
	SeriesStart  *int              `json:"series_start"`
	SeriesEnd    *int              `json:"series_end"`
	SheetTotal   float64           `json:"sheet_total"`
	BankTotal    *float64          `json:"bank_total"`
	Currency     string            `json:"currency"`
	Note         string            `json:"note"`
	Lines        []offSysLineInput `json:"lines"`
	Submit       bool              `json:"submit"`
}

var allowedOffSysMethods = map[string]bool{"": true, "cash": true, "mpesa": true, "card": true, "bank": true, "cheque": true, "on_account": true}

func (in offSysLineInput) validate() string {
	if in.ReceiptNumber != nil && strings.TrimSpace(*in.ReceiptNumber) == "" {
		return "receipt_number is required"
	}
	if in.PaymentMethod != nil && !allowedOffSysMethods[strings.ToLower(strings.TrimSpace(*in.PaymentMethod))] {
		return "payment_method must be cash, mpesa, card, bank, cheque or on_account"
	}
	if in.Items != nil {
		for _, it := range *in.Items {
			if it.Quantity <= 0 || it.UnitPrice < 0 || (strings.TrimSpace(it.SKU) == "" && strings.TrimSpace(it.Name) == "") {
				return "each item needs a sku or name, a positive quantity and a price"
			}
		}
	}
	return ""
}

func (h *OffSystemSheetHandler) createLine(ctx context.Context, tid, sheetID uuid.UUID, in offSysLineInput) (*ent.OffSystemSheetLine, error) {
	if in.ReceiptNumber == nil {
		return nil, fmt.Errorf("receipt_number is required")
	}
	c := h.client.OffSystemSheetLine.Create().SetTenantID(tid).SetSheetID(sheetID).
		SetReceiptNumber(strings.TrimSpace(*in.ReceiptNumber)).SetFlags([]string{})
	if in.CustomerName != nil {
		c.SetCustomerName(strings.TrimSpace(*in.CustomerName))
	}
	if in.CustomerPhone != nil {
		c.SetCustomerPhone(strings.TrimSpace(*in.CustomerPhone))
	}
	if in.Amount != nil {
		c.SetAmount(*in.Amount)
	}
	if in.PaymentMethod != nil {
		c.SetPaymentMethod(strings.ToLower(strings.TrimSpace(*in.PaymentMethod)))
	}
	if in.PaymentReference != nil {
		c.SetPaymentReference(strings.TrimSpace(*in.PaymentReference))
	}
	if in.Items != nil {
		c.SetItems(itemsToMaps(*in.Items))
		if in.Amount == nil {
			c.SetAmount(offsystem.ItemsTotal(*in.Items))
		}
	} else {
		c.SetItems([]map[string]any{})
	}
	return c.Save(ctx)
}

// ── handlers ─────────────────────────────────────────────────────────────────────────────────

// Create handles POST /{tenant}/pos/off-system-sheets.
func (h *OffSystemSheetHandler) Create(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	var in offSysSheetInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	outletID, err := uuid.Parse(firstNonEmpty(in.OutletID, r.Header.Get("X-Outlet-ID")))
	if err != nil {
		jsonError(w, "outlet_id is required", http.StatusBadRequest)
		return
	}
	day, ok := parseImportDate(in.BusinessDate)
	if !ok || day.After(time.Now()) {
		jsonError(w, "business_date must be a past or current date (YYYY-MM-DD)", http.StatusBadRequest)
		return
	}
	if in.SeriesStart != nil && in.SeriesEnd != nil && *in.SeriesEnd < *in.SeriesStart {
		jsonError(w, "series_end must not be before series_start", http.StatusBadRequest)
		return
	}
	for _, l := range in.Lines {
		if l.ReceiptNumber == nil {
			jsonError(w, "every line needs a receipt_number", http.StatusBadRequest)
			return
		}
		if msg := l.validate(); msg != "" {
			jsonError(w, msg, http.StatusBadRequest)
			return
		}
	}
	userID, _ := callerID(r)
	status := offsystemsheet.StatusDraft
	if in.Submit {
		status = offsystemsheet.StatusSubmitted
	}
	sheet, err := h.client.OffSystemSheet.Create().SetTenantID(tid).SetOutletID(outletID).
		SetBusinessDate(day).SetBookNumber(strings.TrimSpace(in.BookNumber)).
		SetNillableSeriesStart(in.SeriesStart).SetNillableSeriesEnd(in.SeriesEnd).
		SetSheetTotal(in.SheetTotal).SetNillableBankTotal(in.BankTotal).SetCurrency(in.Currency).
		SetNote(in.Note).SetCreatedBy(userID).SetStatus(status).SetPhotos([]map[string]any{}).Save(r.Context())
	if err != nil {
		h.log.Error("off-system sheet create", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	for _, l := range in.Lines {
		if _, err := h.createLine(r.Context(), tid, sheet.ID, l); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s, _ := h.load(r.Context(), tid, sheet.ID.String())
	h.record(r, s, "off_system.sheet_created", "", "", nil, map[string]any{"lines": len(in.Lines), "sheet_total": in.SheetTotal, "status": string(status)})
	respondJSON(w, http.StatusCreated, h.view(r, s, true))
}

// List handles GET /{tenant}/pos/off-system-sheets?status=&outlet_id=.
func (h *OffSystemSheetHandler) List(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	q := h.client.OffSystemSheet.Query().Where(offsystemsheet.TenantID(tid))
	if st := r.URL.Query().Get("status"); st != "" {
		q = q.Where(offsystemsheet.StatusEQ(offsystemsheet.Status(st)))
	}
	if oid, err := uuid.Parse(r.URL.Query().Get("outlet_id")); err == nil {
		q = q.Where(offsystemsheet.OutletID(oid))
	}
	rows, err := q.Order(ent.Desc(offsystemsheet.FieldCreatedAt)).Limit(200).WithLines().All(r.Context())
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, s := range rows {
		v := h.view(r, s, false)
		var total float64
		flagged := 0
		for _, l := range s.Edges.Lines {
			total += l.Amount
			if len(l.Flags) > 0 {
				flagged++
			}
		}
		v["line_count"], v["lines_total"], v["flagged_lines"] = len(s.Edges.Lines), total, flagged
		out = append(out, v)
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": out})
}

// Get handles GET /{tenant}/pos/off-system-sheets/{id}: lines with fresh flags and reconciliation.
func (h *OffSystemSheetHandler) Get(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

// Reconcile handles GET /{tenant}/pos/off-system-sheets/{id}/reconcile.
func (h *OffSystemSheetHandler) Reconcile(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	rec, flags := h.refreshFlags(r.Context(), s)
	respondJSON(w, http.StatusOK, map[string]any{"reconciliation": rec, "flags": flags})
}

func editable(s *ent.OffSystemSheet) bool {
	return s.Status != offsystemsheet.StatusApproved && s.Status != offsystemsheet.StatusRejected
}

// UploadPhoto handles POST /{tenant}/pos/off-system-sheets/{id}/photos (multipart "file"). Each
// upload is a new version; earlier versions are kept until the sheet is approved.
func (h *OffSystemSheetHandler) UploadPhoto(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if !editable(s) {
		jsonError(w, "this sheet is closed", http.StatusConflict)
		return
	}
	key, ok := storeTenantMedia(w, r, h.log, h.media, mediaTypeOffSystemReceipts, s.ID.String())
	if !ok {
		return
	}
	userID, _ := callerID(r)
	version := s.Version + 1
	photos := append(append([]map[string]any{}, s.Photos...), map[string]any{
		"version": version, "key": key, "uploaded_by": userID.String(),
		"uploaded_at": time.Now().UTC().Format(time.RFC3339),
	})
	upd := s.Update().SetPhotos(photos).SetVersion(version)
	if s.Status == offsystemsheet.StatusReturned {
		upd.SetStatus(offsystemsheet.StatusSubmitted) // the new version answers the request
	}
	if _, err := upd.Save(r.Context()); err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.record(r, s, "off_system.photo_uploaded", "", "", map[string]any{"version": s.Version}, map[string]any{"version": version})
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

// UpdateSheet handles PATCH /{tenant}/pos/off-system-sheets/{id}: header fields (totals, book,
// series, business date), audited before and after.
func (h *OffSystemSheetHandler) UpdateSheet(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if !editable(s) {
		jsonError(w, "this sheet is closed", http.StatusConflict)
		return
	}
	var in struct {
		BusinessDate *string  `json:"business_date"`
		BookNumber   *string  `json:"book_number"`
		SeriesStart  *int     `json:"series_start"`
		SeriesEnd    *int     `json:"series_end"`
		SheetTotal   *float64 `json:"sheet_total"`
		BankTotal    *float64 `json:"bank_total"`
		Note         *string  `json:"note"`
		Reason       string   `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	before := map[string]any{"business_date": s.BusinessDate.Format("2006-01-02"), "book_number": s.BookNumber,
		"series_start": s.SeriesStart, "series_end": s.SeriesEnd, "sheet_total": s.SheetTotal, "bank_total": s.BankTotal, "note": s.Note}
	upd := s.Update()
	after := map[string]any{}
	if in.BusinessDate != nil {
		day, ok := parseImportDate(*in.BusinessDate)
		if !ok || day.After(time.Now()) {
			jsonError(w, "business_date must be a past or current date", http.StatusBadRequest)
			return
		}
		upd.SetBusinessDate(day)
		after["business_date"] = *in.BusinessDate
	}
	if in.BookNumber != nil {
		upd.SetBookNumber(strings.TrimSpace(*in.BookNumber))
		after["book_number"] = *in.BookNumber
	}
	if in.SeriesStart != nil {
		upd.SetSeriesStart(*in.SeriesStart)
		after["series_start"] = *in.SeriesStart
	}
	if in.SeriesEnd != nil {
		upd.SetSeriesEnd(*in.SeriesEnd)
		after["series_end"] = *in.SeriesEnd
	}
	if in.SheetTotal != nil {
		upd.SetSheetTotal(*in.SheetTotal)
		after["sheet_total"] = *in.SheetTotal
	}
	if in.BankTotal != nil {
		upd.SetBankTotal(*in.BankTotal)
		after["bank_total"] = *in.BankTotal
	}
	if in.Note != nil {
		upd.SetNote(*in.Note)
		after["note"] = *in.Note
	}
	if _, err := upd.Save(r.Context()); err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.record(r, s, "off_system.sheet_fixed", "", in.Reason, before, after)
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

// AddLine handles POST /{tenant}/pos/off-system-sheets/{id}/lines.
func (h *OffSystemSheetHandler) AddLine(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if !editable(s) {
		jsonError(w, "this sheet is closed", http.StatusConflict)
		return
	}
	var in offSysLineInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ReceiptNumber == nil {
		jsonError(w, "receipt_number is required", http.StatusBadRequest)
		return
	}
	if msg := in.validate(); msg != "" {
		jsonError(w, msg, http.StatusBadRequest)
		return
	}
	l, err := h.createLine(r.Context(), tid, s.ID, in)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.record(r, s, "off_system.line_added", l.ID.String(), in.Reason, nil, lineSnapshot(l))
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

func lineSnapshot(l *ent.OffSystemSheetLine) map[string]any {
	return map[string]any{
		"receipt_number": l.ReceiptNumber, "customer_name": l.CustomerName, "customer_phone": l.CustomerPhone,
		"amount": l.Amount, "payment_method": l.PaymentMethod, "payment_reference": l.PaymentReference,
		"items": l.Items, "flags": l.Flags,
	}
}

// FixLine handles PATCH /{tenant}/pos/off-system-sheets/{id}/lines/{lineID}: any field of a line,
// written to the audit log with before and after.
func (h *OffSystemSheetHandler) FixLine(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if !editable(s) {
		jsonError(w, "this sheet is closed", http.StatusConflict)
		return
	}
	lineID, err := uuid.Parse(chi.URLParam(r, "lineID"))
	if err != nil {
		jsonError(w, "invalid line id", http.StatusBadRequest)
		return
	}
	l, err := h.client.OffSystemSheetLine.Query().
		Where(offsystemsheetline.ID(lineID), offsystemsheetline.SheetID(s.ID)).Only(r.Context())
	if err != nil {
		jsonError(w, "line not found", http.StatusNotFound)
		return
	}
	var in offSysLineInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if msg := in.validate(); msg != "" {
		jsonError(w, msg, http.StatusBadRequest)
		return
	}
	before := lineSnapshot(l)
	upd := l.Update()
	if in.ReceiptNumber != nil {
		upd.SetReceiptNumber(strings.TrimSpace(*in.ReceiptNumber))
	}
	if in.CustomerName != nil {
		upd.SetCustomerName(strings.TrimSpace(*in.CustomerName))
	}
	if in.CustomerPhone != nil {
		upd.SetCustomerPhone(strings.TrimSpace(*in.CustomerPhone))
	}
	if in.Amount != nil {
		upd.SetAmount(*in.Amount)
	}
	if in.PaymentMethod != nil {
		upd.SetPaymentMethod(strings.ToLower(strings.TrimSpace(*in.PaymentMethod)))
	}
	if in.PaymentReference != nil {
		upd.SetPaymentReference(strings.TrimSpace(*in.PaymentReference))
	}
	if in.Items != nil {
		upd.SetItems(itemsToMaps(*in.Items))
	}
	updated, err := upd.Save(r.Context())
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.record(r, s, "off_system.line_fixed", l.ID.String(), in.Reason, before, lineSnapshot(updated))
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

// DeleteLine handles DELETE /{tenant}/pos/off-system-sheets/{id}/lines/{lineID}?reason=.
func (h *OffSystemSheetHandler) DeleteLine(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysCapturePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if !editable(s) {
		jsonError(w, "this sheet is closed", http.StatusConflict)
		return
	}
	lineID, _ := uuid.Parse(chi.URLParam(r, "lineID"))
	l, err := h.client.OffSystemSheetLine.Query().
		Where(offsystemsheetline.ID(lineID), offsystemsheetline.SheetID(s.ID)).Only(r.Context())
	if err != nil {
		jsonError(w, "line not found", http.StatusNotFound)
		return
	}
	if err := h.client.OffSystemSheetLine.DeleteOne(l).Exec(r.Context()); err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.record(r, s, "off_system.line_removed", l.ID.String(), r.URL.Query().Get("reason"), lineSnapshot(l), nil)
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

func (h *OffSystemSheetHandler) transition(w http.ResponseWriter, r *http.Request, perms []string, from []offsystemsheet.Status,
	to offsystemsheet.Status, action string, needReason bool) {
	tid, ok := h.guard(w, r, perms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	in.Reason = strings.TrimSpace(in.Reason)
	if needReason && in.Reason == "" {
		jsonError(w, "a reason is required", http.StatusBadRequest)
		return
	}
	allowed := false
	for _, f := range from {
		if s.Status == f {
			allowed = true
		}
	}
	if !allowed {
		jsonError(w, fmt.Sprintf("a %s sheet cannot do that", s.Status), http.StatusConflict)
		return
	}
	if to == offsystemsheet.StatusSubmitted && h.settings(r.Context(), tid).RequirePhoto && s.Version == 0 {
		jsonError(w, "upload a photo of the sheet before submitting it", http.StatusUnprocessableEntity)
		return
	}
	upd := s.Update().SetStatus(to)
	if needReason {
		upd.SetRejectReason(in.Reason)
	}
	if to == offsystemsheet.StatusRejected {
		userID, _ := callerID(r)
		upd.SetDecidedBy(userID).SetDecidedAt(time.Now())
	}
	if _, err := upd.Save(r.Context()); err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.record(r, s, action, "", in.Reason, map[string]any{"status": string(s.Status)}, map[string]any{"status": string(to)})
	s, _ = h.load(r.Context(), tid, s.ID.String())
	respondJSON(w, http.StatusOK, h.view(r, s, true))
}

// Submit handles POST /{tenant}/pos/off-system-sheets/{id}/submit: into the approval queue.
func (h *OffSystemSheetHandler) Submit(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, offSysCapturePerms, []offsystemsheet.Status{offsystemsheet.StatusDraft, offsystemsheet.StatusReturned},
		offsystemsheet.StatusSubmitted, "off_system.sheet_submitted", false)
}

// RequestVersion handles POST /{tenant}/pos/off-system-sheets/{id}/request-version: the approver
// asks for a new photo or corrections; earlier versions are kept.
func (h *OffSystemSheetHandler) RequestVersion(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, offSysApprovePerms, []offsystemsheet.Status{offsystemsheet.StatusSubmitted},
		offsystemsheet.StatusReturned, "off_system.version_requested", true)
}

// Reject handles POST /{tenant}/pos/off-system-sheets/{id}/reject with a reason.
func (h *OffSystemSheetHandler) Reject(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, offSysApprovePerms, []offsystemsheet.Status{offsystemsheet.StatusSubmitted, offsystemsheet.StatusReturned, offsystemsheet.StatusDraft},
		offsystemsheet.StatusRejected, "off_system.sheet_rejected", true)
}

// Approve handles POST /{tenant}/pos/off-system-sheets/{id}/approve. Each line is posted as a sale
// on the sheet's business date through the sales import path (idempotent on book and receipt
// number), then every photo version is hard deleted from object storage. Lines and the audit log
// stay. Refused while a line carries a blocking flag or the sheet total does not match its lines.
func (h *OffSystemSheetHandler) Approve(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.guard(w, r, offSysApprovePerms...)
	if !ok {
		return
	}
	s, err := h.load(r.Context(), tid, chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "sheet not found", http.StatusNotFound)
		return
	}
	if s.Status != offsystemsheet.StatusSubmitted {
		jsonError(w, fmt.Sprintf("a %s sheet cannot be approved", s.Status), http.StatusConflict)
		return
	}
	userID, _ := callerID(r)
	if userID == s.CreatedBy && !outletmw.HasServicePermission(r, h.rbac, "pos.orders.void_self") {
		jsonError(w, "someone other than the person who captured the sheet must approve it", http.StatusForbidden)
		return
	}
	rec, flags := h.refreshFlags(r.Context(), s)
	if !rec.ReadyToApprove {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "fix the flagged lines and the sheet total before approving", "reconciliation": rec, "flags": flags,
		})
		return
	}
	// Claim the sheet first so two approvers cannot post it twice.
	n, err := h.client.OffSystemSheet.Update().
		Where(offsystemsheet.ID(s.ID), offsystemsheet.StatusEQ(offsystemsheet.StatusSubmitted)).
		SetStatus(offsystemsheet.StatusApproved).SetDecidedBy(userID).SetDecidedAt(time.Now()).Save(r.Context())
	if err != nil || n == 0 {
		jsonError(w, "this sheet was decided by someone else", http.StatusConflict)
		return
	}

	tenderByType := map[string]uuid.UUID{}
	if tenders, terr := h.client.Tender.Query().Where(tender.TenantID(tid), tender.IsActive(true)).All(r.Context()); terr == nil {
		for _, t := range tenders {
			tenderByType[strings.ToLower(t.Type)] = t.ID
		}
	}
	tenantSlug := ""
	if t, terr := h.client.Tenant.Get(r.Context(), tid); terr == nil {
		tenantSlug = t.Slug
	}
	book := firstNonEmpty(s.BookNumber, s.ID.String()[:8])
	results := make([]importSaleRowResult, 0, len(s.Edges.Lines))
	failed := 0
	for _, l := range s.Edges.Lines {
		row := importSaleRow{
			ExternalRef: book + "-" + l.ReceiptNumber, Date: s.BusinessDate.Format("2006-01-02"),
			CustomerName: l.CustomerName, CustomerPhone: l.CustomerPhone, PaymentMethod: l.PaymentMethod,
			Note: "Off-system receipt " + l.ReceiptNumber,
		}
		items := itemsOf(l.Items)
		if len(items) == 0 {
			items = []offsystem.Item{{SKU: "OFF-SYSTEM", Name: "Off-system sale", Quantity: 1, UnitPrice: l.Amount}}
		}
		for _, it := range items {
			row.Lines = append(row.Lines, importSaleLine{SKU: firstNonEmpty(it.SKU, it.Name), Name: it.Name, Quantity: it.Quantity, UnitPrice: it.UnitPrice})
		}
		extra := map[string]any{"off_system_sheet_id": s.ID.String(), "off_system_receipt": l.ReceiptNumber, "book_number": s.BookNumber}
		if l.PaymentMethod == "on_account" {
			extra["on_account"] = true
		}
		if l.PaymentReference != "" {
			extra["payment_reference"] = l.PaymentReference
		}
		rr, order := h.orders.importRowWith(r.Context(), tid, tenantSlug, s.OutletID, userID, tenderByType, row, importRowOptions{
			ClientRefPrefix: "offsys:", Source: "off_system", ExtraMeta: extra, Finalize: h.finalize,
		})
		if order != nil {
			_ = h.client.OffSystemSheetLine.UpdateOneID(l.ID).SetPostedOrderID(order.ID).SetPostedOrderNumber(order.OrderNumber).Exec(r.Context())
		}
		if rr.Status == "failed" {
			failed++
		}
		results = append(results, rr)
	}
	if failed > 0 {
		// Leave the sheet open and the photos in place so the failed lines can be fixed and the
		// approval retried; posted lines are skipped on retry (same client reference).
		_ = s.Update().SetStatus(offsystemsheet.StatusSubmitted).ClearDecidedAt().ClearDecidedBy().Exec(r.Context())
		h.record(r, s, "off_system.approval_failed", "", "", nil, map[string]any{"results": results})
		respondJSON(w, http.StatusBadGateway, map[string]any{"error": "some lines could not be posted", "results": results})
		return
	}

	// Hard delete every photo version now that the lines are posted.
	deleted := 0
	for _, p := range s.Photos {
		if key, _ := p["key"].(string); key != "" && h.media != nil {
			if derr := h.media.Delete(context.WithoutCancel(r.Context()), key); derr != nil {
				h.log.Warn("off-system photo delete failed", zap.String("key", key), zap.Error(derr))
				continue
			}
			deleted++
		}
	}
	if deleted == len(s.Photos) {
		_ = h.client.OffSystemSheet.UpdateOneID(s.ID).SetPhotos([]map[string]any{}).SetPhotosDeletedAt(time.Now()).Exec(r.Context())
	}
	h.record(r, s, "off_system.sheet_approved", "", "",
		map[string]any{"status": "submitted", "photos": len(s.Photos)},
		map[string]any{"status": "approved", "posted": len(results), "photos_deleted": deleted})
	s, _ = h.load(r.Context(), tid, s.ID.String())
	out := h.view(r, s, true)
	out["results"] = results
	respondJSON(w, http.StatusOK, out)
}

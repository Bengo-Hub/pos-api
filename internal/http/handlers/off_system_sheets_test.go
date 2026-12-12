package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/objectstore"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/migrate"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

type offSysEnv struct {
	t      *testing.T
	client *ent.Client
	router http.Handler
	tid    uuid.UUID
	root   string
	actor  uuid.UUID
	posted int
}

// openSQLiteMultiConnClient is openSQLiteTestClient with a small connection pool. Approval posts
// through orders.CreateOrder, which reads catalog overrides outside its transaction; with the
// shared helper's single connection that read waits forever on the open transaction.
func openSQLiteMultiConnClient(t *testing.T, namePrefix string) *ent.Client {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), namePrefix+".sqlite") + "?_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite test db: %v", err)
	}
	db.SetMaxOpenConns(4)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })
	tables, err := schema.CopyTables(migrate.Tables)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate.Create(context.Background(), client.Schema, tables); err != nil {
		t.Fatalf("migrate sqlite test db: %v", err)
	}
	return client
}

func newOffSysEnv(t *testing.T) *offSysEnv {
	t.Helper()
	RegisterMediaTypes()
	client := openSQLiteMultiConnClient(t, "offsys")
	root := t.TempDir()
	store, err := objectstore.New("pos", objectstore.Config{LocalRoot: root, LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	env := &offSysEnv{t: t, client: client, tid: uuid.New(), root: root, actor: uuid.New()}
	if err := tenantconfig.Customise(context.Background(), client, env.tid, tenantconfig.KeyOffSystemReceipts,
		json.RawMessage(`{"enabled":true,"require_photo":true,"tolerance":1}`)); err != nil {
		t.Fatal(err)
	}
	orderSvc := orders.NewService(client, orders.Config{DefaultCurrency: "KES"}, zap.NewNop())
	oh := NewPOSOrderHandler(zap.NewNop(), client, orderSvc, nil)
	h := NewOffSystemSheetHandler(zap.NewNop(), client, oh, store, nil, nil, func(ctx context.Context, o *ent.POSOrder) { env.posted++ })
	r := chi.NewRouter()
	r.Route("/pos", func(pos chi.Router) { h.RegisterRoutes(pos) })
	env.router = r
	return env
}

func (e *offSysEnv) do(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	ctx := httpware.WithTenantID(req.Context(), e.tid.String())
	c := &authclient.Claims{IsPlatformOwner: true, TenantID: e.tid.String()}
	c.Subject = e.actor.String()
	ctx = authclient.ContextWithClaims(ctx, c)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *offSysEnv) json(method, path string, v any) (*httptest.ResponseRecorder, map[string]any) {
	b, _ := json.Marshal(v)
	rec := e.do(method, path, b, "application/json")
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func pngBytes() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (e *offSysEnv) upload(id string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "sheet.png")
	_, _ = fw.Write(pngBytes())
	_ = mw.Close()
	return e.do(http.MethodPost, "/pos/off-system-sheets/"+id+"/photos", body.Bytes(), mw.FormDataContentType())
}

func countFiles(root string) int {
	n := 0
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, _ error) error {
		if info != nil && !info.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// C11 end to end: capture, two photo versions, fix a flagged line (audited), reconcile, approve
// posts the sales on the business date and hard deletes every photo version; a second sheet with
// the same receipt is flagged as a duplicate and cannot be approved.
func TestOffSystemSheet_CaptureFixApprove(t *testing.T) {
	e := newOffSysEnv(t)
	outlet := uuid.New()
	day := time.Now().AddDate(0, 0, -2).Format("2006-01-02")
	rec, sheet := e.json(http.MethodPost, "/pos/off-system-sheets", map[string]any{
		"outlet_id": outlet.String(), "business_date": day, "book_number": "B7",
		"series_start": 100, "series_end": 150, "sheet_total": 700,
		"lines": []map[string]any{
			{"receipt_number": "101", "customer_name": "Ann", "amount": 500, "payment_method": "cash",
				"items": []map[string]any{{"sku": "CEM", "name": "Cement", "quantity": 1, "unit_price": 500}}},
			{"receipt_number": "199", "customer_name": "Ben", "amount": 200, "payment_method": "mpesa", "payment_reference": "QX1",
				"items": []map[string]any{{"sku": "NAIL", "name": "Nails", "quantity": 2, "unit_price": 100}}},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	id := sheet["id"].(string)

	// Submitting without a photo is refused.
	if rec, _ := e.json(http.MethodPost, "/pos/off-system-sheets/"+id+"/submit", map[string]any{}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("submit without photo: %d", rec.Code)
	}
	if rec := e.upload(id); rec.Code != 200 {
		t.Fatalf("upload v1: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.upload(id); rec.Code != 200 {
		t.Fatalf("upload v2: %d %s", rec.Code, rec.Body.String())
	}
	if countFiles(e.root) != 2 {
		t.Fatalf("both versions are kept until approval, got %d files", countFiles(e.root))
	}
	if rec, _ := e.json(http.MethodPost, "/pos/off-system-sheets/"+id+"/submit", map[string]any{}); rec.Code != 200 {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}

	// 199 is outside the book's series: approval is refused until it is fixed.
	rec, out := e.json(http.MethodPost, "/pos/off-system-sheets/"+id+"/approve", map[string]any{})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("approve with flag: want 422, got %d %s", rec.Code, rec.Body.String())
	}
	_ = out
	_, got := e.json(http.MethodGet, "/pos/off-system-sheets/"+id, nil)
	var badLine string
	for _, l := range got["lines"].([]any) {
		lm := l.(map[string]any)
		if lm["receipt_number"] == "199" {
			badLine = lm["id"].(string)
			if len(lm["flags"].([]any)) == 0 {
				t.Fatal("199 should be flagged out_of_series")
			}
		}
	}
	if rec, _ := e.json(http.MethodPatch, "/pos/off-system-sheets/"+id+"/lines/"+badLine,
		map[string]any{"receipt_number": "102", "reason": "misread the number"}); rec.Code != 200 {
		t.Fatalf("fix: %d %s", rec.Code, rec.Body.String())
	}

	rec, out = e.json(http.MethodPost, "/pos/off-system-sheets/"+id+"/approve", map[string]any{})
	if rec.Code != 200 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	if out["status"] != "approved" || e.posted != 2 {
		t.Fatalf("status %v posted %d", out["status"], e.posted)
	}
	if countFiles(e.root) != 0 {
		t.Fatalf("photos must be hard deleted on approval, %d left", countFiles(e.root))
	}
	orders, _ := e.client.POSOrder.Query().Where(posorder.TenantID(e.tid)).All(context.Background())
	if len(orders) != 2 {
		t.Fatalf("want 2 posted sales, got %d", len(orders))
	}
	for _, o := range orders {
		if o.BusinessDate == nil || o.BusinessDate.Format("2006-01-02") != day {
			t.Fatalf("sale %s not on the business date: %v", o.OrderNumber, o.BusinessDate)
		}
	}

	// The same receipt on another sheet is a duplicate.
	_, sheet2 := e.json(http.MethodPost, "/pos/off-system-sheets", map[string]any{
		"outlet_id": outlet.String(), "business_date": day, "book_number": "B8", "sheet_total": 500,
		"lines": []map[string]any{{"receipt_number": "101", "customer_name": "Ann", "amount": 500,
			"items": []map[string]any{{"sku": "CEM", "quantity": 1, "unit_price": 500}}}},
	})
	_, rec2 := e.json(http.MethodGet, "/pos/off-system-sheets/"+sheet2["id"].(string)+"/reconcile", nil)
	if rec2["reconciliation"].(map[string]any)["blocking_flags"].(float64) != 1 {
		t.Fatalf("duplicate not flagged: %v", rec2)
	}
}

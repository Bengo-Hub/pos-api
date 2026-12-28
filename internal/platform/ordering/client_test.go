package ordering

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestChangeItems(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/demo/s2s/orders/o1/items/change" || r.Header.Get("Idempotency-Key") != "k1" || r.Header.Get("X-API-Key") != "svc" {
			t.Errorf("request = %s, headers %v", r.URL.Path, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"change":{"revision":1},"grand_total":700,"amount_due":50,"outlet":{"order_id":"o1"}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "svc", time.Second, zap.NewNop())
	res, err := c.ChangeItems(context.Background(), "demo", "o1", "k1", ItemsChange{
		Remove: []ItemRemoval{{LineID: "l1", Quantity: 1}}, Add: []ItemAddition{{SKU: "PASTA", Quantity: 1}}, Reason: "called",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.GrandTotal != 700 || res.AmountDue != 50 || len(res.Outlet) == 0 {
		t.Errorf("result = %+v", res)
	}
	add, _ := got["add"].([]any)
	if len(add) != 1 || add[0].(map[string]any)["inventorySku"] != "PASTA" {
		t.Errorf("body = %v", got)
	}
	if _, sent := got["expected_total"]; sent {
		t.Error("no expected total was given")
	}
}

// Staff see ordering's own words when it refuses a change.
func TestRefusalCarriesOrderingsMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"Conflict","message":"the price changed"}`))
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "svc", time.Second, zap.NewNop()).Balance(context.Background(), "demo", "o1")
	var refused *Error
	if !errors.As(err, &refused) || refused.Status != http.StatusConflict || refused.Message != "the price changed" {
		t.Errorf("err = %v", err)
	}
	var none *Client
	if _, err := none.Balance(context.Background(), "demo", "o1"); err == nil {
		t.Error("an unset client must fail, not panic")
	}
}

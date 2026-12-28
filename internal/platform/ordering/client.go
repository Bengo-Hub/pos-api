// Package ordering provides a thin S2S client for the ordering-backend.
//
// ordering-backend OWNS customer orders, delivery tracking, and the rider-assignment
// flow (see feedback_service_data_ownership). pos-api never mutates an ordering order
// directly nor calls logistics /tasks assign: it DELEGATES to ordering's /s2s/orders routes,
// which accept the service key (the /admin/orders routes need a signed-in user and refused
// these calls with 401).
//
// All calls use the shared INTERNAL_SERVICE_KEY via the X-API-Key header
// (see feedback_s2s_service_key — single shared key, never per-service variants).
package ordering

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"
)

// maxResponseBytes bounds what is read of an answer; the largest is an order with all its lines.
const maxResponseBytes = 2 << 20

// Client is a thin S2S client for ordering-backend admin operations.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	log        *zap.Logger
}

// NewClient creates a new ordering-backend S2S client.
// baseURL is ORDERING_SERVICE_URL; apiKey is the shared INTERNAL_SERVICE_KEY.
func NewClient(baseURL, apiKey string, timeout time.Duration, log *zap.Logger) *Client {
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	return &Client{
		baseURL:    baseURL,
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: timeout},
		log:        log.Named("ordering-client"),
	}
}

// Enabled reports whether the client was configured with a base URL.
func (c *Client) Enabled() bool { return c != nil && c.baseURL != "" }

// Error is an answer in which ordering refused a request.
type Error struct {
	Status  int
	Message string // ordering's own words, fit to show staff on a 4xx
	body    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("ordering: upstream error %d: %s", e.Status, e.body)
}

// call sends one request to an action of an online order and decodes the answer into out (nil to
// ignore it). key is the Idempotency-Key, "" for none.
func (c *Client) call(ctx context.Context, method, tenantSlug, externalOrderID, action, key string, in, out any) error {
	if !c.Enabled() {
		return fmt.Errorf("ordering: client not configured (ORDERING_SERVICE_URL unset)")
	}
	var body io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("ordering: marshal %s body: %w", action, err)
		}
		body = bytes.NewReader(payload)
	}
	endpoint := fmt.Sprintf("%s/api/v1/%s/s2s/orders/%s/%s",
		c.baseURL, url.PathEscape(tenantSlug), url.PathEscape(externalOrderID), action)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fmt.Errorf("ordering: build %s request: %w", action, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("ordering: %s request failed: %w", action, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 400 {
		c.log.Warn("ordering refused a request", zap.String("action", action),
			zap.Int("status", resp.StatusCode), zap.String("external_order_id", externalOrderID))
		return &Error{Status: resp.StatusCode, Message: errorMessage(raw), body: string(raw)}
	}
	if err != nil {
		return fmt.Errorf("ordering: read %s answer: %w", action, err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ordering: decode %s answer: %w", action, err)
	}
	return nil
}

// errorMessage reads the message of an ordering error answer: {"error":"Conflict","message":"..."}.
func errorMessage(raw []byte) string {
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	return body.Message
}

// AssignRider delegates rider assignment for a delivery order. ordering-backend owns the order and
// the downstream logistics task creation; pos-api must NOT call logistics /tasks assign directly.
func (c *Client) AssignRider(ctx context.Context, tenantSlug, externalOrderID, riderID string) error {
	return c.call(ctx, http.MethodPut, tenantSlug, externalOrderID, "rider", "", map[string]string{"rider_id": riderID}, nil)
}

// CancelOrder asks ordering-backend (the owner of online orders) to cancel an online order the
// outlet cannot fulfil. ordering releases the stock hold, refunds a prepaid order, notifies the
// customer and publishes ordering.order.cancelled, which voids the POS record and KDS tickets.
func (c *Client) CancelOrder(ctx context.Context, tenantSlug, externalOrderID, reason string) error {
	return c.call(ctx, http.MethodPost, tenantSlug, externalOrderID, "cancel", "", map[string]string{"reason": reason}, nil)
}

// UpdateOrderStatus moves an online order to status in ordering-backend (e.g. "confirmed" when the
// outlet accepts it from the POS queue).
func (c *Client) UpdateOrderStatus(ctx context.Context, tenantSlug, externalOrderID, status string) error {
	return c.call(ctx, http.MethodPut, tenantSlug, externalOrderID, "status", "", map[string]string{"status": status}, nil)
}

// VerifyManualPayment tells ordering-backend the outlet matched the customer's M-Pesa code (paid
// to the business's own Till/Paybill) against its M-Pesa statement. ordering marks the order paid
// and records the payment in treasury under that code.
func (c *Client) VerifyManualPayment(ctx context.Context, tenantSlug, externalOrderID, reference string) error {
	return c.call(ctx, http.MethodPost, tenantSlug, externalOrderID, "payment/verify", "", map[string]string{"reference": reference}, nil)
}

// ItemRemoval takes units off a line. LineID is ordering's id of the line; SKU is for orders the
// outlet received before lines carried it.
type ItemRemoval struct {
	LineID   string `json:"line_id,omitempty"`
	SKU      string `json:"sku,omitempty"`
	Quantity int    `json:"quantity"`
}

// ItemAddition is an item to put on the order. ordering prices it from the catalog.
type ItemAddition struct {
	SKU       string          `json:"inventorySku"`
	Name      string          `json:"name,omitempty"`
	Quantity  int             `json:"quantity"`
	Modifiers json.RawMessage `json:"modifiers,omitempty"`
	Metadata  map[string]any  `json:"metadata,omitempty"`
}

// ItemsChange is a request to change the items of a placed order.
type ItemsChange struct {
	Remove []ItemRemoval  `json:"remove,omitempty"`
	Add    []ItemAddition `json:"add,omitempty"`
	// Settlement is how the customer gets the difference back when a paid order gets cheaper:
	// "refund" or "store_credit".
	Settlement string `json:"settlement,omitempty"`
	Reason     string `json:"reason,omitempty"`
	ActorName  string `json:"actor_name,omitempty"`
	// ExpectedTotal is the total staff saw in the preview; ordering refuses a different one.
	ExpectedTotal *float64 `json:"expected_total,omitempty"`
	Preview       bool     `json:"preview,omitempty"`
}

// ItemsChangeResult is the change as ordering made it, or with Preview as it would make it.
type ItemsChangeResult struct {
	Preview    bool            `json:"preview"`
	Change     json.RawMessage `json:"change"`
	GrandTotal float64         `json:"grand_total"`
	AmountDue  float64         `json:"amount_due"`
	// Outlet is the changed order as ordering.order.items_changed carries it.
	Outlet json.RawMessage `json:"outlet,omitempty"`
}

// ChangeItems swaps items on a placed order. ordering reprices it, moves the stock hold and settles
// the difference (refund, store credit or a balance to collect). Repeating a key finishes the first
// change instead of making another.
func (c *Client) ChangeItems(ctx context.Context, tenantSlug, externalOrderID, key string, change ItemsChange) (*ItemsChangeResult, error) {
	var out ItemsChangeResult
	if err := c.call(ctx, http.MethodPost, tenantSlug, externalOrderID, "items/change", key, change, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// OrderBalance is how an order stands and what the customer still pays for it, as ordering knows it
// now.
type OrderBalance struct {
	Status        string  `json:"status"`
	PaymentStatus string  `json:"payment_status"`
	GrandTotal    float64 `json:"grand_total"`
	AmountDue     float64 `json:"amount_due"`
}

// Ended reports whether the order is over, so the outlet has nothing left to do for it.
func (b OrderBalance) Ended() bool {
	switch b.Status {
	case "cancelled", "refunded", "payment_timeout", "delivered", "completed":
		return true
	}
	return false
}

// Balance returns what is still to collect before the order is handed over.
func (c *Client) Balance(ctx context.Context, tenantSlug, externalOrderID string) (*OrderBalance, error) {
	var out OrderBalance
	if err := c.call(ctx, http.MethodGet, tenantSlug, externalOrderID, "balance", "", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

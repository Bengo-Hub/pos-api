// Package cashcontrol is pos-api's side of treasury's cash control (C10): at close of day the till
// asks treasury for the outlet's deposit instruction (how much goes to which account, the shortfall
// carried forward and what is left for purchases) and offers treasury's variance reason codes (C6)
// where a close asks for a reason.
//
// Treasury owns the rules, the instruction and the feature switch. pos-api only asks and shows:
// with the feature off, treasury down or slow, a close goes ahead exactly as before, with no
// instruction.
package cashcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Client calls treasury's S2S cash control routes with bounded retries.
type Client struct {
	sc      *serviceclient.Client
	apiKey  string
	timeout time.Duration
	log     *zap.Logger
}

// NewClient builds the client. timeout bounds one close's whole wait, retries included.
func NewClient(baseURL, apiKey string, timeout time.Duration, log *zap.Logger) *Client {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	if log == nil {
		log = zap.NewNop()
	}
	cfg := serviceclient.DefaultConfig(strings.TrimRight(baseURL, "/"), "treasury-api", log)
	cfg.Timeout = timeout
	cfg.InitialInterval = 100 * time.Millisecond
	cfg.MaxInterval = timeout / 2
	cfg.MaxElapsedTime = timeout
	return &Client{sc: serviceclient.New(cfg), apiKey: apiKey, timeout: timeout, log: log}
}

// Amount reads treasury's decimal money, sent as a string or a number.
type Amount float64

func (a *Amount) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*a = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("cashcontrol: amount %q: %w", s, err)
	}
	*a = Amount(f)
	return nil
}

// Line is one destination of the day's deposit.
type Line struct {
	Label                string  `json:"label"`
	Kind                 string  `json:"kind"`
	DestinationAccountID *string `json:"destination_account_id,omitempty"`
	Required             Amount  `json:"required"`
	Instructed           Amount  `json:"instructed"`
	CarriedIn            Amount  `json:"carried_in"`
	Deposited            Amount  `json:"deposited"`
	CarryForward         bool    `json:"carry_forward"`
}

// Shortfall is what the day's takings could not cover on this line.
func (l Line) Shortfall() float64 {
	if d := float64(l.Required) - float64(l.Instructed); d > 0 {
		return d
	}
	return 0
}

// Instruction is the outlet's deposit instruction for a business day.
type Instruction struct {
	OutletID              string `json:"outlet_id"`
	BusinessDate          string `json:"business_date"`
	Enabled               bool   `json:"enabled"`
	Takings               Amount `json:"takings"`
	DepositTotal          Amount `json:"deposit_total"`
	Deposited             Amount `json:"deposited"`
	ShortfallTotal        Amount `json:"shortfall_total"`
	AvailableForPurchases Amount `json:"available_for_purchases"`
	Lines                 []Line `json:"instructions"`
}

// Summary is the instruction as stored on the close (metadata) and returned to the till.
func (i *Instruction) Summary() map[string]any {
	lines := make([]map[string]any, 0, len(i.Lines))
	for _, l := range i.Lines {
		m := map[string]any{
			"label": l.Label, "kind": l.Kind, "required": float64(l.Required), "instructed": float64(l.Instructed),
			"carried_in": float64(l.CarriedIn), "shortfall": l.Shortfall(), "carry_forward": l.CarryForward,
		}
		if l.DestinationAccountID != nil {
			m["destination_account_id"] = *l.DestinationAccountID
		}
		lines = append(lines, m)
	}
	return map[string]any{
		"business_date":           i.BusinessDate,
		"takings":                 float64(i.Takings),
		"deposit_total":           float64(i.DepositTotal),
		"shortfall_total":         float64(i.ShortfallTotal),
		"available_for_purchases": float64(i.AvailableForPurchases),
		"lines":                   lines,
	}
}

func (c *Client) headers(key string) map[string]string {
	h := map[string]string{"X-API-Key": c.apiKey}
	if key != "" {
		// The instruction is rebuilt from scratch on every call, so a retry is safe.
		h["Idempotency-Key"] = key
	}
	return h
}

// Instruction asks treasury to build (or rebuild) the outlet's instruction for the day. Takings
// are left to treasury, which reads them from the outlet's cash accounts.
func (c *Client) Instruction(ctx context.Context, tenant string, outletID uuid.UUID, businessDate string) (*Instruction, error) {
	path := fmt.Sprintf("/api/v1/s2s/%s/cash-control/allocation/instruction", url.PathEscape(tenant))
	body := map[string]any{"outlet_id": outletID.String(), "business_date": businessDate}
	resp, err := c.sc.Post(ctx, path, body, c.headers("alloc:"+outletID.String()+":"+businessDate+":"+uuid.NewString()))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("cashcontrol: instruction status %d", resp.StatusCode)
	}
	var out Instruction
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("cashcontrol: decode instruction: %w", err)
	}
	return &out, nil
}

// ForClose is what a close calls: the instruction when treasury has one, else nil. It never
// fails the close: any error is logged and the close goes on without an instruction.
func (c *Client) ForClose(ctx context.Context, tenant string, outletID uuid.UUID, businessDate string) *Instruction {
	if c == nil || tenant == "" || outletID == uuid.Nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	defer cancel()
	inst, err := c.Instruction(ctx, tenant, outletID, businessDate)
	if err != nil {
		c.log.Warn("deposit instruction unavailable; closing without it",
			zap.String("outlet_id", outletID.String()), zap.Error(err))
		return nil
	}
	if !inst.Enabled {
		return nil
	}
	return inst
}

// Reason is one of treasury's variance reason codes (C6).
type Reason struct {
	Code         string   `json:"code"`
	Label        string   `json:"label"`
	AppliesTo    []string `json:"applies_to"`
	RequiresNote bool     `json:"requires_note,omitempty"`
	Waives       bool     `json:"waives,omitempty"`
	Disabled     bool     `json:"disabled,omitempty"`
}

// Reasons lists the tenant's active variance reasons for a close kind (drawer_close, daily_close).
func (c *Client) Reasons(ctx context.Context, tenant, appliesTo string) ([]Reason, error) {
	path := fmt.Sprintf("/api/v1/s2s/%s/cash-control/variance-reasons", url.PathEscape(tenant))
	if appliesTo != "" {
		path += "?applies_to=" + url.QueryEscape(appliesTo)
	}
	resp, err := c.sc.Get(ctx, path, c.headers(""))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("cashcontrol: reasons status %d", resp.StatusCode)
	}
	var out struct {
		Reasons []Reason `json:"reasons"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("cashcontrol: decode reasons: %w", err)
	}
	active := make([]Reason, 0, len(out.Reasons))
	for _, r := range out.Reasons {
		if !r.Disabled {
			active = append(active, r)
		}
	}
	return active, nil
}

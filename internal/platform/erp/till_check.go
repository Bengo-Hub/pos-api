package erp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// TillLocation is where the browser says it is.
type TillLocation struct {
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	AccuracyM float64 `json:"accuracy_m"`
}

// TillCheckRequest asks what a shift on the till means for somebody's attendance.
type TillCheckRequest struct {
	AuthUserID string        `json:"auth_user_id"`
	OwnTill    bool          `json:"own_till"`
	Location   *TillLocation `json:"location,omitempty"`
}

// TillCheck is erp-api's answer (attendance.TillAnswer).
type TillCheck struct {
	// Follows is false when till shifts say nothing about this person's attendance.
	Follows bool `json:"follows"`
	// Counts is true when a shift started or ended here clocks the person in or out.
	Counts bool   `json:"counts"`
	Reason string `json:"reason,omitempty"` // location_needed, outside or no_site
	State  string `json:"state,omitempty"`  // out, in or done
	Fence  struct {
		SiteName  string  `json:"site_name,omitempty"`
		DistanceM float64 `json:"distance_m"`
	} `json:"fence"`
}

// TillCheck asks erp-api. It changes nothing there.
func (c *Client) TillCheck(ctx context.Context, tenantID string, req TillCheckRequest) (*TillCheck, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("erp: client not configured (ERP_SERVICE_URL unset)")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("erp: marshal till check: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/hrm/attendance/till-check", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("erp: build till check: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", c.apiKey)
	httpReq.Header.Set("X-Tenant-ID", tenantID)
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("erp: till check: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("erp: read till check: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("erp: till check answered %d", resp.StatusCode)
	}
	var out TillCheck
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("erp: decode till check: %w", err)
	}
	return &out, nil
}

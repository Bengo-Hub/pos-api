// Package rolesync keeps this service's role catalogue synced to the SSO (auth-api).
//
// The service owns its roles and permissions; auth keeps a copy so its Team screens can offer them
// and its resolver knows which service a role belongs to. A Syncer pushes the full catalogue to
// POST {AUTH_SERVICE_URL}/api/v1/s2s/roles/sync with X-API-Key: {INTERNAL_SERVICE_KEY}:
//   - once in the background at startup (never blocking it), and
//   - again whenever Trigger is called after a role or its permissions change.
//
// Each push is idempotent: auth upserts by role_code and records the push (complete=true replaces
// what the service declared before). Failures retry with exponential backoff and jitter, a timeout
// per call and a bounded number of attempts, then give up with an error log; the next start or
// change tries again. A 4xx other than 408 and 429 is not retried, since repeating it cannot help.
//
// The same file is used by every Go service that syncs this way; keep the copies identical.
package rolesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// SyncPath is auth-api's role registry endpoint.
const SyncPath = "/api/v1/s2s/roles/sync"

// Role is one role as auth sees it. Code is the SSO role code a member is given in auth; the service
// maps it back to its own local role. Customer marks a customer-facing role (auth's CUSTOMER_ROLES
// decides; a disagreement shows in auth's unused-role report).
type Role struct {
	Code        string
	Name        string
	Description string
	Scope       string
	Permissions []string
	Customer    bool
}

// CatalogueFunc returns the service's current full role catalogue.
type CatalogueFunc func(ctx context.Context) ([]Role, error)

// Config configures a Syncer. Zero values take the defaults noted.
type Config struct {
	AuthURL string // AUTH_SERVICE_URL; empty disables the sync
	APIKey  string // INTERNAL_SERVICE_KEY; empty disables the sync
	Service string // service key, also the default scope (e.g. "projects")

	Client      *http.Client  // default: a client without its own timeout (CallTimeout applies)
	CallTimeout time.Duration // per call, default 15s
	MaxAttempts int           // default 6
	BaseDelay   time.Duration // first retry delay, default 2s
	MaxDelay    time.Duration // delay cap, default 2m

	// Log receives "info", "warn" or "error" lines; nil discards them.
	Log func(level, msg string, fields map[string]any)

	// sleep waits between attempts; tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

// Syncer pushes the catalogue at startup and on Trigger.
type Syncer struct {
	cfg     Config
	load    CatalogueFunc
	trigger chan struct{}
	mu      sync.Mutex
	rnd     *rand.Rand
}

// New builds a Syncer. load is called before every push, so a push always carries the current
// catalogue.
func New(cfg Config, load CatalogueFunc) *Syncer {
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = 15 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 6
	}
	if cfg.BaseDelay <= 0 {
		cfg.BaseDelay = 2 * time.Second
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = 2 * time.Minute
	}
	if cfg.MaxDelay < cfg.BaseDelay {
		cfg.MaxDelay = cfg.BaseDelay
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.sleep == nil {
		cfg.sleep = sleepCtx
	}
	cfg.AuthURL = strings.TrimRight(strings.TrimSpace(cfg.AuthURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.Service = strings.TrimSpace(cfg.Service)
	return &Syncer{cfg: cfg, load: load, trigger: make(chan struct{}, 1),
		rnd: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

// Enabled reports whether the auth URL, key and service name are all set.
func (s *Syncer) Enabled() bool {
	return s != nil && s.cfg.AuthURL != "" && s.cfg.APIKey != "" && s.cfg.Service != ""
}

// Start runs the sync loop in a goroutine and returns at once: one sync now, then one per Trigger
// (triggers that arrive during a sync collapse into one more sync), until ctx ends.
func (s *Syncer) Start(ctx context.Context) {
	if !s.Enabled() {
		s.log("warn", "role sync to auth disabled: auth URL, internal service key or service name missing", nil)
		return
	}
	go func() {
		_ = s.Sync(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.trigger:
				_ = s.Sync(ctx)
			}
		}
	}()
}

// Trigger asks for a sync after a role or its permissions changed. It never blocks.
func (s *Syncer) Trigger() {
	if s == nil {
		return
	}
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// Sync loads the catalogue and pushes it, retrying as described in the package comment. It returns
// the last error after giving up, or nil.
func (s *Syncer) Sync(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	roles, err := s.load(ctx)
	if err != nil {
		s.log("error", "role sync: catalogue could not be loaded", map[string]any{"error": err.Error()})
		return err
	}
	body, err := Payload(s.cfg.Service, roles)
	if err != nil {
		return err
	}
	var last error
	for attempt := 1; attempt <= s.cfg.MaxAttempts; attempt++ {
		retry, err := s.push(ctx, body)
		if err == nil {
			s.log("info", "role catalogue synced to auth", map[string]any{"service": s.cfg.Service, "roles": len(roles), "attempt": attempt})
			return nil
		}
		last = err
		if !retry || attempt == s.cfg.MaxAttempts || ctx.Err() != nil {
			break
		}
		d := s.backoff(attempt)
		s.log("warn", "role sync failed; retrying", map[string]any{"service": s.cfg.Service, "attempt": attempt, "retry_in": d.String(), "error": err.Error()})
		if err := s.cfg.sleep(ctx, d); err != nil {
			last = err
			break
		}
	}
	s.log("error", "role sync gave up; the next start or role change tries again", map[string]any{"service": s.cfg.Service, "max_attempts": s.cfg.MaxAttempts, "error": errString(last)})
	return last
}

// push sends one request. retry says whether the failure is worth another attempt.
func (s *Syncer) push(ctx context.Context, body []byte) (retry bool, err error) {
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, s.cfg.AuthURL+SyncPath, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", s.cfg.APIKey)
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return true, fmt.Errorf("role sync: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		return true, fmt.Errorf("role sync: HTTP %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("role sync: HTTP %d (not retried)", resp.StatusCode)
	}
}

// backoff is the delay after the given failed attempt: exponential from BaseDelay, capped at
// MaxDelay, with "equal jitter" (half fixed, half random) so replicas do not retry in step.
func (s *Syncer) backoff(attempt int) time.Duration {
	exp := s.cfg.BaseDelay
	for i := 1; i < attempt && exp < s.cfg.MaxDelay; i++ {
		exp *= 2
	}
	if exp > s.cfg.MaxDelay {
		exp = s.cfg.MaxDelay
	}
	half := exp / 2
	s.mu.Lock()
	j := time.Duration(s.rnd.Int63n(int64(half) + 1))
	s.mu.Unlock()
	return half + j
}

func (s *Syncer) log(level, msg string, fields map[string]any) {
	if s != nil && s.cfg.Log != nil {
		s.cfg.Log(level, msg, fields)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// wireRole and wireRequest are auth-api's syncServiceRolesRequest
// (internal/httpapi/handlers/rbac_handler.go); keep the JSON names in step with it.
type wireRole struct {
	RoleCode    string   `json:"role_code"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Scope       string   `json:"scope"`
	Permissions []string `json:"permissions"`
	Customer    bool     `json:"customer"`
}

type wireRequest struct {
	Service  string     `json:"service"`
	Complete bool       `json:"complete"`
	Roles    []wireRole `json:"roles"`
}

// ErrEmptyCatalogue is returned for a catalogue with no usable role: pushing it as complete would
// tell auth the service declares nothing.
var ErrEmptyCatalogue = errors.New("role sync: empty catalogue")

// Payload is the request body for a complete catalogue: roles sorted by code, duplicates and codes
// shorter than 2 characters dropped, permissions sorted and de-duplicated, scope defaulting to the
// service. The same catalogue always gives the same bytes.
func Payload(service string, roles []Role) ([]byte, error) {
	service = strings.TrimSpace(service)
	seen := map[string]bool{}
	out := make([]wireRole, 0, len(roles))
	for _, r := range roles {
		code := strings.TrimSpace(r.Code)
		if len(code) < 2 || seen[code] {
			continue
		}
		seen[code] = true
		name := strings.TrimSpace(r.Name)
		if name == "" {
			name = code
		}
		scope := strings.TrimSpace(r.Scope)
		if scope == "" {
			scope = service
		}
		permSet := map[string]bool{}
		perms := []string{}
		for _, p := range r.Permissions {
			p = strings.TrimSpace(p)
			if p != "" && !permSet[p] {
				permSet[p] = true
				perms = append(perms, p)
			}
		}
		sort.Strings(perms)
		out = append(out, wireRole{RoleCode: code, Name: name, Description: strings.TrimSpace(r.Description),
			Scope: scope, Permissions: perms, Customer: r.Customer})
	}
	if len(out) == 0 {
		return nil, ErrEmptyCatalogue
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RoleCode < out[j].RoleCode })
	return json.Marshal(wireRequest{Service: service, Complete: true, Roles: out})
}

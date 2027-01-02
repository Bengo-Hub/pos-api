package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	entoutlet "github.com/bengobox/pos-service/internal/ent/outlet"
	entoutletsetting "github.com/bengobox/pos-service/internal/ent/outletsetting"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	entstaff "github.com/bengobox/pos-service/internal/ent/staffmember"
	entstaffoutlet "github.com/bengobox/pos-service/internal/ent/staffoutlet"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/outletpolicy"
	"github.com/bengobox/pos-service/internal/modules/rbac"
	"github.com/bengobox/pos-service/internal/platform/subscriptions"
	"github.com/bengobox/pos-service/internal/posrole"
)

// weakPINs blocks the handful of trivially guessable 4-digit PINs (every digit the same, or a
// sequential run) for admin/manager-tier staff. PIN uniqueness is enforced only PER TENANT, not
// globally, so two unrelated tenants both defaulting their admin account to "1111" means anyone
// who learns/guesses tenant A's admin PIN can log in as tenant B's admin too, by simply trying
// the same PIN against tenant B's PIN-login endpoint — confirmed live against two real
// production tenants. Mirrors auth-api's weakServicePINs (the primary provisioning path);
// enforced here too since this endpoint lets pos-api set/change a PIN directly.
var weakPINs = map[string]bool{
	"0000": true, "1111": true, "2222": true, "3333": true, "4444": true,
	"5555": true, "6666": true, "7777": true, "8888": true, "9999": true,
	"0123": true, "1234": true, "2345": true, "3456": true, "4567": true, "5678": true, "6789": true,
	"9876": true, "8765": true, "7654": true, "6543": true, "5432": true, "4321": true, "3210": true,
}

// pinFastHash computes hex(SHA256(tenantID+":"+userID+":"+pin)) for O(1) PIN lookup.
// Scoped to tenant+user so a single PIN works across all outlets the user is assigned to.
func pinFastHash(tenantID, userID uuid.UUID, pin string) string {
	h := sha256.Sum256([]byte(tenantID.String() + ":" + userID.String() + ":" + pin))
	return fmt.Sprintf("%x", h)
}

// staffByPIN finds whose PIN was typed. bcrypt is slow on purpose, so comparing the PIN with every
// person in turn kept a team of thirteen waiting over a second at each sign-in. The stored
// fingerprint points at the person first and bcrypt only confirms it. A fingerprint that is missing
// or out of date costs the full round over everybody, never a wrong answer.
func staffByPIN(candidates []*ent.StaffMember, tid uuid.UUID, pin string) *ent.StaffMember {
	confirmed := func(c *ent.StaffMember) bool {
		return c.PinHash != nil && bcrypt.CompareHashAndPassword([]byte(*c.PinHash), []byte(pin)) == nil
	}
	var asked *ent.StaffMember
	for _, c := range candidates {
		if c.PinFastHash != nil && *c.PinFastHash == pinFastHash(tid, c.UserID, pin) {
			if confirmed(c) {
				return c
			}
			asked = c
			break
		}
	}
	for _, c := range candidates {
		if c != asked && confirmed(c) {
			return c
		}
	}
	return nil
}

// outletStaffScope narrows a staff query to the people who belong on one outlet's PIN login:
// staff assigned to that outlet (plus the admin-level roles that may sign in anywhere, the same
// rule IdentifyByPIN applies), in the roles the outlet's use case and service profile use
// (outletpolicy.StaffRolesFor). A printing shop therefore lists neither the salon's stylists
// nor another outlet's cashiers. Returns false when the outlet is not this tenant's.
func (h *PINAuthHandler) outletStaffScope(ctx context.Context, tid, outletID uuid.UUID) ([]predicate.StaffMember, bool) {
	o, err := h.client.Outlet.Query().Where(entoutlet.ID(outletID), entoutlet.TenantID(tid)).Only(ctx)
	if err != nil {
		return nil, false
	}
	useCase := ""
	if o.UseCase != nil {
		useCase = *o.UseCase
	}
	var profile *outletpolicy.ServiceProfile
	if s, serr := h.client.OutletSetting.Query().Where(entoutletsetting.OutletID(outletID)).Only(ctx); serr == nil {
		if p, ok := outletpolicy.ServiceProfileFromMetadata(s.Metadata); ok {
			profile = &p
		}
	}
	roles := outletpolicy.StaffRolesFor(useCase, profile)
	return []predicate.StaffMember{
		entstaff.Or(
			entstaff.HasOutletsWith(entstaffoutlet.OutletID(outletID)),
			entstaff.RoleIn(tenantWideStaffRoles...),
		),
		entstaff.RoleIn(append(roles, adminLevelStaffRoles...)...),
	}, true
}

// tenantWideStaffRoles are the owner/admin roles listed on every outlet's PIN grid. Managers and
// supervisors are listed only where they are assigned (an outlet manager belongs to their own
// outlets), although IdentifyByPIN still lets any admin-level PIN sign in anywhere.
var tenantWideStaffRoles = []string{
	"admin", "superuser", "owner", "super_admin", "pos_admin", "tenant_admin", "system_admin", "administrator",
}

// PINAuthHandler handles terminal PIN login for cashier/waiter/kitchen staff.
// Staff must use SSO (PKCE) at least once so a StaffMember record exists;
// a manager then sets the PIN via SetPIN so the staff can log in offline.
type PINAuthHandler struct {
	log    *zap.Logger
	client *ent.Client
	// jwtSecret is the HMAC-SHA256 secret used to sign short-lived terminal JWTs.
	// Loaded from env TERMINAL_JWT_SECRET (app.resolveTerminalJWTSecret refuses a missing or
	// shared secret outside local/dev).
	jwtSecret []byte
	// platformTenantID is the platform (codevertex) tenant. Only a PIN session on this tenant may
	// carry platform owner. uuid.Nil disables platform owner on PIN sessions entirely.
	platformTenantID uuid.UUID
	// subsClient fetches the tenant's subscription so the terminal JWT carries the same
	// entitlements as an SSO session (features/limits/status + demo/owner bypass flags).
	subsClient *subscriptions.Client
	auditSvc   *audit.Service
	// authURL + internalKey (cfg.Auth.ServiceURL / cfg.Auth.APIKey) let /auth/me forward
	// auth-api's computed email-verification block, and let the embedded verify-email dialog's
	// send/verify-code proxy on to auth-api S2S — see fetchEmailVerification and proxyEmailCode.
	authURL     string
	internalKey string
	http        *http.Client
	// platformRepairPINHash is the bcrypt hash of the platform-wide override PIN accepted at
	// this endpoint ONLY while the tenant is inside a scheduled maintenance window — see
	// checkMaintenanceGate. Empty disables the override path entirely (every PIN is then just
	// rejected with the maintenance error while a window is active).
	platformRepairPINHash string
}

// SetPlatformRepairPINHash wires the bcrypt hash of the platform override PIN (config
// PLATFORM_REPAIR_PIN_HASH). Never a literal PIN — always a hash loaded from a k8s Secret.
func (h *PINAuthHandler) SetPlatformRepairPINHash(hash string) {
	h.platformRepairPINHash = hash
}

// SetPlatformTenantID wires the platform tenant UUID (config PLATFORM_TENANT_ID). An empty or
// invalid value leaves it unset, so no PIN session is ever a platform owner.
func (h *PINAuthHandler) SetPlatformTenantID(id string) {
	parsed, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		if id != "" {
			h.log.Warn("invalid PLATFORM_TENANT_ID; PIN sessions will never carry platform owner", zap.String("value", id))
		}
		h.platformTenantID = uuid.Nil
		return
	}
	h.platformTenantID = parsed
}

func NewPINAuthHandler(log *zap.Logger, client *ent.Client, jwtSecret []byte, subsClient *subscriptions.Client, authURL, internalKey string) *PINAuthHandler {
	return &PINAuthHandler{
		log: log, client: client, jwtSecret: jwtSecret, subsClient: subsClient,
		authURL: authURL, internalKey: internalKey,
		http: &http.Client{Timeout: 5 * time.Second},
	}
}

// openSession gathers what a PIN token carries: the plan (subscriptions-api) and a limited manager's
// outlets (auth-api), asked side by side because the person is waiting at the till. It also returns
// the outlet the session opens on.
func (h *PINAuthHandler) openSession(ctx context.Context, tid uuid.UUID, member *ent.StaffMember, outletID uuid.UUID) (terminalEntitlements, uuid.UUID) {
	held := make(chan []string, 1)
	go func() {
		limit, err := authclient.MemberOutletLimit(ctx, h.authURL, h.internalKey, tid.String(), member.UserID.String())
		if err != nil {
			// The login carries on without a limit, so an outage never locks the till.
			h.log.Warn("pin login: outlet limit lookup failed", zap.Error(err))
			limit = nil
		}
		held <- limit
	}()
	subEnt := h.sessionEntitlements(ctx, tid, member)
	subEnt.OutletIDs = <-held
	return subEnt, outletWithinLimit(outletID, subEnt.OutletIDs)
}

// outletWithinLimit is the outlet a session opens on: the one asked for when the person holds it or
// has no limit, else the first they hold.
func outletWithinLimit(outletID uuid.UUID, limit []string) uuid.UUID {
	if len(limit) == 0 {
		return outletID
	}
	for _, id := range limit {
		if strings.EqualFold(id, outletID.String()) {
			return outletID
		}
	}
	if first, err := uuid.Parse(limit[0]); err == nil {
		return first
	}
	return outletID
}

// SetAuditService wires the centralized audit trail (manager step-up events).
func (h *PINAuthHandler) SetAuditService(a *audit.Service) {
	h.auditSvc = a
}

// resolveTerminalEntitlements builds the subscription snapshot + bypass flags embedded in
// the terminal JWT. It derives demo from the local tenant slug (works even if
// subscriptions-api is down) and fetches features/limits/status from subscriptions-api.
// It never sets IsPlatformOwner: a tenant slug grants no platform powers. The platform
// tenant is gating-exempt through subscriptions-api's exempt flag (te.Exempt) instead.
func (h *PINAuthHandler) resolveTerminalEntitlements(ctx context.Context, tenantID uuid.UUID) terminalEntitlements {
	te := terminalEntitlements{}
	if t, err := h.client.Tenant.Get(ctx, tenantID); err == nil {
		te.TenantSlug = t.Slug
		te.IsDemo = t.Slug == "codevertex-demo"
	}
	if h.subsClient != nil {
		if e := h.subsClient.GetEntitlements(ctx, tenantID.String()); e != nil {
			te.Features = e.Features
			te.Limits = e.Limits
			te.Status = e.Status
			te.BillingMode = e.BillingMode
			te.TierOrder = e.TierOrder
			te.Exempt = e.Exempt
			te.AllowOverage = e.AllowOverage
			te.ActiveServiceTags = e.ActiveServiceTags
			// One-time perpetual licences never expire: omit sub_expires so the gate treats
			// them as permanently active, matching auth-api's EnrichTokenWithSubscription.
			if !e.IsPerpetual && e.CurrentPeriodEnd != "" {
				if t, perr := time.Parse(time.RFC3339, e.CurrentPeriodEnd); perr == nil {
					unix := t.Unix()
					te.ExpiresAtUnix = &unix
				}
			}
			te.SupportFeeStatus = e.SupportFeeStatus
			if e.SupportFeeDueAt != "" {
				if t, perr := time.Parse(time.RFC3339, e.SupportFeeDueAt); perr == nil {
					unix := t.Unix()
					te.SupportFeeDueAtUnix = &unix
				}
			}
			if e.IsDemoBypass {
				te.IsDemo = true
			}
		}
	}
	return te
}

// maxFailedAttempts before lockout.
const maxFailedAttempts = 5

// lockoutDuration after maxFailedAttempts consecutive wrong PINs.
const lockoutDuration = 15 * time.Minute

// ── GET /{tenant}/pos/staff — list staff for the PIN selector UI ───────────────

// ListStaff returns minimal staff info for the PIN keypad selector screen. Never pin_hash.
// An unauthenticated caller gets only what the picker needs: the opaque staff id, the display
// name and has_pin. user_id and role go only to a caller signed in to this tenant, because the
// public list used to hand anyone the auth user ids and roles of a tenant's admins.
// When ?outlet_id= is provided, the result is filtered to roles appropriate for
// that outlet's use case (e.g. retail shows manager/cashier only).
func (h *PINAuthHandler) ListStaff(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	q := h.client.StaffMember.Query().Where(entstaff.TenantID(tid), entstaff.IsActive(true))

	if outletIDStr := r.URL.Query().Get("outlet_id"); outletIDStr != "" {
		outletUUID, perr := uuid.Parse(outletIDStr)
		if perr != nil {
			jsonError(w, "invalid outlet_id", http.StatusBadRequest)
			return
		}
		scope, ok := h.outletStaffScope(r.Context(), tid, outletUUID)
		if !ok {
			jsonError(w, "outlet not found", http.StatusNotFound)
			return
		}
		q = q.Where(scope...)
	}

	p := pagination.Parse(r)
	total, _ := q.Clone().Count(r.Context())
	members, err := q.Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type staffItem struct {
		ID     string `json:"id"`
		UserID string `json:"user_id,omitempty"`
		Name   string `json:"name"`
		Role   string `json:"role,omitempty"`
		HasPIN bool   `json:"has_pin"`
	}
	signedIn := callerSignedInToTenant(r, tid)
	out := make([]staffItem, 0, len(members))
	for _, m := range members {
		item := staffItem{
			ID:     m.ID.String(),
			Name:   m.Name,
			HasPIN: m.PinHash != nil,
		}
		if signedIn {
			item.UserID = m.UserID.String()
			item.Role = m.Role
		}
		out = append(out, item)
	}
	jsonOK(w, pagination.NewResponse(out, total, p))
}

// callerSignedInToTenant reports whether the request carries verified claims for tenant tid.
// Claims exist only when an auth middleware validated a token, so a public caller gets false.
func callerSignedInToTenant(r *http.Request, tid uuid.UUID) bool {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		return false
	}
	if isSSOPlatformOwner(claims) {
		return true
	}
	ctid, err := uuid.Parse(claims.TenantID)
	return err == nil && ctid == tid
}

// isSSOPlatformOwner reports a platform owner proven by an auth-api SSO token. A terminal token
// (issuer pos-terminal) is minted by pos itself and never counts here.
func isSSOPlatformOwner(claims *authclient.Claims) bool {
	return claims != nil && claims.IsPlatformOwner && claims.Issuer != terminalIssuer
}

// checkMaintenanceGate is called first in both PIN-login handlers, before any StaffMember lookup.
// Authentication itself is NEVER blocked by a maintenance window — only what an already-
// authenticated, non-platform-owner session can DO afterwards is blocked, by the separate
// RequireNotUnderMaintenance middleware that runs on every subsequent request (see
// internal/http/middleware/maintenance.go). Blocking the login step itself would have also
// blocked a genuine platform owner who happens to sign in via this tenant's PIN pad (a platform
// owner is not distinguishable from ordinary staff until AFTER their identity resolves), which is
// the opposite of the intended "tenant users only" scope.
//
// The one thing this DOES still special-case here, before identity is known: if the tenant is
// currently inside a scheduled maintenance window and the submitted PIN matches the platform
// override PIN (h.platformRepairPINHash), it mints a repair session for THIS tenant only, for a
// platform engineer who has no ordinary StaffMember/PIN of their own on this tenant and needs
// terminal access for the repair work itself. The session is not a platform owner: it passes the
// maintenance gate and subscription gating for this tenant and nothing on any other tenant. Any other PIN, window active or not, falls
// through to normal StaffMember/bcrypt validation unchanged.
//
// Returns handled=true only when it already wrote the override-PIN success response.
func (h *PINAuthHandler) checkMaintenanceGate(w http.ResponseWriter, r *http.Request, tid uuid.UUID, pin, outletIDStr string) (handled bool) {
	if h.platformRepairPINHash == "" {
		return false
	}
	// The cheap question first: bcrypt is slow on purpose and nearly every login is at a company that
	// is not under maintenance.
	t, err := h.client.Tenant.Get(r.Context(), tid)
	if err != nil || !outletmw.UnderMaintenance(t, time.Now()) {
		return false
	}
	if bcrypt.CompareHashAndPassword([]byte(h.platformRepairPINHash), []byte(pin)) != nil {
		return false
	}

	outletID, oerr := uuid.Parse(outletIDStr)
	if oerr != nil {
		if xOID := r.Header.Get("X-Outlet-ID"); xOID != "" {
			outletID, oerr = uuid.Parse(xOID)
		}
	}
	if oerr != nil {
		// No resolvable outlet — fall back to any outlet on this tenant so the override
		// session still has somewhere to select from; retail/HQ terminals always have one.
		if o, ferr := h.client.Outlet.Query().Where(entoutlet.TenantID(tid)).First(r.Context()); ferr == nil {
			outletID = o.ID
		}
	}
	token, permissions, ierr := issuePlatformRepairOverrideJWT(tid, t.Slug, outletID, h.jwtSecret, h.client, r.Context())
	if ierr != nil {
		h.log.Error("failed to issue platform repair override JWT", zap.Error(ierr))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return true
	}
	h.log.Warn("platform repair override PIN used",
		zap.String("tenant_id", tid.String()), zap.String("tenant_slug", t.Slug), zap.String("outlet_id", outletID.String()))
	outletUseCase := "hospitality"
	isHQ := false
	if outlet, oerr := h.client.Outlet.Get(r.Context(), outletID); oerr == nil && outlet.UseCase != nil {
		outletUseCase = *outlet.UseCase
		isHQ = outlet.IsHq
	}
	jsonOK(w, map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int((1 * time.Hour).Seconds()),
		"user": map[string]any{
			"user_id":           uuid.Nil.String(),
			"name":              "Platform Repair Access",
			"role":              "admin",
			"tenant_id":         tid.String(),
			"tenant_slug":       t.Slug,
			"outlet_id":         outletID.String(),
			"outlet_use_case":   outletUseCase,
			"is_hq_user":        isHQ,
			"permissions":       permissions,
			"is_demo":           false,
			"is_platform_owner": false,
			"platform_repair":   true,
		},
	})
	return true
}

// ── POST /{tenant}/pos/auth/pin — validate PIN, return terminal JWT ────────────

type pinLoginInput struct {
	// UserID is no longer accepted (removed 2026-11-14, one release after pos-ui moved to
	// staff_id). It is still read only to log a till that sends it, so stragglers are visible.
	UserID string `json:"user_id"`
	// StaffID is the opaque staff id the public staff and PIN profile lists return.
	StaffID string `json:"staff_id"`
	PIN     string `json:"pin"` // 4-6 digit string (never stored raw)
}

func (h *PINAuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	var input pinLoginInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.StaffID == "" || input.PIN == "" {
		if input.StaffID == "" && input.UserID != "" {
			// An old till build still signing in by user id: it must reload to update.
			h.log.Warn("pin login refused: user_id sign-in is no longer accepted, the till must reload",
				zap.String("tenant_id", tid.String()))
			jsonError(w, "This till is running an old version. Reload the page to update, then sign in again.", http.StatusBadRequest)
			return
		}
		jsonError(w, "staff_id and pin are required", http.StatusBadRequest)
		return
	}

	if h.checkMaintenanceGate(w, r, tid, input.PIN, "") {
		return
	}

	staffID, perr := uuid.Parse(input.StaffID)
	if perr != nil {
		jsonError(w, "invalid staff_id", http.StatusBadRequest)
		return
	}
	who := []predicate.StaffMember{entstaff.TenantID(tid), entstaff.IsActive(true), entstaff.ID(staffID)}

	member, err := h.client.StaffMember.Query().
		Where(who...).
		Only(r.Context())
	if err != nil {
		// Return 401 to avoid user enumeration
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	if member.PinHash == nil {
		jsonError(w, "PIN not configured for this staff member", http.StatusUnauthorized)
		return
	}

	// Check lockout
	if member.PinLockedUntil != nil && time.Now().Before(*member.PinLockedUntil) {
		remaining := time.Until(*member.PinLockedUntil).Round(time.Second)
		jsonError(w, fmt.Sprintf("PIN locked. Try again in %s", remaining), http.StatusTooManyRequests)
		return
	}

	// Validate bcrypt
	if err := bcrypt.CompareHashAndPassword([]byte(*member.PinHash), []byte(input.PIN)); err != nil {
		h.recordPINFailure(r.Context(), member)
		h.recordPINFailedAttempt(r.Context(), tid, member, headerOutletID(r), "pin")
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	// Reset failed attempts on success
	_ = h.client.StaffMember.UpdateOne(member).
		SetPinFailedAttempts(0).
		ClearPinLockedUntil().
		Exec(r.Context())

	// Determine session outlet: prefer the outlet the terminal selected (X-Outlet-ID),
	// fall back to the staff member's home StaffOutlet.
	var sessionOutletID uuid.UUID
	if xOID := r.Header.Get("X-Outlet-ID"); xOID != "" {
		if parsed, err := uuid.Parse(xOID); err == nil {
			sessionOutletID = parsed
		}
	}
	if sessionOutletID == uuid.Nil {
		if so, soErr := h.client.StaffOutlet.Query().
			Where(entstaffoutlet.StaffMemberID(member.ID), entstaffoutlet.IsHomeOutlet(true)).
			First(r.Context()); soErr == nil {
			sessionOutletID = so.OutletID
		}
	}

	// Resolve subscription entitlements + bypass flags so the terminal JWT gates exactly like an
	// SSO session. Demo comes from the demo slug, gating exemption from subscriptions-api's
	// sub_exempt, and platform owner only for a platform admin on the platform tenant.
	subEnt, sessionOutletID := h.openSession(r.Context(), tid, member, sessionOutletID)

	// Issue a short-lived terminal JWT (4 hours)
	token, permissions, err := issueTerminalJWT(member, tid, sessionOutletID, h.jwtSecret, h.client, r.Context(), subEnt)
	if err != nil {
		h.log.Error("failed to issue terminal JWT", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.recordPINSignIn(r.Context(), member, sessionOutletID, "pin")

	// Load outlet to include use_case and is_hq in the login response so pos-ui
	// can initialise outlet state without an extra round-trip.
	outletUseCase := "hospitality"
	isHQ := false
	outlet, outletErr := h.client.Outlet.Get(r.Context(), sessionOutletID)
	if outletErr == nil && outlet.UseCase != nil {
		outletUseCase = *outlet.UseCase
		isHQ = outlet.IsHq
	}

	jsonOK(w, map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int((4 * time.Hour).Seconds()),
		"user": map[string]any{
			"user_id":         member.UserID.String(),
			"staff_id":        member.ID.String(),
			"name":            member.Name,
			"role":            member.Role,
			"tenant_id":       member.TenantID.String(),
			"tenant_slug":     subEnt.TenantSlug,
			"outlet_id":       sessionOutletID.String(),
			"outlet_use_case": outletUseCase,
			"is_hq_user":      isHQ,
			// Echo the resolved permissions so pos-ui's session is server-authoritative from the
			// first render (no fallback to the hardcoded client ROLE_PERMISSIONS[role] map, which
			// still lists perms a tenant may have removed via a per-tenant role override).
			"permissions": permissions,
			// Surface the bypass flags for pos-ui. is_platform_owner is true only for a platform
			// admin signed in on the platform tenant (see sessionEntitlements).
			"is_demo":           subEnt.IsDemo,
			"is_platform_owner": subEnt.IsPlatformOwner,
		},
	})
}

// ── POST /{tenant}/pos/auth/pin/set — manager sets a staff PIN ────────────────

type setPINInput struct {
	UserID string `json:"user_id"`
	PIN    string `json:"pin"` // 4-6 digits
}

func (h *PINAuthHandler) SetPIN(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	var input setPINInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.UserID == "" || len(input.PIN) < 4 {
		jsonError(w, "user_id and pin (min 4 digits) are required", http.StatusBadRequest)
		return
	}

	userID, err := uuid.Parse(input.UserID)
	if err != nil {
		jsonError(w, "invalid user_id", http.StatusBadRequest)
		return
	}

	member, err := h.client.StaffMember.Query().
		Where(entstaff.TenantID(tid), entstaff.UserID(userID)).
		Only(r.Context())
	if err != nil {
		jsonError(w, "staff member not found", http.StatusNotFound)
		return
	}

	// Resetting a PIN is signing in as that person. Only an admin-level caller may reset the PIN
	// of admin or manager tier staff (owner, superuser and other aliases included); anyone may
	// still change their own.
	// The row also acts for its person's POS role assignments, so a cashier row whose person
	// holds an admin or manager assignment is that tier here. Fail closed.
	privileged, perr := effectiveStaffPrivileged(r.Context(), h.client, member)
	if perr != nil {
		h.log.Error("set PIN: read role assignments", zap.Error(perr))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if privileged && !requesterIsAdminLevel(r) && !callerIsUser(r, member.UserID) {
		jsonError(w, "only an admin can set the PIN of admin or manager-level staff", http.StatusForbidden)
		return
	}

	// Admin/manager PINs are a much higher-value target than a cashier's — a collision with
	// another tenant's admin PIN grants full cross-tenant business access. Same effective tier.
	if privileged && weakPINs[input.PIN] {
		jsonError(w, "this PIN is too common for an admin/manager account — choose a less predictable PIN", http.StatusBadRequest)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(input.PIN), bcrypt.DefaultCost)
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	hashStr := string(hash)

	fastHash := pinFastHash(tid, member.UserID, input.PIN)

	if err := h.client.StaffMember.UpdateOne(member).
		SetPinHash(hashStr).
		SetPinFastHash(fastHash).
		SetPinFailedAttempts(0).
		ClearPinLockedUntil().
		Exec(r.Context()); err != nil {
		jsonError(w, "failed to set PIN", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── GET /{tenant}/pos/auth/me — service-level identity enrichment ─────────────
// Called by pos-ui after SSO callback to get POS-specific role + permissions.
// Maps global JWT roles (admin, cashier, etc.) to local POS service roles and
// resolves fine-grained pos.*.* permissions from POSRoleV2 table.

func (h *PINAuthHandler) AuthMe(w http.ResponseWriter, r *http.Request) {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	uid, uidErr := uuid.Parse(claims.Subject)
	if uidErr != nil {
		jsonError(w, "invalid user_id in token", http.StatusBadRequest)
		return
	}

	// On the platform tenant a plain member (or a generic staff or viewer role) gets no POS role,
	// and those generic role names are not read as POS role codes either: platform staff get POS
	// only through an explicit POS role.
	onPlatform := h.platformTenantID != uuid.Nil && tid == h.platformTenantID
	globalRoles := claims.Roles
	if onPlatform {
		globalRoles = posrole.WithoutGenericStaffRoles(claims.Roles)
	}

	// Resolve POS role: prefer local StaffMember record, fall back to JWT role mapping
	var posRole, displayName string
	member, memberErr := h.client.StaffMember.Query().
		Where(entstaff.TenantID(tid), entstaff.UserID(uid)).
		Only(r.Context())
	if memberErr == nil {
		posRole = member.Role
		displayName = member.Name
	} else {
		posRole = rbac.MapGlobalRolesToServiceRoleIn(claims.Roles, onPlatform)
		displayName = claims.Email
	}

	// UNION of the staff/system role's grants + per-user assignments (custom roles) +
	// raw-JWT-role-code matches — resolveRolePermissions alone dropped custom-role grants,
	// leaving those users with an empty permission list and a dashboard-only UI.
	//
	// A genuine resolution failure (DB hiccup, not "role has no grants") MUST surface as a
	// retryable error, never as a 200 with a silently-degraded (possibly empty) permission
	// set — pos-ui's refreshServicePermissions polls this endpoint every 60s and trusts a
	// successful response's permissions as authoritative; a masked failure here was the root
	// cause of a 2026-07-19 fleet-wide waiter lockout.
	perms, permErr := resolveEffectivePermissions(r.Context(), h.client, tid, uid, posRole, globalRoles)
	if permErr != nil {
		h.log.Error("auth/me: permission resolution failed", zap.Error(permErr), zap.String("tenant_id", tid.String()), zap.String("user_id", uid.String()))
		jsonError(w, "permission resolution temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	// Expose the assigned role codes too (system + custom) so the UI can display them.
	assignedRoles := resolveAssignedRoleCodes(r.Context(), h.client, tid, uid)

	// Assigned outlets + the home outlet, so the UI can PRESELECT the outlet this staff member is
	// tied to on login (falling back to the tenant default/HQ when unassigned) instead of an
	// arbitrary first/HQ outlet. Only resolvable when we matched a local StaffMember record.
	homeOutletID := ""
	assignedOutlets := []string{}
	if memberErr == nil {
		if links, lerr := h.client.StaffOutlet.Query().
			Where(entstaffoutlet.TenantID(tid), entstaffoutlet.StaffMemberID(member.ID)).
			All(r.Context()); lerr == nil {
			for _, l := range links {
				assignedOutlets = append(assignedOutlets, l.OutletID.String())
				if l.IsHomeOutlet && homeOutletID == "" {
					homeOutletID = l.OutletID.String()
				}
			}
			// No explicit home flag but exactly one assignment → that is the home outlet.
			if homeOutletID == "" && len(assignedOutlets) == 1 {
				homeOutletID = assignedOutlets[0]
			}
		}
	}

	jsonOK(w, map[string]any{
		"user_id":        claims.Subject,
		"email":          claims.Email,
		"name":           displayName,
		"tenant_id":      claims.TenantID,
		"tenant_slug":    claims.GetTenantSlug(),
		"global_roles":   claims.Roles,
		"pos_role":       posRole,
		"assigned_roles": assignedRoles,
		"permissions":    perms,
		// Outlet assignment for UI preselect (empty when the user has no StaffOutlet links —
		// e.g. an HQ/admin who works across all outlets; UI then falls back to default/HQ).
		"home_outlet_id": homeOutletID,
		"outlets":        assignedOutlets,
		// EmailVerification is auth-api's computed graduated verify state, forwarded verbatim
		// so pos-ui can show the same banner the accounts portal shows — for BOTH SSO and
		// terminal/PIN sessions alike (ServicePermissionsRefresher polls this for both).
		"email_verification": h.fetchEmailVerification(r.Context(), uid),
	})
}

// sessionEntitlements is resolveTerminalEntitlements plus the person. A PIN session carries
// platform owner only when BOTH hold:
//   - it signs in on the configured platform tenant (PLATFORM_TENANT_ID), and
//   - auth-api says the staff row's user is a platform owner.
//
// auth-api answers the second question for the user globally, and a tenant admin decides which
// user a staff row points at. Without the tenant check, an admin of any tenant could point a
// staff row at a platform admin, set its PIN and mint a platform-owner token valid on every
// tenant. On the platform tenant the staff rows are managed by platform staff only.
// Asked only for admin-level staff; any failure leaves it false.
func (h *PINAuthHandler) sessionEntitlements(ctx context.Context, tid uuid.UUID, member *ent.StaffMember) terminalEntitlements {
	subEnt := h.resolveTerminalEntitlements(ctx, tid)
	subEnt.IsPlatformOwner = false
	if h.platformTenantID == uuid.Nil || tid != h.platformTenantID || member.TenantID != h.platformTenantID {
		return subEnt
	}
	if posrole.IsAdminLevel(member.Role) && h.isPlatformOwnerUser(ctx, member.UserID) {
		subEnt.IsPlatformOwner = true
	}
	return subEnt
}

// isPlatformOwnerUser asks auth-api (S2S) whether the user is a platform owner.
func (h *PINAuthHandler) isPlatformOwnerUser(ctx context.Context, userID uuid.UUID) bool {
	if h.authURL == "" || h.internalKey == "" || userID == uuid.Nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := strings.TrimRight(h.authURL, "/") + "/api/v1/s2s/users/" + userID.String() + "/platform-owner"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-API-Key", h.internalKey)
	resp, err := h.http.Do(req)
	if err != nil {
		h.log.Warn("platform owner lookup failed", zap.Error(err))
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var out struct {
		IsPlatformOwner bool `json:"is_platform_owner"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false
	}
	return out.IsPlatformOwner
}

// fetchEmailVerification returns auth-api's computed email-verification block for the user
// (opaque JSON, forwarded verbatim to the UI). Best-effort: returns nil on any error so
// /auth/me never fails because of it.
func (h *PINAuthHandler) fetchEmailVerification(ctx context.Context, userID uuid.UUID) json.RawMessage {
	if h.authURL == "" || h.internalKey == "" {
		return nil
	}
	url := strings.TrimRight(h.authURL, "/") + "/api/v1/s2s/users/" + userID.String() + "/email-verification"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("X-API-Key", h.internalKey)
	resp, err := h.http.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil
	}
	return raw
}

// SendMyEmailCode proxies the embedded verify-email dialog's "send code" action to auth-api.
// POST /{tenant}/pos/auth/verify-email/send-code  body: {email}
func (h *PINAuthHandler) SendMyEmailCode(w http.ResponseWriter, r *http.Request) {
	h.proxyEmailCode(w, r, "send-code")
}

// VerifyMyEmailCode proxies the embedded verify-email dialog's "verify code" action to auth-api.
// POST /{tenant}/pos/auth/verify-email/verify-code  body: {email, code}
func (h *PINAuthHandler) VerifyMyEmailCode(w http.ResponseWriter, r *http.Request) {
	h.proxyEmailCode(w, r, "verify-code")
}

// proxyEmailCode forwards the shared VerifyEmailBanner's send/verify-code call to auth-api's S2S
// endpoint (INTERNAL_SERVICE_KEY), resolving the real auth-api user id from the CALLER'S OWN
// claims — the same id regardless of whether they authenticated via SSO or a local terminal/PIN
// JWT. That distinction is the reason this proxy exists: the embedded dialog used to POST
// straight to auth-api with the user's session token as a Bearer credential, which works for an
// SSO session (a real auth-api-signed JWT) but can NEVER work for a terminal/PIN session (signed
// with pos-api's own HMAC secret, issuer "pos-terminal") — auth-api has no key to verify a token
// it didn't sign, so every PIN-logged-in user got a hard "missing or invalid auth" with no code
// ever sent. Routing through pos-api's own RequireAnyAuth (which already accepts both token
// kinds) and forwarding S2S fixes both session kinds uniformly. The response status and body are
// relayed back unchanged so the UI sees the exact error/success shape auth-api itself returned.
//
// Deliberately named /auth/verify-email/*, NOT /auth/me/email/*: apiClient's 401 handler skips
// its refresh-and-retry for any URL containing "/auth/me", so keeping that substring out of this
// path is what lets an expired-but-refreshable token recover silently instead of forcing a logout.
func (h *PINAuthHandler) proxyEmailCode(w http.ResponseWriter, r *http.Request, action string) {
	if h.authURL == "" || h.internalKey == "" {
		jsonError(w, "email verification not configured", http.StatusServiceUnavailable)
		return
	}
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		jsonError(w, "invalid user_id in token", http.StatusBadRequest)
		return
	}

	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body == nil {
		body = map[string]any{}
	}
	// Send with the user's real tenant id so notifications-api can resolve tenant branding
	// (a nil tenant makes the tenant resolver fail and strips branding).
	if action == "send-code" {
		if tid, terr := parseTenantUUID(r); terr == nil {
			body["tenant_id"] = tid.String()
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	url := strings.TrimRight(h.authURL, "/") + "/api/v1/s2s/users/" + userID.String() + "/email/" + action
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		jsonError(w, "could not build request", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", h.internalKey)
	resp, err := h.http.Do(req)
	if err != nil {
		jsonError(w, "could not reach auth service", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// Global→POS role mapping lives in rbac.MapGlobalRolesToServiceRole so /auth/me and the
// permission middleware's role-mapped fallback always resolve identically.

// ── POST /{tenant}/pos/auth/pin/identify — PIN-first login (no user_id needed) ──
// The frontend sends only the PIN + outlet_id; we resolve the staff identity via
// pin_fast_hash index, then verify bcrypt before issuing a terminal JWT.

type identifyByPINInput struct {
	PIN      string `json:"pin"`
	OutletID string `json:"outlet_id"`
}

func (h *PINAuthHandler) IdentifyByPIN(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	var input identifyByPINInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.PIN == "" || input.OutletID == "" {
		jsonError(w, "pin and outlet_id are required", http.StatusBadRequest)
		return
	}

	if h.checkMaintenanceGate(w, r, tid, input.PIN, input.OutletID) {
		return
	}

	outletID, err := uuid.Parse(input.OutletID)
	if err != nil {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}

	// Verify the outlet belongs to this tenant before we consider admin-level bypass below —
	// otherwise an admin-level PIN could be replayed against an outlet_id from another tenant.
	if outletExists, oerr := h.client.Outlet.Query().
		Where(entoutlet.ID(outletID), entoutlet.TenantID(tid)).
		Exist(r.Context()); oerr != nil || !outletExists {
		jsonError(w, "invalid outlet_id", http.StatusBadRequest)
		return
	}

	// Scan active staff who can authenticate at this outlet and bcrypt-compare. PIN uniqueness
	// is per-outlet for ordinary staff, so we normally only compare staff assigned to this
	// outlet — but admin/manager (and equivalent) roles can log into ANY outlet in the tenant,
	// so they're included regardless of their StaffOutlet assignments.
	candidates, scanErr := h.client.StaffMember.Query().
		Where(
			entstaff.TenantID(tid),
			entstaff.IsActive(true),
			entstaff.PinHashNotNil(),
			entstaff.Or(
				entstaff.HasOutletsWith(entstaffoutlet.OutletID(outletID)),
				entstaff.RoleIn(adminLevelStaffRoles...),
			),
		).
		All(r.Context())
	if scanErr != nil {
		h.log.Error("pin identify: db error", zap.Error(scanErr))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	member := staffByPIN(candidates, tid, input.PIN)
	if member == nil {
		h.recordPINFailedAttempt(r.Context(), tid, nil, outletID, "pin_identify")
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	// Check lockout
	if member.PinLockedUntil != nil && time.Now().Before(*member.PinLockedUntil) {
		remaining := time.Until(*member.PinLockedUntil).Round(time.Second)
		jsonError(w, fmt.Sprintf("PIN locked. Try again in %s", remaining), http.StatusTooManyRequests)
		return
	}

	// Reset failed attempts on success, and keep the fingerprint staffByPIN looks at first.
	_ = h.client.StaffMember.UpdateOne(member).
		SetPinFailedAttempts(0).
		ClearPinLockedUntil().
		SetPinFastHash(pinFastHash(tid, member.UserID, input.PIN)).
		Exec(r.Context())

	// Issue terminal JWT — same shape as Login (carry subscription entitlements + bypass).
	subEnt, outletID := h.openSession(r.Context(), tid, member, outletID)
	token, permissions, err := issueTerminalJWT(member, tid, outletID, h.jwtSecret, h.client, r.Context(), subEnt)
	if err != nil {
		h.log.Error("failed to issue terminal JWT", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.recordPINSignIn(r.Context(), member, outletID, "pin_identify")

	outletUseCase := "hospitality"
	isHQ := false
	outlet, outletErr := h.client.Outlet.Get(r.Context(), outletID)
	if outletErr == nil && outlet.UseCase != nil {
		outletUseCase = *outlet.UseCase
		isHQ = outlet.IsHq
	}

	// pin_hash is returned ONLY here, to the device the staff member just authenticated on,
	// so it can be cached for offline PIN re-login. It is never exposed by the public staff
	// list (/auth/pin/profile). A 4-digit PIN's bcrypt hash is brute-forceable, so this trades
	// a little secrecy for offline capability — acceptable since exposure is limited to users
	// who have physically signed in on this terminal.
	pinHash := ""
	if member.PinHash != nil {
		pinHash = *member.PinHash
	}
	jsonOK(w, map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int((4 * time.Hour).Seconds()),
		"user": map[string]any{
			"user_id":         member.UserID.String(),
			"staff_id":        member.ID.String(),
			"name":            member.Name,
			"role":            member.Role,
			"tenant_id":       member.TenantID.String(),
			"outlet_id":       outletID.String(),
			"outlet_use_case": outletUseCase,
			"is_hq_user":      isHQ,
			// Server-authoritative permission set so pos-ui never falls back to the hardcoded
			// client role map (see the Login handler + issueTerminalJWT for the full rationale).
			"permissions":       permissions,
			"pin_hash":          pinHash,
			"is_platform_owner": subEnt.IsPlatformOwner,
		},
	})
}

// ── GET /{tenant}/pos/auth/pin/profile — return staff profiles for PIN selector ─
// Public. Used by pos-ui to keep the names in its offline PIN cache current. Returns only the
// opaque staff id, display name, initials, tenant id and has_pin: never the auth user id, the
// role or a PIN hash, because anyone can call it. The PIN login takes the staff id.
// When ?outlet_id= is provided, result is filtered to use-case-appropriate roles.
func (h *PINAuthHandler) StaffProfiles(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}

	q := h.client.StaffMember.Query().Where(entstaff.TenantID(tid), entstaff.IsActive(true))

	if outletIDStr := r.URL.Query().Get("outlet_id"); outletIDStr != "" {
		outletUUID, perr := uuid.Parse(outletIDStr)
		if perr != nil {
			jsonError(w, "invalid outlet_id", http.StatusBadRequest)
			return
		}
		scope, ok := h.outletStaffScope(r.Context(), tid, outletUUID)
		if !ok {
			jsonError(w, "outlet not found", http.StatusNotFound)
			return
		}
		q = q.Where(scope...)
	}

	p := pagination.Parse(r)
	total, _ := q.Clone().Count(r.Context())
	members, err := q.Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	type profile struct {
		StaffID  string `json:"staff_id"`
		Name     string `json:"name"`
		Initials string `json:"initials"`
		TenantID string `json:"tenant_id"`
		HasPIN   bool   `json:"has_pin"`
	}
	out := make([]profile, 0, len(members))
	for _, m := range members {
		out = append(out, profile{
			StaffID:  m.ID.String(),
			Name:     m.Name,
			Initials: staffInitials(m.Name),
			TenantID: m.TenantID.String(),
			HasPIN:   m.PinHash != nil,
		})
	}
	jsonOK(w, pagination.NewResponse(out, total, p))
}

// staffInitials is the picker's avatar text: the first letter of the first two words of the
// display name, upper case ("grace wanjiru njeri" gives "GW").
func staffInitials(name string) string {
	initials := make([]rune, 0, 2)
	for _, word := range strings.Fields(name) {
		initials = append(initials, []rune(word)[0])
		if len(initials) == 2 {
			break
		}
	}
	return strings.ToUpper(string(initials))
}

// recordPINFailure counts one wrong PIN atomically and locks the member once the count reaches
// maxFailedAttempts. The count is incremented in SQL (pin_failed_attempts + 1) and read back;
// writing back "value read earlier + 1" let a parallel burst of guesses (several terminals or
// replicas at once) count as a single attempt and never reach the lockout.
func (h *PINAuthHandler) recordPINFailure(ctx context.Context, member *ent.StaffMember) {
	updated, err := h.client.StaffMember.UpdateOneID(member.ID).AddPinFailedAttempts(1).Save(ctx)
	if err != nil {
		h.log.Warn("record PIN failure", zap.Error(err))
		return
	}
	if updated.PinFailedAttempts >= maxFailedAttempts && (updated.PinLockedUntil == nil || time.Now().After(*updated.PinLockedUntil)) {
		if err := h.client.StaffMember.UpdateOneID(member.ID).SetPinLockedUntil(time.Now().Add(lockoutDuration)).Exec(ctx); err == nil {
			h.log.Warn("PIN login locked after failed attempts",
				zap.String("user_id", member.UserID.String()), zap.Int("attempts", updated.PinFailedAttempts))
		}
	}
}

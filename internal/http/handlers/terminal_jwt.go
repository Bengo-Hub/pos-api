package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posrolev2"
	"github.com/bengobox/pos-service/internal/ent/posuserroleassignment"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/rbac"
	"github.com/bengobox/pos-service/internal/posrole"
)

// terminalIssuer is the iss claim of every token pos-api signs itself (PIN sessions).
const terminalIssuer = "pos-terminal"

// terminalClaims are embedded in short-lived JWTs issued to POS terminals after PIN login.
// Mirrors the SSO JWT shape so pos-ui can use the same claim parsing path AND so the
// subscription gate (SubscriptionGate / RequireFeature / CheckStructuralLimit) sees the
// same entitlements + bypass flags it would for an SSO session. Without these, every PIN
// session was treated as having zero features (→ 403 on feature-gated routes). Gating
// exemption comes from sub_exempt and the demo flag. is_platform_owner is set only for a
// platform admin signed in on the platform tenant, never from a tenant slug.
type terminalClaims struct {
	UserID        string   `json:"user_id"`
	TenantID      string   `json:"tenant_id"`
	TenantSlug    string   `json:"tenant_slug"`
	OutletID      string   `json:"outlet_id"`
	OutletIDs     []string `json:"outlet_ids,omitempty"` // a limited manager's outlets
	OutletCode    string   `json:"outlet_code"`
	OutletUseCase string   `json:"outlet_use_case"`
	IsHQUser      bool     `json:"is_hq_user"`
	Name          string   `json:"name"`
	Role          string   `json:"role"`
	Permissions   []string `json:"permissions"`
	// Subscription + bypass claims (mirror the shared authclient.Claims tags).
	IsPlatformOwner      bool           `json:"is_platform_owner,omitempty"`
	IsDemo               bool           `json:"is_demo,omitempty"`
	BillingMode          string         `json:"billing_mode,omitempty"`
	SubscriptionStatus   string         `json:"sub_status,omitempty"`
	SubscriptionFeatures []string       `json:"subscription_features,omitempty"`
	SubscriptionLimits   map[string]int `json:"sub_limits,omitempty"`
	// SubscriptionTier/SubscriptionExempt/AllowOverage/SubscriptionExpires were missing from the
	// terminal JWT even though the SSO path (auth-api EnrichTokenWithSubscription) has minted
	// them since v0.11.0 — a PIN session always resolved PlanTierOrder()=0 (no real plan code
	// matches the legacy name-based fallback), never got overage soft-cap, never got grace on an
	// expired-but-in-grace subscription, and an explicitly sub_exempt tenant (not demo/platform-
	// owner/service-charge) never bypassed gating on a terminal login.
	SubscriptionTier    int    `json:"sub_tier,omitempty"`
	SubscriptionExempt  bool   `json:"sub_exempt,omitempty"`
	AllowOverage        bool   `json:"sub_allow_overage,omitempty"`
	SubscriptionExpires *int64 `json:"sub_expires,omitempty"`
	// ActiveServiceTags mirrors the SSO JWT claim of the same name — feeds shared-auth-client's
	// RequireServiceAccess module gate. Missing here was the exact 2026-09-11 gap: SSO logins
	// carried it, PIN/terminal logins silently didn't, so a fresh SSO re-login "fixed" the
	// module-gate block while PIN re-logins kept failing.
	ActiveServiceTags []string `json:"active_service_tags,omitempty"`
	// SupportFeeStatus/SupportFeeDueAt mirror the SSO JWT claims of the same name — feed
	// shared-auth-client's RequireSupportFeeCurrentForMutations. Same rationale as
	// ActiveServiceTags: without minting these here too, a PIN session for a perpetual/
	// one-time-license tenant would be silently exempt from the support-fee gate regardless of
	// the tenant's real status.
	SupportFeeStatus string `json:"support_fee_status,omitempty"`
	SupportFeeDueAt  *int64 `json:"support_fee_due_at,omitempty"`
	// PlatformRepair marks the maintenance-window override session. It lets the token through
	// its own tenant's maintenance gate and nothing else (see RequireAnyAuth).
	PlatformRepair bool `json:"platform_repair,omitempty"`
	jwt.RegisteredClaims
}

// issueTerminalJWT signs a 4-hour HMAC-SHA256 JWT for terminal PIN sessions.
// It resolves permissions from the tenant's POSRoleV2 for the staff member's role
// and embeds outlet_use_case + is_hq_user so pos-ui can gate modules without an
// extra API round-trip. sessionOutletID is the outlet the terminal selected at login
// (may differ from member.OutletID which is the staff member's home outlet).
// terminalEntitlements carries the subscription snapshot + bypass flags resolved at PIN
// login so issueTerminalJWT can embed them. It is built by the Login handler (which has the
// subscriptions client); issueTerminalJWT stays decoupled from the HTTP layer.
type terminalEntitlements struct {
	TenantSlug      string
	OutletIDs       []string // from auth-api, see PINAuthHandler.openSession
	IsPlatformOwner bool
	IsDemo          bool
	BillingMode     string
	Status          string
	Features        []string
	Limits          map[string]int
	// See the matching doc comment on terminalClaims for why these matter.
	TierOrder    int
	Exempt       bool
	AllowOverage bool
	// ExpiresAtUnix is the subscription's current_period_end as a Unix timestamp, nil for a
	// perpetual (one-time) license — mirrors auth-api's EnrichTokenWithSubscription, which
	// omits sub_expires entirely for IsPerpetual subs so the gate treats them as never-expiring.
	ExpiresAtUnix     *int64
	ActiveServiceTags []string
	// SupportFeeStatus/SupportFeeDueAtUnix mirror ExpiresAtUnix's shape — resolved by the Login
	// handler from the subscriptions client's Entitlements.SupportFeeStatus/SupportFeeDueAt
	// (RFC3339 string parsed to Unix), nil when the tenant has no support-fee obligation.
	SupportFeeStatus    string
	SupportFeeDueAtUnix *int64
}

// issueTerminalJWT returns the signed token AND the resolved permission set it baked in, so the
// PIN-login handlers can echo permissions in the `user` response. That makes pos-ui's session
// server-authoritative from the FIRST render — without it, the login `user` object carried no
// permissions, the store started empty, and usePermissions fell back to the hardcoded client
// ROLE_PERMISSIONS[role] map (which still lists e.g. pos.payments.add for waiter) until a later
// /auth/me refresh landed — surfacing actions a tenant had removed (the "Settle Bill still shows
// for waiter" report).
func issueTerminalJWT(member *ent.StaffMember, tenantID uuid.UUID, sessionOutletID uuid.UUID, secret []byte, client *ent.Client, ctx context.Context, ent2 terminalEntitlements) (string, []string, error) {
	// A genuine resolution failure here MUST fail the login rather than mint a 4h JWT with a
	// silently-degraded (possibly empty) permission set baked in — see resolveEffectivePermissions.
	permissions, err := resolveEffectivePermissions(ctx, client, tenantID, member.UserID, member.Role, nil)
	if err != nil {
		return "", nil, fmt.Errorf("resolve permissions for terminal JWT: %w", err)
	}

	// Load outlet to include use_case and is_hq in terminal JWT claims
	outletCode := ""
	outletUseCase := "hospitality" // safe default
	isHQ := false
	outlet, err := client.Outlet.Get(ctx, sessionOutletID)
	if err == nil {
		outletCode = outlet.Code
		if outlet.UseCase != nil {
			outletUseCase = *outlet.UseCase
		}
		isHQ = outlet.IsHq
	}

	now := time.Now()
	claims := terminalClaims{
		UserID:               member.UserID.String(),
		TenantID:             tenantID.String(),
		TenantSlug:           ent2.TenantSlug,
		OutletID:             sessionOutletID.String(),
		OutletIDs:            ent2.OutletIDs,
		OutletCode:           outletCode,
		OutletUseCase:        outletUseCase,
		IsHQUser:             isHQ,
		Name:                 member.Name,
		Role:                 member.Role,
		Permissions:          permissions,
		IsPlatformOwner:      ent2.IsPlatformOwner,
		IsDemo:               ent2.IsDemo,
		BillingMode:          ent2.BillingMode,
		SubscriptionStatus:   ent2.Status,
		SubscriptionFeatures: ent2.Features,
		SubscriptionLimits:   ent2.Limits,
		SubscriptionTier:     ent2.TierOrder,
		SubscriptionExempt:   ent2.Exempt,
		AllowOverage:         ent2.AllowOverage,
		SubscriptionExpires:  ent2.ExpiresAtUnix,
		ActiveServiceTags:    ent2.ActiveServiceTags,
		SupportFeeStatus:     ent2.SupportFeeStatus,
		SupportFeeDueAt:      ent2.SupportFeeDueAtUnix,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   member.UserID.String(),
			Issuer:    terminalIssuer,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(4 * time.Hour)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, serr := token.SignedString(secret)
	if serr != nil {
		return "", nil, serr
	}
	return signed, permissions, nil
}

// issuePlatformRepairOverrideJWT signs a short-lived (1 hour, deliberately shorter than the
// normal 4h terminal session) terminal JWT for a platform engineer who entered the platform
// override PIN at a tenant's PIN pad while that tenant is inside a scheduled maintenance window
// (see checkMaintenanceGate in pin_auth.go). There is no StaffMember behind this session — the
// subject is a fresh random id — so Role is pinned to "admin" (the standard full-access POS role
// code) purely to give real RBAC permissions for the tenant's own resources.
//
// The token is scoped to tenantID. IsPlatformOwner stays false, because TenantV2 lets a platform
// owner act on every tenant and this token is earned with a short shared PIN. Instead:
//   - PlatformRepair lets it past this tenant's maintenance gate only,
//   - SubscriptionExempt lets it past subscription, service-access and support-fee gating,
//     which TenantV2 already confines to this tenant.
func issuePlatformRepairOverrideJWT(tenantID uuid.UUID, tenantSlug string, outletID uuid.UUID, secret []byte, client *ent.Client, ctx context.Context) (string, []string, error) {
	permissions, err := resolveRolePermissions(ctx, client, tenantID, "admin")
	if err != nil {
		return "", nil, fmt.Errorf("resolve admin permissions for platform repair override: %w", err)
	}

	outletCode := ""
	outletUseCase := "hospitality"
	isHQ := false
	if outlet, oerr := client.Outlet.Get(ctx, outletID); oerr == nil {
		outletCode = outlet.Code
		if outlet.UseCase != nil {
			outletUseCase = *outlet.UseCase
		}
		isHQ = outlet.IsHq
	}

	sessionUserID := uuid.New()
	now := time.Now()
	claims := terminalClaims{
		UserID:             sessionUserID.String(),
		TenantID:           tenantID.String(),
		TenantSlug:         tenantSlug,
		OutletID:           outletID.String(),
		OutletCode:         outletCode,
		OutletUseCase:      outletUseCase,
		IsHQUser:           isHQ,
		Name:               "Platform Repair Access",
		Role:               "admin",
		Permissions:        permissions,
		IsPlatformOwner:    false,
		SubscriptionExempt: true,
		PlatformRepair:     true,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   sessionUserID.String(),
			Issuer:    terminalIssuer,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(1 * time.Hour)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, serr := token.SignedString(secret)
	if serr != nil {
		return "", nil, serr
	}
	return signed, permissions, nil
}

// validateTerminalJWT parses and validates an HMAC-signed terminal JWT.
func validateTerminalJWT(tokenStr string, secret []byte) (*terminalClaims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &terminalClaims{}, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return secret, nil
	})
	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(*terminalClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid terminal JWT")
	}
	if claims.Issuer != terminalIssuer {
		return nil, fmt.Errorf("not a terminal JWT")
	}
	return claims, nil
}

// terminalToAuthClaims converts a terminal JWT's claims into the shared authclient.Claims
// format so downstream middleware (TenantV2, SubscriptionGate, RBAC) can use them uniformly.
func terminalToAuthClaims(tc *terminalClaims) *authclient.Claims {
	return &authclient.Claims{
		TenantID:      tc.TenantID,
		TenantSlug:    tc.TenantSlug,
		OutletID:      tc.OutletID,
		OutletIDs:     tc.OutletIDs,
		OutletCode:    tc.OutletCode,
		OutletUseCase: tc.OutletUseCase,
		IsHQUser:      tc.IsHQUser,
		Roles:         []string{tc.Role},
		Permissions:   tc.Permissions,
		// Carry the subscription snapshot + bypass flags so RequireFeature /
		// CheckStructuralLimit / SubscriptionGate treat a PIN session exactly like an SSO
		// session. IsPlatformOwner is true only when sessionEntitlements granted it on the
		// platform tenant; the repair token never carries it.
		IsPlatformOwner:      tc.IsPlatformOwner,
		IsDemo:               tc.IsDemo,
		BillingMode:          tc.BillingMode,
		SubscriptionStatus:   tc.SubscriptionStatus,
		SubscriptionFeatures: tc.SubscriptionFeatures,
		SubscriptionLimits:   tc.SubscriptionLimits,
		SubscriptionTier:     tc.SubscriptionTier,
		SubscriptionExempt:   tc.SubscriptionExempt,
		AllowOverage:         tc.AllowOverage,
		SubscriptionExpires:  tc.SubscriptionExpires,
		ActiveServiceTags:    tc.ActiveServiceTags,
		SupportFeeStatus:     tc.SupportFeeStatus,
		SupportFeeDueAt:      tc.SupportFeeDueAt,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: tc.Subject,
			Issuer:  tc.Issuer,
		},
	}
}

// RequireAnyAuth returns a middleware that accepts either a terminal PIN JWT (HMAC-SHA256
// signed by pos-api) or a standard SSO JWT. Terminal JWTs are validated first; if they
// fail, the request falls through to the standard RequireAuth middleware.
func (h *PINAuthHandler) RequireAnyAuth(ssoAuth *authclient.AuthMiddleware) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Browser WebSocket / EventSource clients cannot set the Authorization
			// header, so streaming endpoints pass the token as ?access_token=.
			// Promote it into the header so both auth paths below work unchanged.
			if r.Header.Get("Authorization") == "" {
				if qt := r.URL.Query().Get("access_token"); qt != "" {
					r.Header.Set("Authorization", "Bearer "+qt)
				}
			}
			authHeader := r.Header.Get("Authorization")
			if strings.HasPrefix(authHeader, "Bearer ") {
				tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
				if tc, err := validateTerminalJWT(tokenStr, h.jwtSecret); err == nil {
					ctx := authclient.ContextWithClaims(r.Context(), terminalToAuthClaims(tc))
					if tc.PlatformRepair {
						ctx = outletmw.WithPlatformRepair(ctx, tc.TenantID)
					}
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
			// Not a valid terminal JWT — delegate to SSO auth
			if ssoAuth != nil {
				ssoAuth.RequireAuth(next).ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// OptionalAnyAuth is RequireAnyAuth for a public route: a request with no token goes through
// unauthenticated, a request with a token must pass RequireAnyAuth. Handlers then tell a signed
// in caller from a public one by the claims in the context.
func (h *PINAuthHandler) OptionalAnyAuth(ssoAuth *authclient.AuthMiddleware) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		withAuth := h.RequireAnyAuth(ssoAuth)(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" && r.URL.Query().Get("access_token") == "" {
				next.ServeHTTP(w, r)
				return
			}
			withAuth.ServeHTTP(w, r)
		})
	}
}

// resolveEffectivePermissions returns the UNION of every permission source a principal holds:
//  1. the staff/system role's grants (StaffMember.Role, or the mapped global role for SSO
//     users with no staff record) — resolveRolePermissions;
//  2. per-user POSUserRoleAssignment rows — the CUSTOM roles a tenant admin creates and
//     assigns via the permission-matrix UI. These were previously ignored by /auth/me and
//     the terminal JWT, so a user holding only a custom role surfaced ZERO permissions and
//     the UI collapsed to dashboard-only even though the role carried full grants;
//  3. tenant/custom POS roles whose role_code matches a raw global JWT role name — covers
//     custom roles assigned on the auth side that the fixed global→POS mapping can't know.
//
// resolveEffectivePermissions returns (permissions, err). err is non-nil ONLY when a genuine
// query failure occurred somewhere in the resolution chain (DB error/timeout/connection issue) —
// NEVER when a role simply doesn't exist or a user has no assignments (those are legitimate empty
// contributions, not failures). This distinction matters: callers embed the result directly in a
// 4h terminal JWT (issueTerminalJWT) and serve it from /auth/me, which pos-ui's
// refreshServicePermissions polls every 60s and trusts as authoritative. Before this fix, EVERY
// underlying query here silently swallowed its error into "contribute nothing" — so a transient
// DB hiccup (pool exhaustion, a slow query, a pod restart mid-request) produced a 200 OK with a
// degraded-toward-empty permission set, indistinguishable from "this role genuinely has zero
// grants." That masked-as-legitimate empty response was the root cause of a 2026-07-19 fleet-wide
// waiter lockout once the client started trusting an empty array outright. Callers MUST treat a
// non-nil err as "resolution unavailable right now" (503/no-op-keep-current), never as "empty".
func resolveEffectivePermissions(ctx context.Context, client *ent.Client, tenantID, userID uuid.UUID, roleCode string, globalRoles []string) ([]string, error) {
	set := map[string]struct{}{}
	add := func(codes []string) {
		for _, c := range codes {
			set[c] = struct{}{}
		}
	}

	baseCodes, err := resolveRolePermissions(ctx, client, tenantID, roleCode)
	if err != nil {
		return nil, fmt.Errorf("resolve base role %q permissions: %w", roleCode, err)
	}
	add(baseCodes)

	// Per-user assignments → their roles' grants (custom roles included).
	if userID != uuid.Nil {
		roleIDs, err := client.POSUserRoleAssignment.Query().
			Where(
				posuserroleassignment.TenantID(tenantID),
				posuserroleassignment.UserID(userID),
			).
			Select(posuserroleassignment.FieldRoleID).
			Strings(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve user role assignments: %w", err)
		}
		if len(roleIDs) > 0 {
			ids := make([]uuid.UUID, 0, len(roleIDs))
			for _, s := range roleIDs {
				if id, perr := uuid.Parse(s); perr == nil {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				// Only shared roles and this tenant's own count: an assignment naming another
				// tenant's role (whose permissions that tenant controls) grants nothing here.
				roles, rerr := client.POSRoleV2.Query().
					Where(posrolev2.IDIn(ids...), rbac.RoleInTenantScope(tenantID)).
					WithPermissions().
					All(ctx)
				if rerr != nil {
					return nil, fmt.Errorf("resolve assigned roles: %w", rerr)
				}
				for _, role := range roles {
					for _, p := range role.Edges.Permissions {
						set[p.PermissionCode] = struct{}{}
					}
				}
			}
		}
	}

	// Raw global role names that ARE a POS role code (tenant custom or shared).
	for _, gr := range globalRoles {
		// Self-service roles (customer, student, parent, driver) are never read as POS role codes: anyone
		// can take them at sign-up, so a tenant role of that name must not reach them.
		if gr == "" || gr == roleCode || posrole.IsSelfServiceRole(gr) {
			continue
		}
		codes, err := resolveRolePermissions(ctx, client, tenantID, gr)
		if err != nil {
			return nil, fmt.Errorf("resolve global-role-as-pos-role %q permissions: %w", gr, err)
		}
		add(codes)
	}

	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	return out, nil
}

// resolveAssignedRoleCodes returns the role codes a user holds via POSUserRoleAssignment
// rows (system + custom roles) — surfaced on /auth/me so the UI can show what's assigned.
func resolveAssignedRoleCodes(ctx context.Context, client *ent.Client, tenantID, userID uuid.UUID) []string {
	codes := []string{}
	if userID == uuid.Nil {
		return codes
	}
	roleIDs, err := client.POSUserRoleAssignment.Query().
		Where(
			posuserroleassignment.TenantID(tenantID),
			posuserroleassignment.UserID(userID),
		).
		Select(posuserroleassignment.FieldRoleID).
		Strings(ctx)
	if err != nil || len(roleIDs) == 0 {
		return codes
	}
	ids := make([]uuid.UUID, 0, len(roleIDs))
	for _, s := range roleIDs {
		if id, perr := uuid.Parse(s); perr == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return codes
	}
	roles, err := client.POSRoleV2.Query().Where(posrolev2.IDIn(ids...), rbac.RoleInTenantScope(tenantID)).All(ctx)
	if err != nil {
		return codes
	}
	for _, ro := range roles {
		codes = append(codes, ro.RoleCode)
	}
	return codes
}

// resolveRolePermissions looks up the POSRoleV2 for the given roleCode and returns its permission
// codes. Roles are platform-wide (shared): it matches the shared global/system role (tenant_id NULL)
// OR a tenant-specific custom role of the same code, preferring the tenant-specific override when both
// exist. Returns (nil, err) ONLY on a genuine query failure. A role that legitimately doesn't exist
// (zero rows, no error) returns ([]string{}, nil) — that empty result is valid data, not a failure,
// and callers must not conflate the two (see resolveEffectivePermissions doc comment).
func resolveRolePermissions(ctx context.Context, client *ent.Client, tenantID uuid.UUID, roleCode string) ([]string, error) {
	roles, err := client.POSRoleV2.Query().
		Where(
			posrolev2.RoleCode(roleCode),
			posrolev2.Or(
				posrolev2.TenantID(tenantID),
				posrolev2.TenantIDIsNil(),
			),
		).
		WithPermissions().
		All(ctx)
	if err != nil {
		return nil, err
	}
	if len(roles) == 0 {
		// Role not found — legitimate empty, not an error.
		return []string{}, nil
	}

	// Prefer the tenant-specific override; otherwise use the shared global role.
	role := roles[0]
	for _, r := range roles {
		if r.TenantID != nil {
			role = r
			break
		}
	}

	codes := make([]string, 0, len(role.Edges.Permissions))
	for _, p := range role.Edges.Permissions {
		codes = append(codes, p.PermissionCode)
	}
	return codes, nil
}

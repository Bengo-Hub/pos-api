package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/Bengo-Hub/httpware/recap"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"github.com/bengobox/pos-service/internal/modules/yearrecap"
	"github.com/bengobox/pos-service/internal/platform/subscriptions"
)

// busyRetryAfter is how long a client waits before asking again after a 202 or a busy 503.
const busyRetryAfter = "10"

// RecapHandler serves the Year in Review: the business, an outlet, the signed-in cashier and
// the launcher banner for the tenant's staff, and one customer's year for MarketFlow.
type RecapHandler struct {
	log  *zap.Logger
	svc  *yearrecap.Service
	rbac outletmw.PermissionChecker
}

// NewRecapHandler builds the handler.
func NewRecapHandler(log *zap.Logger, svc *yearrecap.Service, rbac outletmw.PermissionChecker) *RecapHandler {
	return &RecapHandler{log: log.Named("recap"), svc: svc, rbac: rbac}
}

// RegisterRoutes mounts the staff routes on the tenant's /pos group, behind the year_recap plan
// feature (on every plan; gating-exempt tokens pass). The business and outlet recap need the
// reports permission; /recap/me and /recap/launcher are open to any signed-in staff member, who
// sees only their own year unless they hold that permission. Refresh checks per scope: the
// business or an outlet needs the reports permission, a staff member's own year does not.
func (h *RecapHandler) RegisterRoutes(pos chi.Router) {
	reportsView := outletmw.RequireServicePermission(h.rbac, "pos.reports.view", "pos.reports.manage")
	pos.Group(func(g chi.Router) {
		g.Use(subscriptions.RequireFeature(subscriptions.FeatureYearRecap))
		g.With(reportsView).Get("/recap", h.Get)
		g.Post("/recap/refresh", h.Refresh)
		g.Get("/recap/me", h.Me)
		g.Get("/recap/launcher", h.Launcher)
	})
}

func (h *RecapHandler) canSeeBusiness(r *http.Request) bool {
	return outletmw.HasServicePermission(r, h.rbac, "pos.reports.view", "pos.reports.manage")
}

// year reads ?year=, defaulting to the year in season, else the running year.
func (h *RecapHandler) year(r *http.Request, tenantID uuid.UUID) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("year"))
	if raw == "" {
		return h.svc.DefaultYear(r.Context(), tenantID), true
	}
	y, err := strconv.Atoi(raw)
	return y, err == nil && y >= 2000 && y <= 9999
}

// scopeOf resolves the scope and subject of a business or outlet request. A caller who may not
// see every outlet always gets their own outlet's year, never the whole business.
func (h *RecapHandler) scopeOf(r *http.Request, raw string) (recap.Scope, uuid.UUID, bool) {
	switch raw {
	case "", string(recap.ScopeBusiness):
		if outletmw.CanAccessAllOutlets(r) {
			return recap.ScopeBusiness, uuid.Nil, true
		}
	case string(recap.ScopeOutlet):
	default:
		return "", uuid.Nil, false
	}
	oid := outletmw.RequestOutletScope(r)
	if oid == nil || *oid == uuid.Nil {
		return "", uuid.Nil, false
	}
	return recap.ScopeOutlet, *oid, true
}

func (h *RecapHandler) scoped(r *http.Request, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) (*recap.Recap, error) {
	if scope == recap.ScopeOutlet {
		return h.svc.Outlet(r.Context(), tenantID, subject, year)
	}
	return h.svc.Business(r.Context(), tenantID, year)
}

// Get handles GET /{tenantID}/pos/recap?year=&scope=business|outlet&outlet_id=
// 200 with the recap (null when the year is not open), 202 {"status":"computing"} while a
// cold year is still being computed.
func (h *RecapHandler) Get(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	year, ok := h.year(r, tid)
	if !ok {
		jsonErrorWithCode(w, "invalid year", "invalid_year", http.StatusBadRequest)
		return
	}
	scope, subject, ok := h.scopeOf(r, r.URL.Query().Get("scope"))
	if !ok {
		jsonErrorWithCode(w, "scope must be business, or outlet with an outlet you can see", "invalid_scope", http.StatusBadRequest)
		return
	}
	out, err := h.scoped(r, tid, scope, subject, year)
	h.respond(w, tid, year, out, err)
}

// Me handles GET /{tenantID}/pos/recap/me?year= : the signed-in cashier's own year.
func (h *RecapHandler) Me(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	uid, ok := subjectOf(r)
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	year, ok := h.year(r, tid)
	if !ok {
		jsonErrorWithCode(w, "invalid year", "invalid_year", http.StatusBadRequest)
		return
	}
	out, err := h.svc.Staff(r.Context(), tid, uid, year)
	h.respond(w, tid, year, out, err)
}

// Launcher handles GET /{tenantID}/pos/recap/launcher : the recap the banner promotes now. A
// caller with the reports permission gets the business (or their outlet's) year, anyone else
// their own year; 204 outside the season.
func (h *RecapHandler) Launcher(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	year, ok := h.svc.LauncherYear(r.Context(), tid)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var out *recap.Recap
	if h.canSeeBusiness(r) {
		scope, subject, ok := h.scopeOf(r, "")
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		out, err = h.scoped(r, tid, scope, subject, year)
	} else {
		uid, ok := subjectOf(r)
		if !ok {
			jsonError(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		out, err = h.svc.Staff(r.Context(), tid, uid, year)
	}
	if err == nil && out == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.respond(w, tid, year, out, err)
}

// refreshRequest is the refresh body. Each field falls back to the query string (?year=,
// ?scope=, ?outlet_id=) when the body leaves it out.
type refreshRequest struct {
	Year     int    `json:"year"`
	Scope    string `json:"scope"`
	OutletID string `json:"outlet_id"`
}

// Refresh handles POST /{tenantID}/pos/recap/refresh {year, scope: business|outlet|staff,
// outlet_id?}: it drops the cached recap (202 computing), or answers 429 with Retry-After inside
// the refresh cooldown. Staff refreshes only the caller's own year.
func (h *RecapHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var body refreshRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			jsonErrorWithCode(w, "invalid refresh body", "invalid_body", http.StatusBadRequest)
			return
		}
	}
	q := r.URL.Query()
	if body.Scope == "" {
		body.Scope = strings.TrimSpace(q.Get("scope"))
	}
	year := body.Year
	if year == 0 {
		var ok bool
		if year, ok = h.year(r, tid); !ok {
			jsonErrorWithCode(w, "invalid year", "invalid_year", http.StatusBadRequest)
			return
		}
	}
	if year < 2000 || year > 9999 {
		jsonErrorWithCode(w, "invalid year", "invalid_year", http.StatusBadRequest)
		return
	}

	var scope recap.Scope
	var subject uuid.UUID
	if body.Scope == string(recap.ScopeStaff) {
		uid, ok := subjectOf(r)
		if !ok {
			jsonError(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		scope, subject = recap.ScopeStaff, uid
	} else {
		if !h.canSeeBusiness(r) {
			jsonErrorWithCode(w, "you can refresh only your own year", "forbidden", http.StatusForbidden)
			return
		}
		if body.OutletID != "" {
			// RequestOutletScope reads ?outlet_id= and checks the caller may see that outlet.
			q.Set("outlet_id", body.OutletID)
			r.URL.RawQuery = q.Encode()
		}
		var ok bool
		if scope, subject, ok = h.scopeOf(r, body.Scope); !ok {
			jsonErrorWithCode(w, "scope must be business, outlet with an outlet you can see, or staff", "invalid_scope", http.StatusBadRequest)
			return
		}
	}
	wait, err := h.svc.Refresh(r.Context(), tid, scope, subject, year)
	if errors.Is(err, yearrecap.ErrRefreshTooSoon) {
		secs := int(math.Ceil(wait.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		respondJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "the recap was refreshed a moment ago; try again shortly",
			"code":                "recap_refresh_cooldown",
			"retry_after_seconds": secs,
		})
		return
	}
	if err != nil {
		h.log.Error("recap refresh failed", zap.String("tenant_id", tid.String()), zap.Error(err))
		jsonError(w, "the recap could not be refreshed", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
}

// S2SCustomer handles GET /api/v1/{tenantID}/s2s/recap/customer?crm_contact_id=&year=
// (X-API-Key): one CRM contact's year at this business, for MarketFlow's customer recap. 204
// when the year is not open or the contact is under min_customer_visits. Never cached.
func (h *RecapHandler) S2SCustomer(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		jsonError(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	contactID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("crm_contact_id")))
	if err != nil || contactID == uuid.Nil {
		jsonErrorWithCode(w, "crm_contact_id is required", "invalid_contact_id", http.StatusBadRequest)
		return
	}
	year, err := strconv.Atoi(r.URL.Query().Get("year"))
	if err != nil || year < 2000 || year > 9999 {
		jsonErrorWithCode(w, "a valid year is required", "invalid_year", http.StatusBadRequest)
		return
	}
	out, err := h.svc.Customer(r.Context(), tid, contactID, year)
	h.respondS2S(w, tid, "customer", out, err)
}

// S2SBusiness handles GET /api/v1/{tenantID}/s2s/recap/business?year= (X-API-Key): the
// business's POS year for MarketFlow's combined business page, the same recap the owner sees
// here. 204 when the year is not open, 503 with Retry-After while a cold year is computed.
func (h *RecapHandler) S2SBusiness(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		jsonError(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	year, err := strconv.Atoi(r.URL.Query().Get("year"))
	if err != nil || year < 2000 || year > 9999 {
		jsonErrorWithCode(w, "a valid year is required", "invalid_year", http.StatusBadRequest)
		return
	}
	out, err := h.svc.Business(r.Context(), tid, year)
	h.respondS2S(w, tid, "business", out, err)
}

// respondS2S writes a MarketFlow answer: 200 with the recap, 204 when there is none, 503 with
// Retry-After while busy (MarketFlow's client backs off on 5xx), 500 on a failure.
func (h *RecapHandler) respondS2S(w http.ResponseWriter, tid uuid.UUID, what string, out *recap.Recap, err error) {
	switch {
	case errors.Is(err, yearrecap.ErrBusy):
		w.Header().Set("Retry-After", busyRetryAfter)
		jsonErrorWithCode(w, "the "+what+" recap is busy; try again shortly", "recap_busy", http.StatusServiceUnavailable)
	case err != nil:
		h.log.Error(what+" recap failed", zap.String("tenant_id", tid.String()), zap.Error(err))
		jsonError(w, "the "+what+" recap could not be computed", http.StatusInternalServerError)
	case out == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		respondJSON(w, http.StatusOK, out)
	}
}

// respond writes a staff recap answer: 200 with the recap (null when not open), 202 while it
// is still being computed, 500 on a failure (logged loudly).
func (h *RecapHandler) respond(w http.ResponseWriter, tid uuid.UUID, year int, out *recap.Recap, err error) {
	switch {
	case errors.Is(err, yearrecap.ErrBusy):
		w.Header().Set("Retry-After", busyRetryAfter)
		respondJSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
	case err != nil:
		h.log.Error("year recap failed", zap.String("tenant_id", tid.String()), zap.Int("year", year), zap.Error(err))
		jsonError(w, "the year recap could not be computed", http.StatusInternalServerError)
	default:
		respondJSON(w, http.StatusOK, out)
	}
}

// subjectOf is the signed-in user's id (orders and till sessions carry the same id).
func subjectOf(r *http.Request) (uuid.UUID, bool) {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil {
		return uuid.Nil, false
	}
	uid, err := uuid.Parse(claims.Subject)
	return uid, err == nil && uid != uuid.Nil
}

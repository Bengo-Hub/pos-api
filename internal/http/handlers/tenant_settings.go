package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

// TenantSettingsHandler lets a tenant view, customise and reset the platform-default settings in
// tenantconfig (cashier limits, approval ladder, paybill account reference, off-system receipts).
// Customise stores the fields the tenant changed; reset deletes them so the platform applies again.
type TenantSettingsHandler struct {
	log    *zap.Logger
	client *ent.Client
	audit  *audit.Service
}

// NewTenantSettingsHandler builds the handler; auditSvc may be nil.
func NewTenantSettingsHandler(log *zap.Logger, client *ent.Client, auditSvc *audit.Service) *TenantSettingsHandler {
	return &TenantSettingsHandler{log: log, client: client, audit: auditSvc}
}

// RegisterRoutes mounts the routes on the tenant's /pos group.
func (h *TenantSettingsHandler) RegisterRoutes(pos chi.Router) {
	pos.Get("/tenant-settings", h.List)
	pos.Get("/tenant-settings/{key}", h.Get)
	pos.Put("/tenant-settings/{key}", h.Put)
	pos.Delete("/tenant-settings/{key}", h.Reset)
}

// List handles GET /{tenant}/pos/tenant-settings. Every signed-in user may read the settings
// (the till needs its limits); changing them needs pos.config.manage.
func (h *TenantSettingsHandler) List(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	out := make([]tenantconfig.Resolved, 0, len(tenantconfig.Keys()))
	for _, key := range tenantconfig.Keys() {
		res, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
		if err != nil {
			// The others are still worth showing.
			h.log.Warn("tenant settings: resolve", zap.String("key", key), zap.Error(err))
			continue
		}
		out = append(out, res)
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": out})
}

// fail answers a tenantconfig error.
func (h *TenantSettingsHandler) fail(w http.ResponseWriter, key string, err error) {
	switch {
	case errors.Is(err, tenantconfig.ErrUnknownKey):
		jsonError(w, "unknown setting", http.StatusNotFound)
	case errors.Is(err, tenantconfig.ErrInvalid):
		jsonError(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		h.log.Error("tenant settings", zap.String("key", key), zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
	}
}

// Get handles GET /{tenant}/pos/tenant-settings/{key}.
func (h *TenantSettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	key := chi.URLParam(r, "key")
	res, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err != nil {
		h.fail(w, key, err)
		return
	}
	respondJSON(w, http.StatusOK, res)
}

// Put handles PUT /{tenant}/pos/tenant-settings/{key} with the JSON object as the body: the whole
// setting or only the fields to change. Only what differs from the platform is stored. Changing
// the approval ladder or cashier limits is a rule change and is audited before/after.
func (h *TenantSettingsHandler) Put(w http.ResponseWriter, r *http.Request) {
	if !requireConfigPermission(w, r, true) {
		return
	}
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	key := chi.URLParam(r, "key")
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil || !json.Valid(body) {
		jsonError(w, "body must be the JSON value", http.StatusBadRequest)
		return
	}
	before, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err != nil {
		h.fail(w, key, err)
		return
	}
	if err := tenantconfig.Customise(r.Context(), h.client, tid, key, body); err != nil {
		h.fail(w, key, err)
		return
	}
	after, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err != nil {
		h.fail(w, key, err)
		return
	}
	h.record(r, tid, "settings.customised", key, before.Value, after.Value)
	respondJSON(w, http.StatusOK, after)
}

// Reset handles DELETE /{tenant}/pos/tenant-settings/{key}: the tenant row is deleted and the
// platform default applies again.
func (h *TenantSettingsHandler) Reset(w http.ResponseWriter, r *http.Request) {
	if !requireConfigPermission(w, r, true) {
		return
	}
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	key := chi.URLParam(r, "key")
	// A row that cannot be read is a reason to reset it, so the state before is optional here.
	before, _ := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err := tenantconfig.Reset(r.Context(), h.client, tid, key); err != nil {
		h.fail(w, key, err)
		return
	}
	after, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err != nil {
		h.fail(w, key, err)
		return
	}
	h.record(r, tid, "settings.reset", key, before.Value, after.Value)
	respondJSON(w, http.StatusOK, after)
}

func (h *TenantSettingsHandler) record(r *http.Request, tid uuid.UUID, action, key string, before, after json.RawMessage) {
	if h.audit == nil {
		return
	}
	userID, _ := callerID(r)
	var b, a map[string]any
	_ = json.Unmarshal(before, &b)
	_ = json.Unmarshal(after, &a)
	h.audit.Record(r.Context(), audit.Entry{
		TenantID: tid, ActorUserID: userID, Action: action, EntityType: "tenant_setting", EntityID: key,
		Before: b, After: a,
	})
}

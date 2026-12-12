package handlers

import (
	"encoding/json"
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
// Customise writes the tenant's own row; reset deletes it so the platform default applies again.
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
			h.log.Warn("tenant settings: resolve", zap.String("key", key), zap.Error(err))
		}
		out = append(out, res)
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": out})
}

// Get handles GET /{tenant}/pos/tenant-settings/{key}.
func (h *TenantSettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	key := chi.URLParam(r, "key")
	if _, ok := tenantconfig.Lookup(key); !ok {
		jsonError(w, "unknown setting", http.StatusNotFound)
		return
	}
	res, err := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, res)
}

// Put handles PUT /{tenant}/pos/tenant-settings/{key} with the whole JSON value as the body.
// Changing the approval ladder or cashier limits is a rule change and is audited before/after.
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
	if _, ok := tenantconfig.Lookup(key); !ok {
		jsonError(w, "unknown setting", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil || !json.Valid(body) {
		jsonError(w, "body must be the JSON value", http.StatusBadRequest)
		return
	}
	if msg := validateTenantSetting(key, body); msg != "" {
		jsonError(w, msg, http.StatusUnprocessableEntity)
		return
	}
	before, _ := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err := tenantconfig.Customise(r.Context(), h.client, tid, key, body); err != nil {
		h.log.Error("tenant settings: customise", zap.String("key", key), zap.Error(err))
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	after, _ := tenantconfig.Resolve(r.Context(), h.client, tid, key)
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
	if _, ok := tenantconfig.Lookup(key); !ok {
		jsonError(w, "unknown setting", http.StatusNotFound)
		return
	}
	before, _ := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	if err := tenantconfig.Reset(r.Context(), h.client, tid, key); err != nil {
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	after, _ := tenantconfig.Resolve(r.Context(), h.client, tid, key)
	h.record(r, tid, "settings.reset", key, before.Value, after.Value)
	respondJSON(w, http.StatusOK, after)
}

// validateTenantSetting decodes the value into its type and checks the rules that would otherwise
// fail later at the till.
func validateTenantSetting(key string, body []byte) string {
	switch key {
	case tenantconfig.KeyC2BAccountRef:
		c := tenantconfig.DefaultC2BAccountRef()
		if err := json.Unmarshal(body, &c); err != nil {
			return "invalid paybill account reference setting"
		}
		if _, err := c.Reference("000001", "HQ"); err != nil {
			return err.Error()
		}
	case tenantconfig.KeyApprovalLadder:
		l := tenantconfig.DefaultApprovalLadder()
		if err := json.Unmarshal(body, &l); err != nil {
			return "invalid approval ladder"
		}
		known := map[string]bool{}
		for _, lv := range l.Levels {
			if lv.Key == "" || len(lv.Roles) == 0 {
				return "every ladder level needs a key and at least one role"
			}
			known[lv.Key] = true
		}
		for _, rule := range l.Rules {
			for _, lv := range rule.Levels {
				if !known[lv] {
					return "rule for " + rule.Action + " names an unknown level " + lv
				}
			}
		}
		if l.OwnerLevel != "" && !known[l.OwnerLevel] {
			return "owner level must be one of the ladder levels"
		}
	case tenantconfig.KeyCashierLimits:
		c := tenantconfig.DefaultCashierLimits()
		if err := json.Unmarshal(body, &c); err != nil {
			return "invalid cashier limits"
		}
	case tenantconfig.KeyOffSystemReceipts:
		c := tenantconfig.DefaultOffSystemReceipts()
		if err := json.Unmarshal(body, &c); err != nil {
			return "invalid off-system receipt setting"
		}
	}
	return ""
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

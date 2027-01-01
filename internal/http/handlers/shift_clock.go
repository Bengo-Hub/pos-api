package handlers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posdevice"
	"github.com/bengobox/pos-service/internal/platform/clientinfo"
	"github.com/bengobox/pos-service/internal/platform/erp"
)

// For companies with ERP a shift on the till also clocks the person in and out. The POS opens in
// any browser, so the ERP counts it only on one of the outlet's own tills or inside the workplace's
// fence. This file says which browsers are own tills, asks the ERP what a shift would do and passes
// the place on with the shift event.

// clientAtOutletKey marks a browser in metadata.clients that stays at the outlet. A manager sets it.
const clientAtOutletKey = "at_outlet"

// clockCheckTimeout is how long starting or ending a shift waits for the ERP's answer.
const clockCheckTimeout = 4 * time.Second

// shiftLocation is where the browser says it is. It is passed on to the ERP and not kept here.
type shiftLocation struct {
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	AccuracyM float64 `json:"accuracy_m"`
}

// usable reports whether it is a position on earth; 0,0 is what a broken sensor sends.
func (l *shiftLocation) usable() bool {
	return l != nil && math.Abs(l.Lat) <= 90 && math.Abs(l.Lng) <= 180 && (l.Lat != 0 || l.Lng != 0)
}

// tillChecker asks the ERP what a shift means for somebody's attendance (erp.Client).
type tillChecker interface {
	Enabled() bool
	TillCheck(ctx context.Context, tenantID string, req erp.TillCheckRequest) (*erp.TillCheck, error)
}

// SetTillChecker wires the ERP's answer into the shift screens.
func (h *DeviceHandler) SetTillChecker(c tillChecker) { h.tills = c }

// SetAuditService records who marked which browser as an own till.
func (h *DeviceHandler) SetAuditService(s *audit.Service) { h.audit = s }

// ownTill reports whether the request comes from a browser that stays at the device's outlet.
func ownTill(ctx context.Context, dev *ent.POSDevice) bool {
	info, ok := clientinfo.FromContext(ctx)
	if !ok || info.ClientID == "" || dev == nil {
		return false
	}
	clients, _ := dev.Metadata[deviceClientsKey].(map[string]any)
	entry, _ := clients[info.ClientID].(map[string]any)
	return isAtOutlet(entry)
}

func isAtOutlet(entry map[string]any) bool {
	at, _ := entry[clientAtOutletKey].(bool)
	return at
}

// shiftEvent is the payload of pos.shift.opened and pos.shift.closed.
func shiftEvent(ctx context.Context, session *ent.POSDeviceSession, dev *ent.POSDevice, ended bool, loc *shiftLocation) map[string]any {
	at := session.OpenedAt
	if ended && session.ClosedAt != nil {
		at = *session.ClosedAt
	}
	data := map[string]any{
		"session_id": session.ID.String(),
		"user_id":    session.UserID.String(),
		"at":         at.UTC().Format(time.RFC3339Nano),
		"own_till":   ownTill(ctx, dev),
	}
	if loc.usable() {
		data["location"] = map[string]any{"lat": loc.Lat, "lng": loc.Lng, "accuracy_m": loc.AccuracyM}
	}
	if dev != nil {
		data["outlet_id"] = dev.OutletID.String()
		if dev.Edges.Outlet != nil {
			data["outlet_name"] = dev.Edges.Outlet.Name
		}
	}
	return data
}

// clockCheck is the ERP's answer for the shift screens.
type clockCheck struct {
	erp.TillCheck
	OwnTill bool `json:"own_till"`
	// Unavailable is true when the ERP could not be asked. The shift still goes ahead.
	Unavailable bool `json:"unavailable,omitempty"`
}

// ClockCheck handles POST /{tenantID}/pos/devices/current/clock-check
// Answers whether starting or ending a shift here clocks the caller in or out, and why not. The
// screen calls it first without a location and asks the browser for one only when the answer's
// reason is location_needed.
func (h *DeviceHandler) ClockCheck(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var input struct {
		Location *shiftLocation `json:"location"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	userID := currentUserID(r)
	if h.tills == nil || !h.tills.Enabled() || userID == uuid.Nil {
		jsonOK(w, clockCheck{})
		return
	}
	var out clockCheck
	if id, ok := h.resolveCurrentDeviceID(r, tid); ok {
		if dev, err := h.client.POSDevice.Get(r.Context(), id); err == nil {
			out.OwnTill = ownTill(r.Context(), dev)
		}
	}
	req := erp.TillCheckRequest{AuthUserID: userID.String(), OwnTill: out.OwnTill}
	if input.Location.usable() {
		req.Location = &erp.TillLocation{Lat: input.Location.Lat, Lng: input.Location.Lng, AccuracyM: input.Location.AccuracyM}
	}
	ctx, cancel := context.WithTimeout(r.Context(), clockCheckTimeout)
	defer cancel()
	answer, err := h.tills.TillCheck(ctx, tid.String(), req)
	if err != nil {
		h.log.Warn("clock check: erp did not answer", zap.Error(err))
		out.Unavailable = true
		jsonOK(w, out)
		return
	}
	out.TillCheck = *answer
	jsonOK(w, out)
}

// markClient sets or takes away the own-till mark of one browser on a device's metadata and returns
// the new metadata. own is the calling browser, which may be marked before its first PIN sign-in.
// ok is false for a browser the device does not know.
func markClient(meta map[string]any, key string, atOutlet bool, own clientinfo.Info, by uuid.UUID, now time.Time) (out map[string]any, ok bool) {
	out = make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	clients := map[string]any{}
	if existing, found := meta[deviceClientsKey].(map[string]any); found {
		for k, v := range existing {
			clients[k] = v
		}
	}
	prev, known := clients[key].(map[string]any)
	if !known {
		if key == "" || key != own.ClientID {
			return nil, false
		}
		prev = own.Map()
		prev["first_seen_at"] = now.Format(time.RFC3339)
		prev["last_seen_at"] = prev["first_seen_at"]
	}
	entry := make(map[string]any, len(prev)+3)
	for k, v := range prev {
		entry[k] = v
	}
	delete(entry, clientAtOutletKey)
	delete(entry, "at_outlet_by")
	delete(entry, "at_outlet_since")
	if atOutlet {
		entry[clientAtOutletKey] = true
		entry["at_outlet_by"] = by.String()
		entry["at_outlet_since"] = now.Format(time.RFC3339)
	}
	clients[key] = entry
	out[deviceClientsKey] = clients
	return out, true
}

// SetClientAtOutlet handles PUT /{tenantID}/pos/devices/{deviceID}/clients/{clientKey}
// Marks a browser as one of the outlet's own tills, or takes the mark away: {"at_outlet": true}.
func (h *DeviceHandler) SetClientAtOutlet(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	deviceID, err := uuid.Parse(chi.URLParam(r, "deviceID"))
	if err != nil {
		jsonError(w, "invalid device id", http.StatusBadRequest)
		return
	}
	// A browser without an id of its own is listed under its user agent, which many share.
	key := clientinfo.ParseClientID(chi.URLParam(r, "clientKey"))
	if key == "" {
		jsonError(w, "this browser has no ID yet; sign in on it once and try again", http.StatusBadRequest)
		return
	}
	var input struct {
		AtOutlet *bool `json:"at_outlet"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.AtOutlet == nil {
		jsonError(w, "at_outlet is required", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	tx, err := h.client.Tx(ctx)
	if err != nil {
		h.log.Error("mark till: begin", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// Locked like touchOutletDeviceClient, which rewrites the same list on every PIN sign-in.
	dev, err := tx.POSDevice.Query().Where(posdevice.ID(deviceID), posdevice.TenantID(tid)).ForUpdate().Only(ctx)
	if ent.IsNotFound(err) {
		jsonError(w, "device not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.log.Error("mark till: load device", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if claims, ok := authclient.ClaimsFromContext(ctx); ok && !claims.AllowsOutlet(dev.OutletID.String()) {
		jsonError(w, "that till belongs to an outlet you do not manage", http.StatusForbidden)
		return
	}
	own, _ := clientinfo.FromContext(ctx)
	userID := currentUserID(r)
	meta, ok := markClient(dev.Metadata, key, *input.AtOutlet, own, userID, time.Now().UTC())
	if !ok {
		jsonError(w, "that browser has not signed in at this outlet", http.StatusNotFound)
		return
	}
	if err := tx.POSDevice.UpdateOneID(dev.ID).SetMetadata(meta).Exec(ctx); err != nil {
		h.log.Error("mark till: save", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		h.log.Error("mark till: commit", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.audit != nil {
		outlet := dev.OutletID
		h.audit.Record(ctx, audit.Entry{TenantID: tid, OutletID: &outlet, ActorUserID: userID, Action: "device.own_till",
			EntityType: "pos_device", EntityID: dev.ID.String(), After: map[string]any{"client_id": key, clientAtOutletKey: *input.AtOutlet}})
	}
	jsonOK(w, map[string]any{"clients": deviceClientList(meta)})
}

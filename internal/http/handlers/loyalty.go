package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Bengo-Hub/pagination"
	"github.com/Bengo-Hub/shared-service-client/crm"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entla "github.com/bengobox/pos-service/internal/ent/loyaltyaccount"
	entlp "github.com/bengobox/pos-service/internal/ent/loyaltyprogram"
	entlt "github.com/bengobox/pos-service/internal/ent/loyaltytransaction"
	entorder "github.com/bengobox/pos-service/internal/ent/posorder"
	entpospayment "github.com/bengobox/pos-service/internal/ent/pospayment"
	entref "github.com/bengobox/pos-service/internal/ent/referral"
	enttender "github.com/bengobox/pos-service/internal/ent/tender"
	"github.com/bengobox/pos-service/internal/modules/customers"
	"github.com/bengobox/pos-service/internal/modules/orders"
	"github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/platform/events"
)

type LoyaltyHandler struct {
	log       *zap.Logger
	db        *ent.Client
	customers *customers.Resolver
	publisher *events.Publisher
	settle    orderSettlement
}

// orderSettlement closes an order its payments cover and says what is still owed
// (payments.Service).
type orderSettlement interface {
	RecheckCompletion(ctx context.Context, tenantID, orderID uuid.UUID) error
	OrderBalance(ctx context.Context, tenantID, orderID uuid.UUID) (payments.OrderBalance, error)
}

// SetSettlement wires the payment service, so points that cover a bill close it.
func (h *LoyaltyHandler) SetSettlement(s orderSettlement) {
	h.settle = s
}

// NewLoyaltyHandler builds the handler. res links new accounts to the CRM; nil saves them
// unlinked for the reconciler.
func NewLoyaltyHandler(log *zap.Logger, db *ent.Client, res *customers.Resolver) *LoyaltyHandler {
	return &LoyaltyHandler{log: log, db: db, customers: res}
}

// SetPublisher wires the NATS event publisher (optional — if nil, events are skipped).
func (h *LoyaltyHandler) SetPublisher(p *events.Publisher) {
	h.publisher = p
}

// ListPrograms handles GET /{tenantID}/pos/loyalty/programs
func (h *LoyaltyHandler) ListPrograms(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	p := pagination.Parse(r)
	baseQ := h.db.LoyaltyProgram.Query().Where(entlp.TenantID(tid))
	total, _ := baseQ.Clone().Count(r.Context())
	programs, err := baseQ.Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		h.log.Error("list loyalty programs failed", zap.Error(err))
		jsonError(w, "failed to list programs", http.StatusInternalServerError)
		return
	}
	jsonOK(w, pagination.NewResponse(programs, total, p))
}

// CreateProgram handles POST /{tenantID}/pos/loyalty/programs
func (h *LoyaltyHandler) CreateProgram(w http.ResponseWriter, r *http.Request) {
	if !requireConfigPermission(w, r, false) {
		return
	}
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var body struct {
		Name            string  `json:"name"`
		Description     string  `json:"description"`
		EarnRate        float64 `json:"earn_rate"`
		RedeemRate      float64 `json:"redeem_rate"`
		MinRedeemPoints int     `json:"min_redeem_points"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if body.Name == "" {
		jsonError(w, "name is required", http.StatusBadRequest)
		return
	}
	creator := h.db.LoyaltyProgram.Create().
		SetTenantID(tid).
		SetName(body.Name)
	if body.Description != "" {
		creator = creator.SetDescription(body.Description)
	}
	if body.EarnRate > 0 {
		creator = creator.SetEarnRate(body.EarnRate)
	}
	if body.RedeemRate > 0 {
		creator = creator.SetRedeemRate(body.RedeemRate)
	}
	if body.MinRedeemPoints > 0 {
		creator = creator.SetMinRedeemPoints(body.MinRedeemPoints)
	}
	prog, err := creator.Save(r.Context())
	if err != nil {
		h.log.Error("create loyalty program failed", zap.Error(err))
		jsonError(w, "failed to create program", http.StatusInternalServerError)
		return
	}
	jsonOK(w, prog)
}

// UpdateProgram handles PUT /{tenantID}/pos/loyalty/programs/{programID}
func (h *LoyaltyHandler) UpdateProgram(w http.ResponseWriter, r *http.Request) {
	if !requireConfigPermission(w, r, false) {
		return
	}
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	pid, err := uuid.Parse(chi.URLParam(r, "programID"))
	if err != nil {
		jsonError(w, "invalid program_id", http.StatusBadRequest)
		return
	}
	prog, err := h.db.LoyaltyProgram.Get(r.Context(), pid)
	if err != nil || prog.TenantID != tid {
		jsonError(w, "program not found", http.StatusNotFound)
		return
	}
	var body struct {
		Name            *string  `json:"name"`
		Description     *string  `json:"description"`
		EarnRate        *float64 `json:"earn_rate"`
		RedeemRate      *float64 `json:"redeem_rate"`
		MinRedeemPoints *int     `json:"min_redeem_points"`
		IsActive        *bool    `json:"is_active"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	upd := h.db.LoyaltyProgram.UpdateOneID(pid)
	if body.Name != nil {
		upd = upd.SetName(*body.Name)
	}
	if body.Description != nil {
		upd = upd.SetDescription(*body.Description)
	}
	if body.EarnRate != nil {
		upd = upd.SetEarnRate(*body.EarnRate)
	}
	if body.RedeemRate != nil {
		upd = upd.SetRedeemRate(*body.RedeemRate)
	}
	if body.MinRedeemPoints != nil {
		upd = upd.SetMinRedeemPoints(*body.MinRedeemPoints)
	}
	if body.IsActive != nil {
		upd = upd.SetIsActive(*body.IsActive)
	}
	updated, err := upd.Save(r.Context())
	if err != nil {
		h.log.Error("update loyalty program failed", zap.Error(err))
		jsonError(w, "failed to update program", http.StatusInternalServerError)
		return
	}
	jsonOK(w, updated)
}

// nationalSubscriberDigits strips non-digits and returns the last 9 digits — the Kenyan national
// subscriber number (without the leading 0 trunk prefix or +254 country code). Used to match loyalty
// phone searches regardless of how the number was entered/stored ("+254 792 548766" → "792548766").
func nationalSubscriberDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteByte(byte(r))
		}
	}
	d := b.String()
	if len(d) > 9 {
		return d[len(d)-9:]
	}
	return d
}

// loyaltyAccountMap is the explicit JSON shape for a loyalty account. ent tags every field
// omitempty, which silently DROPS zero-valued points_balance / lifetime_points from the response
// (a new account then arrives with no points field at all). This always includes them so the client
// reliably reads the balance.
func loyaltyAccountMap(acc *ent.LoyaltyAccount) map[string]any {
	m := map[string]any{
		"id":              acc.ID,
		"tenant_id":       acc.TenantID,
		"customer_phone":  acc.CustomerPhone,
		"customer_name":   acc.CustomerName,
		"customer_email":  acc.CustomerEmail,
		"points_balance":  acc.PointsBalance,
		"lifetime_points": acc.LifetimePoints,
		"created_at":      acc.CreatedAt,
		"updated_at":      acc.UpdatedAt,
	}
	if acc.ProgramID != nil {
		m["program_id"] = *acc.ProgramID
	}
	if acc.CrmContactID != nil {
		m["crm_contact_id"] = *acc.CrmContactID
	}
	if acc.CustomerID != nil {
		m["customer_id"] = *acc.CustomerID
	}
	return m
}

// ListAccounts handles GET /{tenantID}/pos/loyalty/accounts
func (h *LoyaltyHandler) ListAccounts(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	q := h.db.LoyaltyAccount.Query().Where(entla.TenantID(tid))
	// Merged shells (empty accounts left by the duplicate merge) are hidden unless asked for.
	if r.URL.Query().Get("include_merged") != "true" {
		q = q.Where(customers.AccountNotMerged())
	}
	if phone := r.URL.Query().Get("phone"); strings.TrimSpace(phone) != "" {
		// Match on the national subscriber number (last 9 digits) so the search is format-agnostic:
		// "+254 792 548766", "254792548766" and "0792548766" all normalize to "792548766", a substring
		// of every stored variant. Falls back to the raw input when it has no digits.
		needle := nationalSubscriberDigits(phone)
		if needle == "" {
			needle = strings.TrimSpace(phone)
		}
		q = q.Where(entla.CustomerPhoneContainsFold(needle))
	}
	// Name search (case-insensitive substring) so the customer picker can look up by name, not
	// only phone — previously the `name` param was silently ignored.
	if name := r.URL.Query().Get("name"); strings.TrimSpace(name) != "" {
		q = q.Where(entla.CustomerNameContainsFold(strings.TrimSpace(name)))
	}
	// Email search (case-insensitive substring) — QA req 2: customer lookup by name, phone OR email.
	if email := r.URL.Query().Get("email"); strings.TrimSpace(email) != "" {
		q = q.Where(entla.CustomerEmailContainsFold(strings.TrimSpace(email)))
	}
	p := pagination.Parse(r)
	total, _ := q.Clone().Count(r.Context())
	accounts, err := q.Order(ent.Desc(entla.FieldCreatedAt)).Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		h.log.Error("list loyalty accounts failed", zap.Error(err))
		jsonError(w, "failed to list accounts", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(accounts))
	for _, acc := range accounts {
		out = append(out, loyaltyAccountMap(acc))
	}

	// CRM merge — the customer master is MarketFlow, and most customers (e.g. a migrated legacy
	// base) have NO loyalty account yet. When the caller is SEARCHING (any of phone/name/email),
	// also search CRM contacts S2S and append the ones not already represented by a loyalty
	// account, so the POS customer picker finds every known customer, not only loyalty members.
	// CRM rows carry id:"" + source:"crm" (no points) — the till attaches them by phone/name and
	// can offer loyalty registration separately. First page only (CRM hits aren't paginated).
	phoneParam := strings.TrimSpace(r.URL.Query().Get("phone"))
	nameParam := strings.TrimSpace(r.URL.Query().Get("name"))
	emailParam := strings.TrimSpace(r.URL.Query().Get("email"))
	if h.customers != nil && p.Offset == 0 && (phoneParam != "" || nameParam != "" || emailParam != "") {
		needle := nameParam
		if needle == "" {
			needle = emailParam
		}
		if phoneParam != "" {
			// Same format-agnostic phone needle as the loyalty query above.
			if d := nationalSubscriberDigits(phoneParam); d != "" {
				needle = d
			} else {
				needle = phoneParam
			}
		}
		// Keys already represented: crm contact ids + last-9-digit phones of the loyalty hits.
		seen := make(map[string]bool, len(accounts)*2)
		for _, acc := range accounts {
			if acc.CrmContactID != nil {
				seen["crm:"+acc.CrmContactID.String()] = true
			}
			if d := nationalSubscriberDigits(acc.CustomerPhone); d != "" {
				seen["ph:"+d] = true
			}
		}
		for _, c := range h.customers.Search(r.Context(), tid, needle, 10) {
			if c.ID == uuid.Nil || seen["crm:"+c.ID.String()] {
				continue
			}
			if d := nationalSubscriberDigits(c.Phone); d != "" && seen["ph:"+d] {
				continue
			}
			name := strings.TrimSpace(c.FirstName + " " + c.LastName)
			out = append(out, map[string]any{
				"id":              "",
				"tenant_id":       tid,
				"customer_name":   name,
				"customer_phone":  c.Phone,
				"customer_email":  c.Email,
				"crm_contact_id":  c.ID.String(),
				"points_balance":  0,
				"lifetime_points": 0,
				"source":          "crm",
			})
			total++
		}
	}

	jsonOK(w, pagination.NewResponse(out, total, p))
}

// CreateAccount handles POST /{tenantID}/pos/loyalty/accounts
func (h *LoyaltyHandler) CreateAccount(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	var body struct {
		CustomerPhone string  `json:"customer_phone"`
		CustomerName  string  `json:"customer_name"`
		CustomerEmail string  `json:"customer_email"`
		CustomerID    *string `json:"customer_id"`
		ProgramID     *string `json:"program_id"`
		// Optional "DD/MM" or "DD/MM/YYYY", stored only in the CRM.
		Birthday string `json:"birthday"`
		// TermsAccepted is the cashier's tick that the customer agreed to the business's terms
		// and to receive updates and offers (owner, 14 December 2026). Ticked: the CRM records
		// the terms and turns on email and SMS/WhatsApp. Unticked: receipts and order notices
		// only, which never need consent.
		TermsAccepted bool `json:"terms_accepted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if body.CustomerPhone == "" || body.CustomerName == "" {
		jsonError(w, "customer_phone and customer_name are required", http.StatusBadRequest)
		return
	}
	// Pre-check: this customer may already have a loyalty account (tenant_id, customer_phone
	// is unique). Return the existing account instead of racing the DB constraint, so the
	// client can treat "already registered" as a normal success path, not an error.
	// A failed lookup never falls through to create: that would put a second account beside
	// the customer's real one (for example when a merged shell's survivor cannot be reached).
	// FindAccountForCreate releases merged shells whose survivor was deleted, so a number is
	// never locked out of registration (see customers.FindAccountForCreate).
	existing, existErr := customers.FindAccountForCreate(r.Context(), h.db, tid, body.CustomerPhone, nil)
	if existErr != nil {
		h.log.Error("loyalty: account lookup failed", zap.Error(existErr))
		jsonError(w, "failed to look up account", http.StatusInternalServerError)
		return
	}
	if existing != nil {
		// The CRM contact was deleted earlier and the customer is registering again with their
		// details, so link the account again.
		if customers.IsUnlinked(existing.Metadata) {
			relinked, err := h.customers.RelinkAccount(r.Context(), existing, body.CustomerPhone, body.CustomerEmail, body.CustomerName)
			if err != nil {
				if msg, rejected := customers.RejectionMessage(err); rejected {
					jsonError(w, msg, http.StatusBadRequest)
					return
				}
				h.log.Error("loyalty: relink failed", zap.Error(err))
				jsonError(w, "failed to create account", http.StatusInternalServerError)
				return
			}
			existing = relinked
		}
		jsonOK(w, existing)
		return
	}
	// Link to the CRM first, so the account is stored with its contact id and the CRM's
	// view of name, phone and email. A CRM outage still creates the account unlinked.
	extras := customers.LinkExtras{Birthday: body.Birthday}
	if body.TermsAccepted {
		extras.Consent = &crm.Consent{Source: "pos", Marketing: true}
	}
	ident, linkErr := h.customers.LinkWith(r.Context(), tid, body.CustomerPhone, body.CustomerEmail, body.CustomerName, extras)
	if linkErr != nil {
		if msg, rejected := customers.RejectionMessage(linkErr); rejected {
			jsonError(w, msg, http.StatusBadRequest)
			return
		}
		h.log.Error("loyalty: crm link failed", zap.Error(linkErr))
		jsonError(w, "failed to create account", http.StatusInternalServerError)
		return
	}
	if ident.CrmContactID != nil && !customers.SamePhone(ident.Phone, body.CustomerPhone) {
		// The CRM matched the customer by email and keeps a different phone, which wins.
		h.log.Info("loyalty: crm contact has another phone, storing the crm phone",
			zap.String("tenant_id", tid.String()), zap.String("crm_contact_id", ident.CrmContactID.String()))
	}
	// The CRM may know this customer under another phone spelling that already has an account.
	existing, existErr = customers.FindAccountForCreate(r.Context(), h.db, tid, ident.Phone, ident.CrmContactID)
	if existErr != nil {
		h.log.Error("loyalty: account lookup failed", zap.Error(existErr))
		jsonError(w, "failed to look up account", http.StatusInternalServerError)
		return
	}
	if existing != nil {
		if existing.CrmContactID == nil {
			if linked, err := h.customers.AttachAccount(r.Context(), existing, ident); err == nil {
				existing = linked
			} else {
				h.log.Warn("loyalty: link existing account failed", zap.Error(err))
			}
		}
		jsonOK(w, existing)
		return
	}
	name := ident.Name
	if name == "" {
		name = body.CustomerName
	}
	creator := h.db.LoyaltyAccount.Create().
		SetTenantID(tid).
		SetCustomerPhone(ident.Phone).
		SetCustomerName(name).
		SetNillableCrmContactID(ident.CrmContactID)
	if ident.Email != "" {
		creator = creator.SetCustomerEmail(ident.Email)
	}
	if body.CustomerID != nil {
		if cid, err := uuid.Parse(*body.CustomerID); err == nil {
			creator = creator.SetCustomerID(cid)
		}
	}
	// Resolve program_id: use provided value or auto-select the tenant's active program.
	if body.ProgramID != nil {
		if pid, err := uuid.Parse(*body.ProgramID); err == nil {
			creator = creator.SetProgramID(pid)
		}
	} else {
		if prog, progErr := h.db.LoyaltyProgram.Query().
			Where(entlp.TenantID(tid), entlp.IsActive(true)).
			First(r.Context()); progErr == nil {
			creator = creator.SetProgramID(prog.ID)
		}
	}
	acc, err := creator.Save(r.Context())
	if err != nil {
		if ent.IsConstraintError(err) {
			// Lost a race against a concurrent registration of the same phone number.
			if existing, existErr := customers.FindAccountForCreate(r.Context(), h.db, tid, ident.Phone, ident.CrmContactID); existErr == nil && existing != nil {
				jsonOK(w, existing)
				return
			}
			jsonError(w, "customer already registered for loyalty", http.StatusConflict)
			return
		}
		h.log.Error("create loyalty account failed", zap.Error(err))
		jsonError(w, "failed to create account", http.StatusInternalServerError)
		return
	}
	jsonOK(w, acc)
}

// GetAccount handles GET /{tenantID}/pos/loyalty/accounts/{accountID}
func (h *LoyaltyHandler) GetAccount(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	acc, err := h.db.LoyaltyAccount.Get(r.Context(), aid)
	if err != nil || acc.TenantID != tid {
		jsonError(w, "account not found", http.StatusNotFound)
		return
	}
	txns, _ := h.db.LoyaltyTransaction.Query().
		Where(entlt.AccountID(aid)).
		Order(ent.Desc(entlt.FieldCreatedAt)).
		Limit(20).
		All(r.Context())
	jsonOK(w, map[string]any{"account": loyaltyAccountMap(acc), "transactions": txns})
}

// Earn handles POST /{tenantID}/pos/loyalty/accounts/{accountID}/earn
func (h *LoyaltyHandler) Earn(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	acc, err := h.db.LoyaltyAccount.Get(r.Context(), aid)
	if err != nil || acc.TenantID != tid {
		jsonError(w, "account not found", http.StatusNotFound)
		return
	}
	var body struct {
		OrderID *string `json:"order_id"`
		Points  int     `json:"points"`
		Notes   string  `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if body.Points <= 0 {
		jsonError(w, "points must be positive", http.StatusBadRequest)
		return
	}
	newBalance, tx, err := h.applyEarn(r.Context(), tid, acc.ID, body.Points, body.OrderID, body.Notes)
	if err != nil {
		h.log.Error("earn points update failed", zap.Error(err))
		jsonError(w, "failed to update account", http.StatusInternalServerError)
		return
	}
	// account_id is the account credited: the survivor when the URL named a merged shell.
	jsonOK(w, map[string]any{"account_id": tx.AccountID, "balance": newBalance, "transaction": tx})
}

// applyEarn is the shared core for crediting loyalty points to an account: it updates the
// points + lifetime balances, records an "earn" loyalty transaction, and publishes the
// loyalty.points.earned event. It is reused by both the staff-facing Earn handler and the
// S2S earn endpoint so the earn logic lives in exactly one place.
//
// Takes accountID rather than a pre-fetched *ent.LoyaltyAccount and re-reads it itself under
// ForUpdate() inside a transaction: the old signature computed newBalance from whatever balance
// the CALLER happened to read earlier, then blindly SET it -- two concurrent earn calls for the
// same account (a retried request, or two order-finalize paths both crediting the same customer)
// each read the same starting balance, each add their own points to it, and the second SET simply
// overwrote the first's effect, silently losing one of the two credits. Locking here (not just at
// the caller) is what actually closes the race for every caller of this shared function.
//
// The core now lives in customers.EarnPoints: it locks the row, follows a merged shell to its
// survivor (so points never land on an emptied duplicate, including a call that was waiting on
// the lock while the merge committed), and adds the points in SQL. The returned transaction's
// AccountID is the account actually credited.
func (h *LoyaltyHandler) applyEarn(ctx context.Context, tid, accountID uuid.UUID, points int, orderID *string, notes string) (int, *ent.LoyaltyTransaction, error) {
	var oid *uuid.UUID
	if orderID != nil {
		if parsed, err := uuid.Parse(*orderID); err == nil {
			oid = &parsed
		}
	}
	res, err := customers.EarnPoints(ctx, h.db, tid, accountID, points, oid, notes)
	if err != nil {
		return 0, nil, err
	}
	acc, ltx := res.Account, res.Transaction
	newBalance := acc.PointsBalance

	// Publish event for notifications-service (WhatsApp/SMS "You earned X pts" message).
	// Best-effort, after commit so a publish failure never rolls back a real balance change.
	if h.publisher != nil {
		// Ids only for a CRM-linked account; the customer fields only when unlinked.
		payload := events.LoyaltyPointsEarnedPayload(acc, points, newBalance)
		if orderID != nil {
			payload["order_id"] = *orderID
		}
		if pubErr := h.publisher.PublishLoyaltyPointsEarned(ctx, tid, payload); pubErr != nil {
			h.log.Warn("earn: failed to publish loyalty.points.earned event", zap.Error(pubErr))
		}
	}
	return newBalance, ltx, nil
}

// Redeem handles POST /{tenantID}/pos/loyalty/accounts/{accountID}/redeem
func (h *LoyaltyHandler) Redeem(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	acc, err := h.db.LoyaltyAccount.Get(r.Context(), aid)
	if err != nil || acc.TenantID != tid {
		jsonError(w, "account not found", http.StatusNotFound)
		return
	}
	var body struct {
		OrderID *string `json:"order_id"`
		Points  int     `json:"points"`
		Notes   string  `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if body.Points <= 0 {
		jsonError(w, "points must be positive", http.StatusBadRequest)
		return
	}
	// The authoritative balance check now happens inside applyRedeem, under the same lock as the
	// deduction (see its doc comment) -- this pre-check is just a cheap early-reject for the
	// common case so a request that's obviously going to fail doesn't even open a transaction.
	if respondAccountMerged(w, acc) {
		return
	}
	if acc.PointsBalance < body.Points {
		jsonError(w, "insufficient points balance", http.StatusUnprocessableEntity)
		return
	}
	newBalance, tx, err := h.applyRedeem(r.Context(), tid, acc.ID, body.Points, body.OrderID, body.Notes, false)
	if err != nil {
		if respondMergedError(w, err) {
			return
		}
		if errors.Is(err, ErrInsufficientLoyaltyPoints) {
			jsonError(w, "insufficient points balance", http.StatusUnprocessableEntity)
			return
		}
		h.log.Error("redeem points update failed", zap.Error(err))
		jsonError(w, "failed to update account", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"balance": newBalance, "transaction": tx})
}

// loyaltyAccountMergedCode is the error code a till gets when it names a merged shell for a
// redemption. The till looks the customer up again (by phone) and retries on the survivor.
const loyaltyAccountMergedCode = "loyalty_account_merged"

func writeAccountMerged(w http.ResponseWriter, shell, survivor uuid.UUID) {
	respondJSON(w, http.StatusConflict, map[string]any{
		"error":               "this loyalty account was merged into another account; look the customer up again",
		"code":                loyaltyAccountMergedCode,
		"account_id":          shell,
		"survivor_account_id": survivor,
	})
}

// respondAccountMerged answers 409 when a pre-read account is a merged shell.
func respondAccountMerged(w http.ResponseWriter, acc *ent.LoyaltyAccount) bool {
	if acc == nil || !customers.IsMerged(acc.Metadata) {
		return false
	}
	survivor, _ := uuid.Parse(fmt.Sprint(acc.Metadata[customers.MergedIntoKey]))
	writeAccountMerged(w, acc.ID, survivor)
	return true
}

// respondMergedError answers 409 when the locked account turned out to be a merged shell.
func respondMergedError(w http.ResponseWriter, err error) bool {
	var me *customers.MergedError
	if !errors.As(err, &me) {
		return false
	}
	writeAccountMerged(w, me.AccountID, me.SurvivorID)
	return true
}

// ErrInsufficientLoyaltyPoints is returned by applyRedeem when the account's LOCKED (authoritative,
// not a caller's possibly-stale pre-read) balance can't cover the redemption.
var ErrInsufficientLoyaltyPoints = errors.New("insufficient loyalty points balance")

// applyRedeem is the shared core for debiting loyalty points from an account: it updates the
// balance and records a "redeem" loyalty transaction. Reused by both the staff-facing Redeem
// handler and the S2S redeem endpoint.
//
// Takes accountID rather than a pre-fetched *ent.LoyaltyAccount and re-reads it itself under
// ForUpdate() inside a transaction, re-validating the balance there -- the old contract required
// callers to pre-check acc.PointsBalance >= points themselves, but that check and this deduction
// ran against two different (potentially stale) reads with nothing serializing them: two
// concurrent redeem calls could each pass their own pre-check against the same starting balance,
// then each blindly SET newBalance = thatStaleBalance - points, with the second SET clobbering the
// first's effect -- silently redeeming points without properly debiting them (or worse, if the
// two writes race the other direction, letting the balance go negative). Locking + re-validating
// here is what actually makes "sufficient balance" an atomic, enforced guarantee.
//
// followMerged decides what happens when the locked row is a merged shell (see
// customers.LockAccount): the S2S path resolves the customer by phone, so it follows the shell
// to the survivor; the staff path names an account id the till showed, so it gets a
// *customers.MergedError and answers 409 for the till to look the customer up again.
func (h *LoyaltyHandler) applyRedeem(ctx context.Context, tid, accountID uuid.UUID, points int, orderID *string, notes string, followMerged bool) (int, *ent.LoyaltyTransaction, error) {
	tx, err := h.db.Tx(ctx)
	if err != nil {
		return 0, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	acc, err := customers.LockAccount(ctx, tx, tid, accountID, followMerged)
	if err != nil {
		return 0, nil, err
	}
	if acc.PointsBalance < points {
		return 0, nil, ErrInsufficientLoyaltyPoints
	}

	newBalance := acc.PointsBalance - points
	if _, err := tx.LoyaltyAccount.UpdateOneID(acc.ID).
		SetPointsBalance(newBalance).
		Save(ctx); err != nil {
		return 0, nil, err
	}
	txCreator := tx.LoyaltyTransaction.Create().
		SetTenantID(tid).
		SetAccountID(acc.ID).
		SetTypeField("redeem").
		SetPoints(-points).
		SetBalanceAfter(newBalance)
	if orderID != nil {
		if oid, err := uuid.Parse(*orderID); err == nil {
			txCreator = txCreator.SetOrderID(oid)
		}
	}
	if notes != "" {
		txCreator = txCreator.SetNotes(notes)
	}
	ltx, err := txCreator.Save(ctx)
	if err != nil {
		h.log.Warn("redeem: failed to create transaction record", zap.Error(err))
	}

	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	committed = true
	return newBalance, ltx, nil
}

const defaultReferralBonus = 100

// referralCode returns a short, shareable, unique-ish referral code.
func referralCode() string {
	return "REF-" + strings.ToUpper(uuid.New().String()[:8])
}

// CreateReferral handles POST /{tenantID}/pos/loyalty/accounts/{accountID}/referrals.
// The account refers a friend by phone; the referrer earns bonus_points when the friend's first
// qualifying sale finalizes (see SaleFinalizedSubscriber.autoClaimReferral).
func (h *LoyaltyHandler) CreateReferral(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	acc, err := h.db.LoyaltyAccount.Get(r.Context(), aid)
	if err != nil || acc.TenantID != tid {
		jsonError(w, "account not found", http.StatusNotFound)
		return
	}
	var body struct {
		ReferredPhone string `json:"referred_phone"`
		BonusPoints   int    `json:"bonus_points"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	phone := strings.TrimSpace(body.ReferredPhone)
	if phone == "" {
		jsonError(w, "referred_phone is required", http.StatusBadRequest)
		return
	}
	// Format-tolerant self-referral check: the phone UI now emits E.164 (PhoneInputField), which
	// will almost never exact-match acc.CustomerPhone's stored format, silently defeating this
	// guard — compare by national subscriber digits too, same tolerance CompleteReferral's own
	// matching (sale_finalized.go) already applies.
	selfDigits := nationalSubscriberDigits(phone)
	if phone == acc.CustomerPhone || (selfDigits != "" && selfDigits == nationalSubscriberDigits(acc.CustomerPhone)) {
		jsonError(w, "cannot refer your own number", http.StatusBadRequest)
		return
	}
	bonus := body.BonusPoints
	if bonus <= 0 {
		bonus = defaultReferralBonus
	}
	// Idempotent: if a pending referral for this phone already exists, return it instead of
	// duplicating. Exact match first, then format-tolerant (national subscriber digits) — mirrors
	// CompleteReferral's own matching in sale_finalized.go, so a cashier re-entering the same
	// number in a different format (national vs. this PhoneInputField's E.164 output) doesn't
	// create a redundant pending referral.
	existing, e := h.db.Referral.Query().
		Where(entref.TenantID(tid), entref.ReferredPhone(phone), entref.StatusEQ("pending")).
		First(r.Context())
	if (e != nil || existing == nil) && selfDigits != "" {
		existing, e = h.db.Referral.Query().
			Where(entref.TenantID(tid), entref.ReferredPhoneHasSuffix(selfDigits), entref.StatusEQ("pending")).
			First(r.Context())
	}
	if e == nil && existing != nil {
		jsonOK(w, existing)
		return
	}
	ref, err := h.db.Referral.Create().
		SetTenantID(tid).
		SetReferrerAccountID(aid).
		SetReferredPhone(phone).
		SetCode(referralCode()).
		SetStatus("pending").
		SetBonusPoints(bonus).
		Save(r.Context())
	if err != nil {
		h.log.Error("create referral failed", zap.Error(err))
		jsonError(w, "failed to create referral", http.StatusInternalServerError)
		return
	}
	jsonOK(w, ref)
}

// ListReferrals handles GET /{tenantID}/pos/loyalty/accounts/{accountID}/referrals.
func (h *LoyaltyHandler) ListReferrals(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	refs, err := h.db.Referral.Query().
		Where(entref.TenantID(tid), entref.ReferrerAccountID(aid)).
		Order(ent.Desc(entref.FieldCreatedAt)).
		All(r.Context())
	if err != nil {
		h.log.Error("list referrals failed", zap.Error(err))
		jsonError(w, "failed to list referrals", http.StatusInternalServerError)
		return
	}
	jsonOK(w, refs)
}

// ensureLoyaltyTender returns the tenant's "Loyalty Points" tender (type=loyalty), creating it on
// first use so loyalty redemptions can be recorded as a POSPayment like any other tender.
func (h *LoyaltyHandler) ensureLoyaltyTender(ctx context.Context, tid uuid.UUID) (*ent.Tender, error) {
	if t, err := h.db.Tender.Query().
		Where(enttender.TenantID(tid), enttender.Type("loyalty")).
		First(ctx); err == nil && t != nil {
		return t, nil
	}
	return h.db.Tender.Create().
		SetTenantID(tid).
		SetName("Loyalty Points").
		SetType("loyalty").
		SetIsActive(true).
		Save(ctx)
}

// RedeemToOrder handles POST /{tenantID}/pos/loyalty/accounts/{accountID}/redeem-to-order.
// "Pay with points": deducts points from the account and records a POSPayment on the tenant's
// loyalty tender for the equivalent currency value (points × program.redeem_rate), so the order's
// paid total increases like any other tender. Also records a redeem loyalty transaction.
func (h *LoyaltyHandler) RedeemToOrder(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "accountID"))
	if err != nil {
		jsonError(w, "invalid account_id", http.StatusBadRequest)
		return
	}
	acc, err := h.db.LoyaltyAccount.Get(r.Context(), aid)
	if err != nil || acc.TenantID != tid {
		jsonError(w, "account not found", http.StatusNotFound)
		return
	}
	var body struct {
		OrderID string `json:"order_id"`
		Points  int    `json:"points"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	orderID, err := uuid.Parse(body.OrderID)
	if err != nil {
		jsonError(w, "valid order_id is required", http.StatusBadRequest)
		return
	}
	if body.Points <= 0 {
		jsonError(w, "points must be positive", http.StatusBadRequest)
		return
	}
	if respondAccountMerged(w, acc) {
		return
	}
	if acc.PointsBalance < body.Points {
		jsonError(w, "insufficient points balance", http.StatusUnprocessableEntity)
		return
	}

	// Resolve redeem_rate + min_redeem from the account's program (fallback: tenant's active program).
	redeemRate, minRedeem := 0.01, 0
	var prog *ent.LoyaltyProgram
	if acc.ProgramID != nil {
		prog, _ = h.db.LoyaltyProgram.Get(r.Context(), *acc.ProgramID)
	}
	if prog == nil {
		prog, _ = h.db.LoyaltyProgram.Query().Where(entlp.TenantID(tid), entlp.IsActive(true)).First(r.Context())
	}
	if prog != nil {
		if prog.RedeemRate > 0 {
			redeemRate = prog.RedeemRate
		}
		minRedeem = prog.MinRedeemPoints
	}
	if minRedeem > 0 && body.Points < minRedeem {
		jsonError(w, fmt.Sprintf("minimum redemption is %d points", minRedeem), http.StatusUnprocessableEntity)
		return
	}
	amount := float64(body.Points) * redeemRate
	if amount <= 0 {
		jsonError(w, "redeemed amount must be positive", http.StatusUnprocessableEntity)
		return
	}

	tender, err := h.ensureLoyaltyTender(r.Context(), tid)
	if err != nil {
		h.log.Error("redeem-to-order: ensure tender failed", zap.Error(err))
		jsonError(w, "failed to resolve loyalty tender", http.StatusInternalServerError)
		return
	}

	// Locked, re-validated balance check + deduct + transaction + payment, all in one transaction:
	// the old code read acc.PointsBalance once (well before this point — program/tender resolution
	// happens in between), then blindly SET newBalance from that stale read with no lock, and
	// separately created a real completed POSPayment for the redeemed amount. Two concurrent
	// "pay with points" taps (or a client retry) could each pass the earlier pre-check, each
	// create their OWN POSPayment for the full amount, and have their balance SETs clobber each
	// other — paying out currency-equivalent value for points debited only once (or not at all).
	tx, txErr := h.db.Tx(r.Context())
	if txErr != nil {
		h.log.Error("redeem-to-order: begin tx failed", zap.Error(txErr))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// A merged shell answers 409 here too, including a call that waited on the lock while the
	// merge committed: the till must look the customer up again before paying with points.
	lockedAcc, err := customers.LockAccount(r.Context(), tx, tid, aid, false)
	if err != nil {
		if respondMergedError(w, err) {
			return
		}
		h.log.Error("redeem-to-order: lock account failed", zap.Error(err))
		jsonError(w, "failed to update account", http.StatusInternalServerError)
		return
	}
	if lockedAcc.PointsBalance < body.Points {
		jsonError(w, "insufficient points balance", http.StatusUnprocessableEntity)
		return
	}

	// Read behind the account lock, so a second tap sees the payment the first one recorded.
	order, err := tx.POSOrder.Query().
		Where(entorder.ID(orderID), entorder.TenantID(tid)).
		Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			jsonError(w, "order not found", http.StatusNotFound)
			return
		}
		h.log.Error("redeem-to-order: load order failed", zap.Error(err))
		jsonError(w, "failed to load order", http.StatusInternalServerError)
		return
	}
	switch order.Status {
	case orders.StatusDraft, orders.StatusOpen, orders.StatusPendingPayment:
	default:
		jsonError(w, "this sale is already closed", http.StatusConflict)
		return
	}
	if order.TotalAmount > 0 && order.PaidTotal+0.01 >= order.TotalAmount {
		jsonError(w, "this sale is already paid", http.StatusConflict)
		return
	}

	newBalance := lockedAcc.PointsBalance - body.Points
	if _, err := tx.LoyaltyAccount.UpdateOneID(aid).SetPointsBalance(newBalance).Save(r.Context()); err != nil {
		h.log.Error("redeem-to-order: balance update failed", zap.Error(err))
		jsonError(w, "failed to update account", http.StatusInternalServerError)
		return
	}
	ltx, err := tx.LoyaltyTransaction.Create().
		SetTenantID(tid).
		SetAccountID(aid).
		SetOrderID(orderID).
		SetTypeField("redeem").
		SetPoints(-body.Points).
		SetBalanceAfter(newBalance).
		SetNotes("Redeemed to order as tender").
		Save(r.Context())
	if err != nil {
		h.log.Warn("redeem-to-order: failed to create loyalty transaction", zap.Error(err))
	}

	pay, err := tx.POSPayment.Create().
		SetOrderID(orderID).
		SetTenderID(tender.ID).
		SetAmount(amount).
		SetStatus("completed").
		SetPaymentData(map[string]any{"loyalty_account_id": aid.String(), "points_redeemed": body.Points}).
		Save(r.Context())
	if err != nil {
		h.log.Error("redeem-to-order: failed to record loyalty payment", zap.Error(err))
		jsonError(w, "failed to record loyalty payment", http.StatusInternalServerError)
		return
	}
	// Keep the order's stored paid_total (payment-status source of truth) in sync — this
	// handler records a completed payment outside the payments service's recompute path.
	if paid, aggErr := tx.POSPayment.Query().
		Where(entpospayment.OrderID(orderID), entpospayment.Status("completed")).
		Aggregate(ent.Sum(entpospayment.FieldAmount)).
		Float64(r.Context()); aggErr == nil {
		_ = tx.POSOrder.UpdateOneID(orderID).SetPaidTotal(paid).Exec(r.Context())
	}

	if err := tx.Commit(); err != nil {
		h.log.Error("redeem-to-order: commit failed", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	committed = true

	resp := map[string]any{
		"balance":        newBalance,
		"amount_applied": amount,
		"currency":       "KES",
		"tender_id":      tender.ID,
		"payment":        pay,
		"transaction":    ltx,
		"is_cash":        true, // settles at the till, as on POST /payments/intent
	}
	// Points that cover the bill close it like any other tender, and the till is told what is
	// left. The redemption stands even when either step fails.
	if h.settle != nil {
		if err := h.settle.RecheckCompletion(r.Context(), tid, orderID); err != nil {
			h.log.Error("redeem-to-order: close paid order failed", zap.String("order_id", orderID.String()), zap.Error(err))
		}
		if bal, err := h.settle.OrderBalance(r.Context(), tid, orderID); err != nil {
			h.log.Warn("redeem-to-order: read order balance failed", zap.String("order_id", orderID.String()), zap.Error(err))
		} else {
			resp["order_status"] = bal.Status
			resp["outstanding"] = bal.Outstanding
		}
	}
	jsonOK(w, resp)
}

package yearrecap

import (
	"context"
	"errors"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/loyaltyaccount"
	"github.com/bengobox/pos-service/internal/modules/customers"
)

// AccountResolver finds a CRM contact's live loyalty accounts in a tenant: their ids and every
// spelling of their phone numbers. Marketflow owns the contact; pos-api only holds the link.
type AccountResolver interface {
	Accounts(ctx context.Context, tenantID, contactID uuid.UUID) (ids, phones []string, err error)
}

// EntAccountResolver reads the accounts with Ent, skipping merged shells.
type EntAccountResolver struct{ client *ent.Client }

// NewEntAccountResolver builds the resolver.
func NewEntAccountResolver(client *ent.Client) *EntAccountResolver {
	return &EntAccountResolver{client: client}
}

// Accounts implements AccountResolver.
func (r *EntAccountResolver) Accounts(ctx context.Context, tenantID, contactID uuid.UUID) ([]string, []string, error) {
	rows, err := r.client.LoyaltyAccount.Query().
		Where(loyaltyaccount.TenantID(tenantID), loyaltyaccount.CrmContactID(contactID), customers.AccountNotMerged()).
		All(ctx)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(rows))
	phones := make([]string, 0, len(rows))
	for _, a := range rows {
		ids = append(ids, a.ID.String())
		phones = append(phones, a.CustomerPhone)
	}
	return ids, customers.PhoneSpellings(phones), nil
}

// errNoRecap means the contact gets no recap this year (no accounts, or under the minimum).
var errNoRecap = errors.New("yearrecap: no customer recap")

// Customer returns one CRM contact's year at this business, or nil when the year is not open
// or the contact has fewer completed visits than min_customer_visits. It is not cached, and it
// names nobody but the contact: item names, times and dates only, never another person.
func (s *Service) Customer(ctx context.Context, tenantID, contactID uuid.UUID, year int) (*recap.Recap, error) {
	st := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) {
		return nil, nil
	}
	w := st.Window(year, now)
	wctx, cancel := context.WithTimeout(ctx, s.opts.WaitBudget)
	defer cancel()
	r, err := s.bounded(wctx, func(cctx context.Context) (recap.Recap, error) {
		return s.computeCustomer(cctx, tenantID, contactID, w, st, now)
	})
	switch {
	case errors.Is(err, errNoRecap):
		return nil, nil
	case errors.Is(err, context.DeadlineExceeded):
		return nil, ErrBusy
	case err != nil:
		return nil, err
	}
	return &r, nil
}

func (s *Service) computeCustomer(ctx context.Context, tenantID, contactID uuid.UUID, w recap.Window, st recap.Settings, now time.Time) (recap.Recap, error) {
	if s.accounts == nil {
		return recap.Recap{}, errNoRecap
	}
	ids, phones, err := s.accounts.Accounts(ctx, tenantID, contactID)
	if err != nil {
		return recap.Recap{}, err
	}
	if len(ids) == 0 {
		return recap.Recap{}, errNoRecap
	}
	f := filter{tenant: tenantID, from: w.From, to: w.CoveredTo, phones: phones, accounts: ids, exclude: st.ExcludeCategories}
	t, err := s.store.totals(ctx, f)
	if err != nil {
		return recap.Recap{}, err
	}
	if t.Orders < st.MinCustomerVisits {
		return recap.Recap{}, errNoRecap
	}
	items, err := s.store.topItems(ctx, f, 1)
	if err != nil {
		return recap.Recap{}, err
	}
	p, err := s.store.peaks(ctx, f, st.Timezone, t.Currency)
	if err != nil {
		return recap.Recap{}, err
	}
	points, err := s.store.pointsIssued(ctx, tenantID, w.From, w.CoveredTo, uuid.Nil, ids)
	if err != nil {
		return recap.Recap{}, err
	}

	b := recap.NewBuilder(recap.ScopeCustomer, contactID.String(), Source, w, st).
		Require(float64(t.Orders), float64(st.MinCustomerVisits)).
		Stat("visits", float64(t.Orders), unitVisits).
		Stat("spend", t.MainRevenue, t.Currency)
	if len(items) > 0 {
		b.Peak("favourite_item", items[0].Label, items[0].Value, unitTimes)
	}
	if p.HourOrders > 0 {
		b.Peak("favourite_time", recap.HourLabel(p.BusiestHour, st.Locale), float64(p.HourOrders), unitVisits)
	}
	if !t.First.IsZero() {
		b.Milestone("first_visit", recap.DateLabel(t.First.In(st.Location()), st.Locale), 0, "")
	}
	b.Stat("points_earned", points, unitPoints)
	r, err := b.Build(now)
	if errors.Is(err, recap.ErrBelowThreshold) || errors.Is(err, recap.ErrNoActivity) {
		return recap.Recap{}, errNoRecap
	}
	return r, err
}

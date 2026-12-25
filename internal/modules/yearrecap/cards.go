package yearrecap

import (
	"context"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
)

// businessCards are the business and outlet cards.
func (s *Service) businessCards(ctx context.Context, scope recap.Scope, subject uuid.UUID, f filter, t totals, w recap.Window, st recap.Settings) (*recap.Builder, error) {
	p, err := s.store.peaks(ctx, f, st.Timezone, t.Currency)
	if err != nil {
		return nil, err
	}
	items, err := s.store.topItems(ctx, f, st.TopListSize)
	if err != nil {
		return nil, err
	}
	cats, err := s.store.topCategory(ctx, f)
	if err != nil {
		return nil, err
	}
	fresh, returning, err := s.store.customers(ctx, f)
	if err != nil {
		return nil, err
	}
	points, err := s.store.pointsIssued(ctx, f.tenant, f.from, f.to, f.outlet, nil)
	if err != nil {
		return nil, err
	}
	team, err := s.teamRanking(ctx, f, t.Currency, st.TopListSize)
	if err != nil {
		return nil, err
	}
	lastFrom, lastTo := st.SameSpanLastYear(w)
	last := f
	last.from, last.to = lastFrom, lastTo
	before, err := s.store.revenueIn(ctx, last, t.Currency)
	if err != nil {
		return nil, err
	}

	subjectID := ""
	if scope == recap.ScopeOutlet {
		subjectID = subject.String()
	}
	b := recap.NewBuilder(scope, subjectID, Source, w, st).
		Stat("revenue", t.MainRevenue, t.Currency).
		Stat("orders", float64(t.Orders), unitOrders)
	if t.MainOrders > 0 {
		b.Stat("avg_ticket", t.MainRevenue/float64(t.MainOrders), t.Currency)
	}
	if !p.BestDay.IsZero() {
		b.Peak("best_day", recap.DateLabel(p.BestDay, st.Locale), p.BestDayRevenue, t.Currency)
	}
	b.Peak("best_month", recap.MonthLabel(p.BestMonth, st.Locale), p.BestMonthRev, t.Currency)
	if p.HourOrders > 0 {
		b.Peak("busiest_hour", recap.HourLabel(p.BusiestHour, st.Locale), float64(p.HourOrders), unitOrders)
	}
	if p.WeekdayOrders > 0 {
		b.Peak("busiest_weekday", recap.WeekdayLabel(p.BusiestWeekday, st.Locale), float64(p.WeekdayOrders), unitOrders)
	}
	b.Top("top_items", unitItems, toItems(items, false))
	if len(cats) > 0 {
		b.Peak("top_category", cats[0].Label, cats[0].Value, unitItems)
	}
	b.Stat("new_customers", float64(fresh), unitCustomers).
		Stat("returning_customers", float64(returning), unitCustomers).
		Stat("points_issued", points, unitPoints)
	if scope == recap.ScopeBusiness && t.Outlets > 1 {
		b.Stat("outlets_active", float64(t.Outlets), unitOutlets)
	}
	b.Top("top_staff", t.Currency, team).
		Growth("growth_revenue", t.MainRevenue, before, t.Currency)
	return b, nil
}

// teamRanking is the cashiers ranked by revenue, named by their full name. A cashier without a
// name on record is left out rather than shown as an id or an email.
func (s *Service) teamRanking(ctx context.Context, f filter, currency string, limit int) ([]recap.Item, error) {
	if currency == "" {
		return nil, nil
	}
	rows, err := s.store.topStaff(ctx, f, currency, limit)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.Key)
	}
	names, err := s.store.staffNames(ctx, f.tenant, ids)
	if err != nil {
		return nil, err
	}
	out := make([]recap.Item, 0, len(rows))
	for _, r := range rows {
		if name := names[r.Key]; name != "" {
			out = append(out, recap.Item{Label: name, Value: r.Value, Person: true})
		}
	}
	return out, nil
}

// staffCards are one cashier's own cards: orders rung, revenue, top item and shifts.
func (s *Service) staffCards(ctx context.Context, f filter, t totals, w recap.Window, st recap.Settings) (*recap.Builder, error) {
	shifts, err := s.store.shifts(ctx, f.tenant, f.user, f.from, f.to)
	if err != nil {
		return nil, err
	}
	var items []ranked
	if t.Orders > 0 {
		if items, err = s.store.topItems(ctx, f, 1); err != nil {
			return nil, err
		}
	}
	b := recap.NewBuilder(recap.ScopeStaff, f.user.String(), Source, w, st).
		Stat("staff_orders", float64(t.Orders), unitOrders).
		Stat("staff_revenue", t.MainRevenue, t.Currency)
	if len(items) > 0 {
		b.Peak("staff_top_item", items[0].Label, items[0].Value, unitItems)
	}
	b.Stat("staff_shifts", float64(shifts), unitShifts)
	return b, nil
}

func toItems(rows []ranked, person bool) []recap.Item {
	out := make([]recap.Item, 0, len(rows))
	for _, r := range rows {
		out = append(out, recap.Item{Label: r.Label, Value: r.Value, Person: person})
	}
	return out
}

// empty is a year with nothing to show, so the viewer can say so.
func empty(scope recap.Scope, subject uuid.UUID, w recap.Window, st recap.Settings, now time.Time) recap.Recap {
	r := recap.Recap{
		Contract: recap.ContractVersion, Scope: scope, Year: w.Year, Label: st.Label,
		Locale: st.Locale, Timezone: st.Timezone, PeriodFrom: w.From, PeriodTo: w.To, CoveredTo: w.CoveredTo,
		Final: w.Final, ComputedAt: now.UTC(), Version: 1, Sources: []string{Source},
		Missing: []recap.MissingSource{{Source: Source, Reason: "no_activity"}}, Cards: []recap.Card{},
	}
	if subject != uuid.Nil {
		r.SubjectID = subject.String()
	}
	return r
}

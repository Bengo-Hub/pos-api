package handlers

import (
	"net/http"
	"sort"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/posorderline"
	"github.com/bengobox/pos-service/internal/ent/predicate"
)

// substitutedForKey is the order-line metadata the till sets when it sells an interchangeable
// alternative (C37): {"item_id": "<the item asked for>", "name": "..."}. The line itself is the
// item that left the shelf, so stock is deducted from it as usual.
const substitutedForKey = "substituted_for"

// maxSubstitutionLines bounds one report window.
const maxSubstitutionLines = 20000

type substitutionLine struct {
	OutletID uuid.UUID
	Line     *ent.POSOrderLine
}

// SubstitutionRow is one branch, requested item and sold item.
type SubstitutionRow struct {
	OutletID        uuid.UUID `json:"outlet_id"`
	RequestedItemID string    `json:"requested_item_id"`
	RequestedName   string    `json:"requested_name"`
	SoldItemID      uuid.UUID `json:"sold_item_id"`
	SoldName        string    `json:"sold_name"`
	Lines           int       `json:"lines"`
	Quantity        float64   `json:"quantity"`
	Amount          float64   `json:"amount"`
}

func aggregateSubstitutions(lines []substitutionLine) []SubstitutionRow {
	type key struct {
		outlet uuid.UUID
		want   string
		sold   uuid.UUID
	}
	acc := map[key]*SubstitutionRow{}
	for _, sl := range lines {
		sub, ok := sl.Line.Metadata[substitutedForKey].(map[string]any)
		if !ok {
			continue
		}
		want, _ := sub["item_id"].(string)
		if want == "" {
			continue
		}
		qty := sl.Line.Quantity
		if sl.Line.VoidedQty != nil {
			qty -= *sl.Line.VoidedQty
		}
		if qty <= 0 {
			continue
		}
		k := key{sl.OutletID, want, sl.Line.CatalogItemID}
		row := acc[k]
		if row == nil {
			name, _ := sub["name"].(string)
			row = &SubstitutionRow{OutletID: sl.OutletID, RequestedItemID: want, RequestedName: name,
				SoldItemID: sl.Line.CatalogItemID, SoldName: sl.Line.Name}
			acc[k] = row
		}
		row.Lines++
		row.Quantity += qty
		if sl.Line.Quantity > 0 {
			row.Amount += sl.Line.TotalPrice * qty / sl.Line.Quantity
		}
	}
	out := make([]SubstitutionRow, 0, len(acc))
	for _, r := range acc {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Quantity != out[j].Quantity {
			return out[i].Quantity > out[j].Quantity
		}
		return out[i].RequestedName < out[j].RequestedName
	})
	return out
}

// Substitutions handles GET /{tenant}/pos/reports/substitutions?from=&to=&outlet_id= (C37):
// completed sales lines sold in place of another item, per branch, requested item and sold item,
// so buying can adjust. Mounted in the reports group (pos.reports.view).
func (h *ReportsHandler) Substitutions(w http.ResponseWriter, r *http.Request) {
	tid, err := parseTenantUUID(r)
	if err != nil {
		jsonError(w, "invalid tenant_id", http.StatusBadRequest)
		return
	}
	from, to := parseDateRange(r, requestTenantLocation(r, h.db))
	where := []predicate.POSOrder{posorder.TenantID(tid), posorder.StatusEQ("completed"),
		posorder.CreatedAtGTE(from), posorder.CreatedAtLTE(to)}
	if oid := parseOutletFilter(r); oid != uuid.Nil {
		where = append(where, posorder.OutletID(oid))
	}
	lines, err := h.db.POSOrderLine.Query().
		Where(posorderline.HasOrderWith(where...), func(s *entsql.Selector) {
			s.Where(sqljson.HasKey(posorderline.FieldMetadata, sqljson.Path(substitutedForKey)))
		}).
		WithOrder(func(q *ent.POSOrderQuery) { q.Select(posorder.FieldID, posorder.FieldOutletID) }).
		Limit(maxSubstitutionLines).All(r.Context())
	if err != nil {
		h.log.Error("substitutions report", zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	in := make([]substitutionLine, 0, len(lines))
	for _, l := range lines {
		if l.Edges.Order != nil {
			in = append(in, substitutionLine{OutletID: l.Edges.Order.OutletID, Line: l})
		}
	}
	jsonOK(w, map[string]any{"from": from, "to": to, "rows": aggregateSubstitutions(in)})
}

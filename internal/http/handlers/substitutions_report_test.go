package handlers

import (
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

// C37: each line sold in place of another item counts once per branch, requested item and the
// item that left the shelf, so buying can see which items keep running out.
func TestAggregateSubstitutions(t *testing.T) {
	shop, mall := uuid.New(), uuid.New()
	wanted, sold := uuid.New(), uuid.New()
	sub := func(outlet uuid.UUID, qty float64) substitutionLine {
		return substitutionLine{OutletID: outlet, Line: &ent.POSOrderLine{
			CatalogItemID: sold, Name: "Oil B 1L", Quantity: qty, TotalPrice: 200 * qty,
			Metadata: map[string]any{substitutedForKey: map[string]any{"item_id": wanted.String(), "name": "Oil A 1L"}},
		}}
	}
	plain := substitutionLine{OutletID: shop, Line: &ent.POSOrderLine{CatalogItemID: sold, Quantity: 5}}
	rows := aggregateSubstitutions([]substitutionLine{sub(shop, 2), sub(shop, 1), sub(mall, 4), plain})
	if len(rows) != 2 {
		t.Fatalf("want 2 rows (one per branch), got %+v", rows)
	}
	if rows[0].OutletID != mall || rows[0].Quantity != 4 || rows[0].Lines != 1 {
		t.Fatalf("largest first: %+v", rows[0])
	}
	if rows[1].Quantity != 3 || rows[1].Lines != 2 || rows[1].RequestedName != "Oil A 1L" || rows[1].SoldName != "Oil B 1L" || rows[1].Amount != 600 {
		t.Fatalf("shop row: %+v", rows[1])
	}
}

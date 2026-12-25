package handlers

import (
	"encoding/json"
	"testing"
)

// A loose item sold from a pack carries inventory's available_with_packs through to the till as
// stock_with_packs; any other item leaves it out.
func TestCatalogCarriesStockWithPacks(t *testing.T) {
	var items []inventoryProxyItem
	raw := `[{"sku":"EGG-1","on_hand":4,"available_with_packs":64},{"sku":"MILK","on_hand":9}]`
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatal(err)
	}
	loose := catalogItemToMapBase(catalogItemDTO{SKU: items[0].SKU, StockQuantity: items[0].OnHand, StockWithPacks: items[0].AvailableWithPacks}, nil)
	if v, ok := loose["stock_with_packs"].(*float64); !ok || v == nil || *v != 64 {
		t.Fatalf("stock_with_packs = %v, want 64", loose["stock_with_packs"])
	}
	plain := catalogItemToMapBase(catalogItemDTO{SKU: items[1].SKU, StockQuantity: items[1].OnHand, StockWithPacks: items[1].AvailableWithPacks}, nil)
	if v, _ := plain["stock_with_packs"].(*float64); v != nil {
		t.Fatalf("an item not sold from a pack must have no stock_with_packs, got %v", *v)
	}
}

package handlers

import (
	"math"
	"testing"

	"github.com/bengobox/pos-service/internal/ent"
)

// A sale booked at cost 60 keeps its profit after a restock moves the catalog cost to 80
// (boi, 2026-12-01: the sales list and All Sales export repriced old sales at today's cost).
func TestComputeOrderProfit_UsesCostAtSale(t *testing.T) {
	o := &ent.POSOrder{TotalAmount: 100}
	o.Edges.Lines = []*ent.POSOrderLine{{
		Sku: "BOTTLE", Quantity: 1, UnitPrice: 100, TotalPrice: 100,
		Metadata: map[string]any{"unit_cost_at_sale": 60.0},
	}}
	profit, margin := computeOrderProfit(o, map[string]float64{"BOTTLE": 80})
	if math.Abs(profit-40) > 0.001 || math.Abs(margin-40) > 0.001 {
		t.Fatalf("want profit 40 at 40%%, got %.2f at %.2f%%", profit, margin)
	}

	// A line with no booked cost still falls back to the catalog cost.
	o.Edges.Lines[0].Metadata = nil
	profit, _ = computeOrderProfit(o, map[string]float64{"BOTTLE": 80})
	if math.Abs(profit-20) > 0.001 {
		t.Fatalf("want fallback profit 20, got %.2f", profit)
	}
}

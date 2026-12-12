package offsystem

import (
	"fmt"
	"testing"
)

func ip(v int) *int { return &v }

func TestFlags(t *testing.T) {
	posted := map[string]bool{DedupeKey("0101", 500, "0712 345678"): true}
	lines := []Line{
		{ID: "a", ReceiptNumber: "0101", CustomerPhone: "0712345678", Amount: 500, Items: []Item{{SKU: "X", Quantity: 1, UnitPrice: 500}}},
		{ID: "b", ReceiptNumber: "102", Amount: 300, Items: []Item{{SKU: "Y", Quantity: 2, UnitPrice: 100}}},
		{ID: "c", ReceiptNumber: "102", Amount: 100},
		{ID: "d", ReceiptNumber: "250", Amount: 0, Items: []Item{{SKU: "Z", Quantity: 1, UnitPrice: 0}}},
		{ID: "e", ReceiptNumber: "120", Amount: 80, Items: []Item{{SKU: "Z", Quantity: 1, UnitPrice: 80}}},
	}
	got := Flags(lines, Series{Start: ip(100), End: ip(200)}, posted)
	want := map[string]string{
		"a": "[duplicate]",
		"b": "[repeated_in_sheet amount_mismatch]",
		"c": "[repeated_in_sheet no_items]",
		"d": "[out_of_series bad_amount]",
		"e": "[]",
	}
	for id, w := range want {
		if fmt.Sprint(got[id]) != w {
			t.Errorf("line %s: got %v want %s", id, got[id], w)
		}
	}
}

func TestReconcile(t *testing.T) {
	bank := 790.0
	lines := []Line{{ID: "a", Amount: 500}, {ID: "b", Amount: 300}}
	r := Reconcile(800, &bank, lines, map[string][]string{"a": {FlagNoItems}}, 1)
	if r.LinesTotal != 800 || r.SheetVsLines != 0 || *r.LinesVsBank != 10 || r.Balanced {
		t.Fatalf("totals: %+v", r)
	}
	if !r.ReadyToApprove || r.WarningFlags != 1 {
		t.Fatalf("a warning alone must not block approval: %+v", r)
	}
	r = Reconcile(900, nil, lines, map[string][]string{"b": {FlagDuplicate}}, 1)
	if r.ReadyToApprove || r.SheetVsLines != 100 || r.BlockingFlags != 1 {
		t.Fatalf("blocked: %+v", r)
	}
}

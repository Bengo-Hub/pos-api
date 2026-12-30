package printing

import (
	"bytes"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

func choice(kind, label, group, option string) map[string]any {
	return map[string]any{
		"kind": kind, "line_label": label, "group_name": group, "option_name": option,
		"option_id": uuid.NewString(),
	}
}

// Each kind of choice gets its own line on the docket, and a long dish name is never cut.
func TestKitchenChitPrintsEachKindOnItsOwnLine(t *testing.T) {
	order := &ent.POSOrder{OrderNumber: "000042"}
	out := BuildReceipt(StationTicketData(order, "Kitchen", []map[string]any{{
		"name": "House Roasted Chicken Special, Family Platter", "quantity": 1.0,
		"modifiers": []any{"Wet fry", "With: Chips, Kachumbari, Steamed vegetables", "No: Onions"},
		"notes":     "well done",
	}}, nil))
	for _, want := range []string{
		"1x  House Roasted Chicken", "    Special, Family Platter",
		"\n    Wet fry\n", "\n    With: Chips, Kachumbari,\n    Steamed vegetables\n", "\n    No: Onions\n", "* well done",
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("docket is missing %q:\n%s", want, out)
		}
	}
}

func TestWrapTextNeverPassesTheWidth(t *testing.T) {
	for _, s := range []string{"", "Chips", "Choose your accompaniment with a very long name", strings.Repeat("x", 70), "Crème brûlée, façon grand-mère à la cannelle"} {
		lines := wrapText(s, 28)
		for _, l := range lines {
			if n := len([]rune(l)); n > 28 {
				t.Errorf("%q: line %q has %d characters", s, l, n)
			}
		}
		if got := strings.ReplaceAll(strings.Join(lines, ""), " ", ""); got != strings.ReplaceAll(s, " ", "") {
			t.Errorf("%q lost text: %q", s, lines)
		}
	}
}

// Bills and receipts show the choices under the dish, on paper and in the shared view.
func TestReceiptLinesCarryTheChoices(t *testing.T) {
	order := &ent.POSOrder{ID: uuid.New(), OrderNumber: "000043", TotalAmount: 1000, Subtotal: 1000}
	line := &ent.POSOrderLine{
		ID: uuid.New(), OrderID: order.ID, Name: "Chicken", Quantity: 1, UnitPrice: 1000, TotalPrice: 1000,
		Metadata: map[string]any{"modifiers": []any{
			choice("accompaniment", "With", "Choose your accompaniment", "Chips"),
			choice("preparation", "", "Cooking style", "Wet fry"),
		}},
	}
	v := BuildReceiptView(order, []*ent.POSOrderLine{line}, nil, nil, ReceiptViewOpts{})
	if len(v.Lines) != 1 || strings.Join(v.Lines[0].Choices, "|") != "Wet fry|With: Chips" {
		t.Fatalf("lines = %+v", v.Lines)
	}
	out := BuildReceipt(receiptDataFromView(v, nil))
	for _, want := range []string{"    Wet fry\n", "    With: Chips\n"} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("receipt is missing %q:\n%s", want, out)
		}
	}
}

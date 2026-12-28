package handlers

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

func TestChangeOnlineItemsNamesLinesForOrdering(t *testing.T) {
	voided := 1.0
	pizza := &ent.POSOrderLine{ID: uuid.New(), Sku: "PIZZA", Name: "Pizza", Quantity: 3, VoidedQty: &voided, Metadata: map[string]any{"online_line_id": "line-1"}}
	juice := &ent.POSOrderLine{ID: uuid.New(), Sku: "JUICE", Name: "Juice", Quantity: 1}
	lines := []*ent.POSOrderLine{pizza, juice}

	parse := func(body string) changeOnlineItemsInput {
		t.Helper()
		var in changeOnlineItemsInput
		if err := json.Unmarshal([]byte(body), &in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := parse(`{"remove":[{"line_id":"` + pizza.ID.String() + `"},{"line_id":"` + juice.ID.String() + `","quantity":1}],
		"add":[{"sku":" PASTA ","quantity":2,"notes":"no cheese","modifiers":[{"optionId":"o"}]}],
		"settlement":"refund","reason":"customer called","void_code":"123456"}`)
	if in.VoidCode != "123456" {
		t.Error("the approval proof must be read from the body")
	}
	out, err := in.forOrdering(lines)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Remove) != 2 || out.Remove[0].LineID != "line-1" || out.Remove[0].Quantity != 2 || out.Remove[0].SKU != "" {
		t.Errorf("whole line with one already voided: %+v", out.Remove)
	}
	if out.Remove[1].LineID != "" || out.Remove[1].SKU != "JUICE" {
		t.Errorf("a line without ordering's id goes by SKU: %+v", out.Remove[1])
	}
	if len(out.Add) != 1 || out.Add[0].SKU != "PASTA" || out.Add[0].Metadata["notes"] != "no cheese" || string(out.Add[0].Modifiers) != `[{"optionId":"o"}]` {
		t.Errorf("add = %+v", out.Add)
	}

	for name, body := range map[string]string{
		"nothing chosen":    `{}`,
		"more than ordered": `{"remove":[{"line_id":"` + pizza.ID.String() + `","quantity":3}]}`,
		"part of a unit":    `{"remove":[{"line_id":"` + pizza.ID.String() + `","quantity":0.5}]}`,
		"unknown line":      `{"remove":[{"line_id":"` + uuid.NewString() + `"}]}`,
		"no quantity":       `{"add":[{"sku":"PASTA"}]}`,
	} {
		if _, err := parse(body).forOrdering(lines); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

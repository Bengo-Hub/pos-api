package linechoices

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

func entry(kind, label, group, name string) map[string]any {
	return map[string]any{"kind": kind, "line_label": label, "group_name": group, "option_name": name}
}

func TestLinesPrintOneLinePerKind(t *testing.T) {
	line := &ent.POSOrderLine{Metadata: map[string]any{MetadataKey: []any{
		entry("extra", "Extra", "Extras", "Extra cheese"),
		entry("removal", "No", "Leave out", "Onions"),
		entry("accompaniment", "With", "Choose your accompaniment", "Chips"),
		entry("extra", "Extra", "Sauces", "Add honey"),
		entry("choice", "Size", "Size", "Large"),
		entry("accompaniment", "With", "Salad", "Kachumbari"),
		entry("preparation", "", "Cooking style", "Wet fry"),
		entry("removal", "No", "Leave out", "No chilli"),
	}}}
	want := []string{"Wet fry", "With: Chips, Kachumbari", "Size: Large", "Extra: Cheese, Honey", "No: Onions, Chilli"}
	if got := ForLine(line); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A name that only looks like it starts with the printed word stays whole.
func TestLinesKeepNamesThatDoNotRepeatTheWord(t *testing.T) {
	got := Lines([]Choice{
		{Kind: "removal", Label: "No", Name: "Nori"},
		{Kind: "extra", Label: "Extra", Name: "Extra"},
		{Kind: "preparation", Name: "Extra crispy"},
	})
	want := []string{"Extra crispy", "Extra: Extra", "No: Nori"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Lines stored before kinds existed look as they did, and their stored rows still win.
func TestForLineOlderLines(t *testing.T) {
	online := &ent.POSOrderLine{Metadata: map[string]any{MetadataKey: []any{
		map[string]any{"group_name": "Milk", "option_name": "Oat"},
		map[string]any{"option_name": "Extra shot"},
		"Well done",
	}}}
	if got, want := ForLine(online), []string{"Milk: Oat", "Extra shot", "Well done"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	rows := &ent.POSOrderLine{
		Metadata: map[string]any{MetadataKey: []any{map[string]any{"option_name": "stale"}}},
		Edges:    ent.POSOrderLineEdges{Modifiers: []*ent.POSLineModifier{{Name: "No onions"}}},
	}
	if got, want := ForLine(rows), []string{"No onions"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	if got := ForLine(&ent.POSOrderLine{}); len(got) != 0 {
		t.Fatalf("a plain line has no choices, got %q", got)
	}
}

func TestFromTicketItemReadsStoredJSON(t *testing.T) {
	var stored map[string]any
	_ = json.Unmarshal([]byte(`{"modifiers":["Wet fry","With: Chips"]}`), &stored)
	want := []string{"Wet fry", "With: Chips"}
	if got := FromTicketItem(stored); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := FromTicketItem(map[string]any{"modifiers": want}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// An online line has no stored rows, so its options come from the metadata. Without this the
// chips served with an online order never left stock.
func TestStockOptions(t *testing.T) {
	optionID, mirrorID := uuid.New(), uuid.New()
	online := &ent.POSOrderLine{Metadata: map[string]any{MetadataKey: []any{
		map[string]any{"option_id": optionID.String(), "option_name": "Chips"},
		map[string]any{"option_name": "words only"},
	}}}
	got := stockOptions(online, nil)
	if len(got) != 1 || *got[0].ID != optionID || got[0].Name != "Chips" {
		t.Fatalf("online line: %+v", got)
	}

	till := &ent.POSOrderLine{
		Metadata: online.Metadata,
		Edges:    ent.POSOrderLineEdges{Modifiers: []*ent.POSLineModifier{{ModifierID: mirrorID, Name: "Rice"}}},
	}
	got = stockOptions(till, map[uuid.UUID]*uuid.UUID{mirrorID: &optionID})
	if len(got) != 1 || *got[0].ID != optionID || got[0].Name != "Rice" {
		t.Fatalf("till line must use its stored rows once: %+v", got)
	}
}

package orders

import (
	"fmt"
	"strings"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/modules/linechoices"
)

// kdsTicketItem renders one order line as a KDS ticket / kitchen chit item. Besides the SKU,
// name and quantity the station needs what makes this plate different from the menu default: the
// chosen options, one line per kind ("Wet fry", "With: Chips", "No: Onions"; see linechoices),
// and any free-text notes. "qty" is kept alongside "quantity" for clients that read the short key.
func kdsTicketItem(l *ent.POSOrderLine) map[string]any {
	qty := activeQuantity(l)
	item := map[string]any{
		"line_id":  l.ID.String(),
		"sku":      l.Sku,
		"name":     l.Name,
		"quantity": qty,
		"qty":      qty,
	}
	if choices := linechoices.ForLine(l); len(choices) > 0 {
		item[linechoices.MetadataKey] = choices
	}
	if notes := lineNotes(l); notes != "" {
		item["notes"] = notes
	}
	// Services job lines carry the spec sheet the production station works from (size,
	// material, finishing for a print job; vehicle details for a garage job).
	if specs := lineJobSpecs(l); len(specs) > 0 {
		item["job_specs"] = specs
	}
	return item
}

// lineJobSpecs returns the non-empty job spec values captured on a services job line.
func lineJobSpecs(l *ent.POSOrderLine) map[string]string {
	if l == nil || l.Metadata == nil {
		return nil
	}
	raw, ok := l.Metadata["job_specs"].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s := strings.TrimSpace(fmt.Sprint(v))
		if s != "" && s != "<nil>" {
			out[k] = s
		}
	}
	return out
}

// lineNotes returns the free-text instruction attached to a line, if any.
func lineNotes(l *ent.POSOrderLine) string {
	if l == nil || l.Metadata == nil {
		return ""
	}
	return strings.TrimSpace(firstString(l.Metadata, "notes", "note", "kitchen_note", "special_instructions"))
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

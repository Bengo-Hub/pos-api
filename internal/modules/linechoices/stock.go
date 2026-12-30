package linechoices

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	entmodifier "github.com/bengobox/pos-service/internal/ent/modifier"
	"github.com/bengobox/pos-service/internal/modules/inventory"
)

// Option is a chosen option as inventory-api needs it to move stock. inventory-api knows how much
// each option takes, so no quantity is sent.
type Option struct {
	// ID is inventory-api's option id. Nil on a row whose option is no longer known.
	ID *uuid.UUID
	// ModifierID is pos-api's own copy of the option, empty for online lines.
	ModifierID uuid.UUID
	Name       string
}

// ForStock returns the chosen options of each line, keyed by line id. The stored modifier rows
// are used when a line has them (load the lines with WithModifiers); a line without rows, such as
// one from an online order, uses the options in its metadata. One query for all lines.
func ForStock(ctx context.Context, client *ent.Client, lines []*ent.POSOrderLine) (map[uuid.UUID][]Option, error) {
	ids := make([]uuid.UUID, 0)
	for _, l := range lines {
		for _, m := range l.Edges.Modifiers {
			ids = append(ids, m.ModifierID)
		}
	}
	inventoryID := make(map[uuid.UUID]*uuid.UUID, len(ids))
	var err error
	if len(ids) > 0 {
		var rows []*ent.Modifier
		if rows, err = client.Modifier.Query().Where(entmodifier.IDIn(ids...)).All(ctx); err != nil {
			err = fmt.Errorf("load chosen options: %w", err)
		}
		for _, m := range rows {
			inventoryID[m.ID] = m.InventoryModifierOptionID
		}
	}

	out := make(map[uuid.UUID][]Option, len(lines))
	for _, l := range lines {
		if options := stockOptions(l, inventoryID); len(options) > 0 {
			out[l.ID] = options
		}
	}
	return out, err
}

// Consumption writes the options for a direct stock request to inventory-api. Options it does not
// know are left out.
func Consumption(options []Option) []inventory.ConsumptionModifier {
	var out []inventory.ConsumptionModifier
	for _, o := range options {
		if o.ID != nil {
			out = append(out, inventory.ConsumptionModifier{InventoryModifierOptionID: o.ID.String()})
		}
	}
	return out
}

// stockOptions picks a line's options. Pure for tests.
func stockOptions(l *ent.POSOrderLine, inventoryID map[uuid.UUID]*uuid.UUID) []Option {
	options := make([]Option, 0, len(l.Edges.Modifiers))
	for _, m := range l.Edges.Modifiers {
		options = append(options, Option{ID: inventoryID[m.ModifierID], ModifierID: m.ModifierID, Name: m.Name})
	}
	if len(options) > 0 {
		return options
	}
	for _, c := range FromMetadata(l.Metadata) {
		if c.OptionID != uuid.Nil {
			id := c.OptionID
			options = append(options, Option{ID: &id, Name: c.Name})
		}
	}
	return options
}

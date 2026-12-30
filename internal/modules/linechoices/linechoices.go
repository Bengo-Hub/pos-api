// Package linechoices reads the modifier options chosen on an order line and writes them the way
// dockets, the kitchen display, bills and receipts show them, one line per kind:
//
//	Wet fry
//	With: Chips, Kachumbari
//	Extra: Cheese
//	No: Onions
//
// inventory-api owns the groups and their kinds (preparation, accompaniment, choice, extra,
// removal) and the words in front of the options. The till and the online store copy the kind and
// the words into the line when the option is chosen, so an old bill keeps the words it was sold
// with. Lines from before kinds existed show their options as they always did.
package linechoices

import (
	"sort"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

// MetadataKey is the line metadata entry the chosen options are kept under.
const MetadataKey = "modifiers"

// kindOrder is the order the kinds print in. It matches inventory-api's modifierkinds.
var kindOrder = map[string]int{"preparation": 0, "accompaniment": 1, "choice": 2, "extra": 3, "removal": 4}

// spokenPrefix lists the words an option name may already start with, so "Extra cheese" under
// Extra prints "Extra: Cheese" and "No onions" under No prints "No: Onions".
var spokenPrefix = map[string][]string{
	"accompaniment": {"with"},
	"extra":         {"extra", "add"},
	"removal":       {"no", "without"},
}

// Choice is one option chosen on a line.
type Choice struct {
	OptionID uuid.UUID
	Name     string
	Group    string
	// Kind is empty on lines sold before kinds existed.
	Kind string
	// Label is printed in front of the options of a kind. Empty prints the options alone.
	Label string
}

// FromMetadata reads the chosen options from line metadata: the till's selection, the copy an
// online order carries, or plain names. Entries without a name are left out.
func FromMetadata(meta map[string]any) []Choice {
	entries := list(meta[MetadataKey])
	out := make([]Choice, 0, len(entries))
	for _, e := range entries {
		switch v := e.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				out = append(out, Choice{Name: s})
			}
		case map[string]any:
			name := text(v, "option_name", "name", "optionName")
			if name == "" {
				continue
			}
			c := Choice{
				Name:  name,
				Group: text(v, "group_name", "groupName"),
				Kind:  text(v, "kind"),
				Label: text(v, "line_label"),
			}
			if id, err := uuid.Parse(text(v, "option_id", "optionId")); err == nil {
				c.OptionID = id
			}
			out = append(out, c)
		}
	}
	return out
}

// list accepts both shapes a JSON array takes: decoded, and still typed as it was built.
func list(raw any) []any {
	switch v := raw.(type) {
	case []any:
		return v
	case []map[string]any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = v[i]
		}
		return out
	}
	return nil
}

// Lines writes the chosen options as printed lines, the cooking style first, then what the dish
// is served with, other choices, extras and what is left out. Options without a kind keep their
// own line, "Group: Option".
func Lines(choices []Choice) []string {
	type row struct {
		kind, label string
		names       []string
	}
	rows := make([]*row, 0, len(choices))
	find := func(kind, label string) *row {
		for _, r := range rows {
			if r.kind == kind && r.label == label {
				return r
			}
		}
		r := &row{kind: kind, label: label}
		rows = append(rows, r)
		return r
	}
	for _, c := range choices {
		if c.Kind == "" {
			line := &row{names: []string{c.Name}}
			if c.Group != "" && !strings.EqualFold(c.Group, c.Name) {
				line.label = c.Group
			}
			rows = append(rows, line)
			continue
		}
		name := c.Name
		if c.Label != "" {
			name = withoutPrefix(name, append([]string{c.Label}, spokenPrefix[c.Kind]...))
		}
		r := find(c.Kind, c.Label)
		r.names = append(r.names, name)
	}
	sort.SliceStable(rows, func(i, j int) bool { return position(rows[i].kind) < position(rows[j].kind) })

	out := make([]string, 0, len(rows))
	for _, r := range rows {
		line := strings.Join(r.names, ", ")
		if r.label != "" {
			line = r.label + ": " + line
		}
		out = append(out, line)
	}
	return out
}

// position is a kind's place on paper. Options without a known kind come after the others.
func position(kind string) int {
	if p, ok := kindOrder[kind]; ok {
		return p
	}
	return len(kindOrder)
}

// withoutPrefix drops the first word when it repeats the words printed in front of the options.
func withoutPrefix(name string, prefixes []string) string {
	for _, p := range prefixes {
		if len(name) <= len(p) || !strings.EqualFold(name[:len(p)], p) || name[len(p)] != ' ' {
			continue
		}
		rest := []rune(strings.TrimSpace(name[len(p):]))
		if len(rest) == 0 {
			return name
		}
		rest[0] = unicode.ToUpper(rest[0])
		return string(rest)
	}
	return name
}

// ForLine writes the options chosen on an order line. The copy in the line's metadata says which
// kind each option is, so it is used when it carries kinds; otherwise the stored modifier rows
// are, when the caller loaded them.
func ForLine(l *ent.POSOrderLine) []string {
	if l == nil {
		return nil
	}
	chosen := FromMetadata(l.Metadata)
	if len(l.Edges.Modifiers) > 0 && !hasKind(chosen) {
		chosen = chosen[:0]
		for _, m := range l.Edges.Modifiers {
			if n := strings.TrimSpace(m.Name); n != "" {
				chosen = append(chosen, Choice{Name: n})
			}
		}
	}
	return Lines(chosen)
}

func hasKind(choices []Choice) bool {
	for _, c := range choices {
		if c.Kind != "" {
			return true
		}
	}
	return false
}

// FromTicketItem reads the lines back from a stored kitchen ticket item, which is JSON.
func FromTicketItem(item map[string]any) []string {
	switch v := item[MetadataKey].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, m := range v {
			if s, ok := m.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func text(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

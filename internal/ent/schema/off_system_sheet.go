package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// OffSystemSheet is a batch of sales written by hand while the till could not be used (C11): a
// photo of the receipt book page or sheet plus the structured lines keyed from it. It waits in an
// approval queue; approval posts each line as a sale on the sheet's business date through the
// sales import path and then hard deletes every photo version from object storage. The lines and
// the audit log stay.
type OffSystemSheet struct {
	ent.Schema
}

func (OffSystemSheet) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}),
		field.UUID("outlet_id", uuid.UUID{}),
		field.Time("business_date").Comment("day the sales happened"),
		field.String("book_number").Optional().Comment("manual receipt book the sheet comes from"),
		field.Int("series_start").Optional().Nillable().Comment("first receipt number of the book"),
		field.Int("series_end").Optional().Nillable().Comment("last receipt number of the book"),
		field.Float("sheet_total").Default(0).Comment("total written on the sheet"),
		field.Float("bank_total").Optional().Nillable().Comment("money seen in the bank for the sheet, when known"),
		field.String("currency").Optional(),
		field.Enum("status").Values("draft", "submitted", "returned", "approved", "rejected").Default("draft"),
		field.Int("version").Default(0).Comment("current photo version; 0 = no photo yet"),
		field.JSON("photos", []map[string]any{}).Optional().Comment("photo versions: version, key, uploaded_by, uploaded_at; emptied on approval"),
		field.Text("note").Optional(),
		field.Text("reject_reason").Optional(),
		field.UUID("created_by", uuid.UUID{}),
		field.UUID("decided_by", uuid.UUID{}).Optional().Nillable(),
		field.Time("decided_at").Optional().Nillable(),
		field.Time("photos_deleted_at").Optional().Nillable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (OffSystemSheet) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("lines", OffSystemSheetLine.Type),
	}
}

func (OffSystemSheet) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "status", "business_date"),
		index.Fields("tenant_id", "outlet_id", "book_number"),
	}
}

// OffSystemSheetLine is one hand-written receipt on a sheet.
type OffSystemSheetLine struct {
	ent.Schema
}

func (OffSystemSheetLine) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}),
		field.UUID("sheet_id", uuid.UUID{}),
		field.String("receipt_number").NotEmpty(),
		field.String("customer_name").Optional(),
		field.String("customer_phone").Optional(),
		field.Float("amount").Default(0),
		field.String("payment_method").Optional().Comment("cash | mpesa | card | bank | on_account; empty = imported as due"),
		field.String("payment_reference").Optional(),
		field.JSON("items", []map[string]any{}).Optional().Comment("sku, name, quantity, unit_price"),
		field.JSON("flags", []string{}).Optional().Comment("duplicate | out_of_series | repeated_in_sheet | amount_mismatch | no_items"),
		field.String("posted_order_number").Optional(),
		field.UUID("posted_order_id", uuid.UUID{}).Optional().Nillable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (OffSystemSheetLine) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("sheet", OffSystemSheet.Type).Ref("lines").Field("sheet_id").Unique().Required(),
	}
}

func (OffSystemSheetLine) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "receipt_number"),
		index.Fields("sheet_id"),
	}
}

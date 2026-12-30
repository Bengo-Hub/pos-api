package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// POSReturn models a structured return/exchange against an original order.
type POSReturn struct {
	ent.Schema
}

func (POSReturn) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("tenant_id", uuid.UUID{}),
		field.UUID("outlet_id", uuid.UUID{}),
		field.UUID("order_id", uuid.UUID{}).
			Comment("Original order being returned"),
		field.String("return_number").
			NotEmpty(),
		field.Enum("return_type").
			Values("refund", "exchange", "store_credit").
			Default("refund"),
		field.Enum("status").
			Values("pending", "approved", "rejected", "completed").
			Default("pending"),
		field.String("reason").
			Optional(),
		field.Enum("reason_code").
			Values("changed_mind", "defective", "damaged", "wrong_item", "expired", "other").
			Optional().
			Nillable(),
		field.Float("refund_amount").
			Default(0).
			Comment("Monetary amount to refund; 0 for exchange/store_credit"),
		field.UUID("exchange_order_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("New order created for an exchange return"),
		field.UUID("requested_by", uuid.UUID{}).
			Comment("Staff member who initiated the return"),
		field.UUID("approved_by", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Manager who approved/rejected"),
		field.Enum("refund_channel").
			// mtn_momo_manual, airtel_money_manual, other_manual, card_manual and mpesa_manual
			// refund a sale the way it was paid; room_folio credits a room-charged sale back to
			// the open stay's folio (2026-11-12); loyalty is a return wholly paid with loyalty
			// points, which come back as points (2026-12-30). The column is a plain varchar with
			// no CHECK constraint, so the new values need no DDL.
			Values("cash", "mpesa", "bank", "cheque", "store_credit", "offset_invoice",
				"mtn_momo_manual", "airtel_money_manual", "other_manual", "card_manual", "mpesa_manual", "room_folio", "loyalty").
			Optional().
			Nillable().
			Comment("How the refund is settled to the customer; passed to treasury as refund_channel and surfaced as the returns-list refund_method column"),
		field.String("treasury_refund_ref").
			Optional().
			Nillable().
			Comment("Payment processor refund reference from treasury-api"),
		field.JSON("metadata", map[string]any{}).
			Default(map[string]any{}),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

func (POSReturn) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("lines", POSReturnLine.Type),
	}
}

func (POSReturn) Indexes() []ent.Index {
	return []ent.Index{
		// return_number is unique PER TENANT, not globally — sequences start at "000001" for
		// every tenant, so a bare field-level .Unique() on return_number (removed 2026-08-05
		// after a live cross-tenant collision: codevertex-demo's first-ever return couldn't be
		// created because boi-enterprises already held "000001") would eventually collide for
		// any two tenants. This composite index is the only uniqueness constraint that belongs
		// here.
		index.Fields("tenant_id", "return_number").Unique(),
		index.Fields("tenant_id", "order_id"),
	}
}

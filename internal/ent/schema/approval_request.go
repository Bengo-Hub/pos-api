package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// ApprovalRequest is a cashier action beyond the till's limits (C32), waiting for the approvers
// the tenant's approval ladder names. POS approvals live here only; the request is approved level
// by level (branch manager, then HQ accounts or brand manager, then owner, as configured), each by
// inbox Approve, password or PIN step-up, staff card scan or a one-time code. The cashier's
// original action then retries with the request id, which consumes it once.
type ApprovalRequest struct {
	ent.Schema
}

func (ApprovalRequest) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}),
		field.UUID("outlet_id", uuid.UUID{}).Optional().Nillable(),
		field.String("device_id").Optional().Comment("till the request came from, when known"),
		field.String("action").NotEmpty().Comment("discount | price_override | void | return | credit_sale | drawer_open | supplier_payment | rule_change"),
		field.Float("amount").Default(0),
		field.String("currency").Optional(),
		field.UUID("requested_by", uuid.UUID{}),
		field.String("requested_by_name").Optional(),
		field.Text("reason").Optional(),
		field.String("entity_type").Optional(),
		field.String("entity_id").Optional(),
		field.JSON("context", map[string]any{}).Optional().Comment("what the cashier was doing: order lines, customer, limit hit"),
		field.JSON("levels", []string{}).Optional().Comment("ladder level keys, in order"),
		field.Int("approvals_per_level").Default(1),
		field.Int("current_level").Default(0),
		field.JSON("approvals", []map[string]any{}).Optional().Comment("each approval: level, user_id, name, method, at"),
		field.Enum("status").Values("pending", "approved", "declined", "cancelled", "expired", "consumed").Default("pending"),
		field.Bool("critical").Default(false).Comment("owner must be the final approver"),
		field.UUID("decided_by", uuid.UUID{}).Optional().Nillable(),
		field.Text("decline_reason").Optional(),
		field.Time("decided_at").Optional().Nillable(),
		field.Time("consumed_at").Optional().Nillable(),
		field.Time("expires_at"),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (ApprovalRequest) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "status", "created_at"),
		index.Fields("tenant_id", "requested_by"),
	}
}

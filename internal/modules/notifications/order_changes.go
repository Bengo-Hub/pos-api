package notifications

import (
	"context"
	"sync"
	"time"

	entgo "entgo.io/ent"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
)

// orderChangeWait gathers the changes of one sale (order, lines, payment) into one message. It also
// gives the read replica, which the sales lists read from, the moment it needs to catch up.
const orderChangeWait = 500 * time.Millisecond

// OrderChanges tells the open screens of a company that its orders changed, so a sale posted on one
// device shows on the others without a reload. It watches the orders themselves (Hook), so no code
// path that writes one can forget to say so.
//
// The message (orders_changed) carries no order: a screen loads its own list again, with its own
// filters and rights.
type OrderChanges struct {
	tell func(tenantID uuid.UUID)
	wait time.Duration
	log  *zap.Logger

	mu  sync.Mutex
	due map[uuid.UUID]bool
}

// NewOrderChanges announces order changes on the hub.
func NewOrderChanges(hub *Hub, log *zap.Logger) *OrderChanges {
	return newOrderChanges(orderChangeWait, log, func(tenantID uuid.UUID) {
		hub.BroadcastToTenant(tenantID, Message{Type: "orders_changed", Payload: map[string]any{"tenant_id": tenantID}})
	})
}

func newOrderChanges(wait time.Duration, log *zap.Logger, tell func(uuid.UUID)) *OrderChanges {
	return &OrderChanges{tell: tell, wait: wait, log: log.Named("order_changes"), due: map[uuid.UUID]bool{}}
}

// changed sends one message per company for everything that changes within the wait.
func (c *OrderChanges) changed(tenants []uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range tenants {
		if id == uuid.Nil || c.due[id] {
			continue
		}
		c.due[id] = true
		time.AfterFunc(c.wait, func() {
			c.mu.Lock()
			delete(c.due, id)
			c.mu.Unlock()
			c.tell(id)
		})
	}
}

// Hook watches the writes to orders. Register it on client.POSOrder. A write inside a transaction
// counts once the transaction is committed.
func (c *OrderChanges) Hook() ent.Hook {
	return func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			mu, ok := m.(*ent.POSOrderMutation)
			if !ok {
				return next.Mutate(ctx, m)
			}
			var tenants []uuid.UUID
			if !m.Op().Is(entgo.OpCreate | entgo.OpUpdateOne) {
				tenants = c.tenantsOf(ctx, mu) // such a write returns a count, not the orders
			}
			v, err := next.Mutate(ctx, m)
			if err != nil {
				return v, err
			}
			if o, ok := v.(*ent.POSOrder); ok {
				tenants = []uuid.UUID{o.TenantID}
			}
			tx, txErr := mu.Tx()
			if txErr != nil { // not in a transaction
				c.changed(tenants)
				return v, nil
			}
			tx.OnCommit(func(next ent.Committer) ent.Committer {
				return ent.CommitFunc(func(ctx context.Context, tx *ent.Tx) error {
					err := next.Commit(ctx, tx)
					if err == nil {
						c.changed(tenants)
					}
					return err
				})
			})
			return v, nil
		})
	}
}

// tenantsOf finds the companies of the orders a bulk write is about to touch. Without an answer the
// write goes on and the screens catch up at their next reload.
func (c *OrderChanges) tenantsOf(ctx context.Context, m *ent.POSOrderMutation) []uuid.UUID {
	ids, err := m.IDs(ctx)
	if err != nil || len(ids) == 0 {
		return nil
	}
	var rows []struct {
		TenantID uuid.UUID `json:"tenant_id"`
	}
	if err := m.Client().POSOrder.Query().Where(entposorder.IDIn(ids...)).GroupBy(entposorder.FieldTenantID).Scan(ctx, &rows); err != nil {
		c.log.Warn("the company of a changed order is not known", zap.Error(err))
		return nil
	}
	out := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		out[i] = r.TenantID
	}
	return out
}

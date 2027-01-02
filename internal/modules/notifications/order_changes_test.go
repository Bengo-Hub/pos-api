package notifications

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"modernc.org/sqlite"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/enttest"
	entposorder "github.com/bengobox/pos-service/internal/ent/posorder"
)

// Pure Go sqlite registered as "sqlite3" for ent, the same shim other packages use.
type sqlite3Driver struct{ *sqlite.Driver }

func (d sqlite3Driver) Open(name string) (driver.Conn, error) {
	conn, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	if execer, ok := conn.(interface {
		Exec(string, []driver.Value) (driver.Result, error)
	}); ok {
		if _, err := execer.Exec("PRAGMA foreign_keys = ON;", nil); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func init() { sql.Register("sqlite3", sqlite3Driver{Driver: &sqlite.Driver{}}) }

// A sale posted, paid or deleted on one device is announced to the other screens of that company, once
// it is saved, and to nobody else.
func TestOrderChangesAreAnnounced(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", filepath.Join(t.TempDir(), "orders.sqlite"))
	t.Cleanup(func() { _ = client.Close() })
	hub := NewHub(zap.NewNop())
	changes := NewOrderChanges(hub, zap.NewNop())
	changes.wait = 100 * time.Millisecond
	client.POSOrder.Use(changes.Hook())

	ours := uuid.New()
	screen := hub.fan.Subscribe(ours.String(), userScope(uuid.New()))
	stranger := hub.fan.Subscribe(uuid.NewString(), userScope(uuid.New()))
	told := func(what string, sub *eventslib.Sub, want int) {
		t.Helper()
		time.Sleep(3 * changes.wait)
		n := 0
		for ; len(sub.C) > 0; n++ {
			var msg Message
			if err := json.Unmarshal(<-sub.C, &msg); err != nil || msg.Type != "orders_changed" {
				t.Errorf("%s: message %+v (%v)", what, msg, err)
			}
		}
		if n != want {
			t.Errorf("%s: %d messages, want %d", what, n, want)
		}
	}
	post := func(c *ent.Client, number string) *ent.POSOrder {
		return c.POSOrder.Create().SetTenantID(ours).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
			SetOrderNumber(number).SetSubtotal(100).SetTaxTotal(0).SetTotalAmount(100).SaveX(ctx)
	}

	first := post(client, "1")
	first.Update().SetPaidTotal(100).ExecX(ctx)
	told("posted and paid at once", screen, 1)

	client.POSOrder.Update().Where(entposorder.ID(first.ID)).SetStatus("completed").ExecX(ctx)
	told("changed by a bulk write", screen, 1)

	tx, err := client.Tx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	post(tx.Client(), "2")
	told("not committed yet", screen, 0)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	told("committed", screen, 1)

	if tx, err = client.Tx(ctx); err != nil {
		t.Fatal(err)
	}
	post(tx.Client(), "3")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	told("rolled back", screen, 0)

	client.POSOrder.DeleteOneID(first.ID).ExecX(ctx)
	told("deleted", screen, 1)
	told("another company", stranger, 0)
}

package catalog

import (
	"context"
	"testing"

	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// A change to the choices on a dish carries no item fields. The tills must load the menu again, and
// the dish itself must not be touched: the handler has no database here, so a write would panic.
func TestChoiceChangeReloadsTheMenu(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	h := NewInventoryEventHandler(nil, nil, rdb, zap.NewNop())

	tenant := uuid.New()
	cached := "pos:catalogsrc:" + tenant.String() + ":outlet"
	send := func(payload map[string]any) {
		t.Helper()
		if err := mr.Set(cached, "menu"); err != nil {
			t.Fatal(err)
		}
		if err := h.syncCatalogItem(ctx, &sharedevents.Event{TenantID: tenant, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}

	send(map[string]any{"item_id": uuid.NewString(), "reason": "something_else"})
	if !mr.Exists(cached) || mr.Exists(CatalogStockVersionKey(tenant.String())) {
		t.Fatal("an unknown message without an item code must change nothing")
	}

	send(map[string]any{"item_id": uuid.NewString(), "reason": "modifier_group_created"})
	if mr.Exists(cached) {
		t.Fatal("the cached menu should be gone")
	}
	if !mr.Exists(CatalogStockVersionKey(tenant.String())) {
		t.Fatal("the menu version should change, so that the tills load it again")
	}
}

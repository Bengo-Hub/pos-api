package identity

import (
	"testing"

	sharedevents "github.com/Bengo-Hub/shared-events"

	"github.com/bengobox/pos-service/internal/modules/tenant"
)

func TestOutletAddressJSONKeepsTheOwnBrandName(t *testing.T) {
	event := func(meta map[string]any) *sharedevents.Event {
		return &sharedevents.Event{Payload: map[string]any{"name": "Lakeside Rooms", "metadata": meta}}
	}
	own := event(map[string]any{"brand": map[string]any{"sender": "own", "name": "Lakeside"}})
	addr := outletAddressJSON(map[string]any{"street": "Pier Road"}, own)
	if addr[tenant.OwnBrandNameKey] != "Lakeside" || addr["street"] != "Pier Road" {
		t.Fatalf("own brand name kept with the address: %v", addr)
	}
	if again := outletAddressJSON(addr, own); again != nil {
		t.Fatalf("nothing changed, nothing to write: %v", again)
	}
	noName := outletAddressJSON(nil, event(map[string]any{"brand": map[string]any{"sender": "own"}}))
	if noName[tenant.OwnBrandNameKey] != "Lakeside Rooms" {
		t.Fatalf("a brand with no name uses the outlet's: %v", noName)
	}
	back := outletAddressJSON(addr, event(map[string]any{"brand": map[string]any{"sender": "inherit", "name": "Lakeside"}}))
	if _, still := back[tenant.OwnBrandNameKey]; back == nil || still {
		t.Fatalf("a branch again prints as its tenant: %v", back)
	}
	if got := outletAddressJSON(addr, event(nil)); got != nil {
		t.Fatalf("an event without metadata changes nothing: %v", got)
	}
}

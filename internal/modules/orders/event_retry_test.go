package orders

import (
	"testing"
	"time"
)

func TestRetryDelay(t *testing.T) {
	for delivered, want := range map[uint64]time.Duration{0: 5 * time.Second, 1: 5 * time.Second, 2: time.Minute, 4: 30 * time.Minute} {
		if got, ok := retryDelay(delivered, orderEventRetryDelays); !ok || got != want {
			t.Errorf("after delivery %d: %v %v, want %v", delivered, got, ok, want)
		}
	}
	// The consumers are created with MaxDeliver 5, so the fifth failure is the last.
	if _, ok := retryDelay(5, orderEventRetryDelays); ok {
		t.Error("a sixth delivery never comes")
	}
	total := func(delays []time.Duration) (sum time.Duration) {
		for _, d := range delays {
			sum += d
		}
		return sum
	}
	if total(itemsChangedRetryDelays) <= total(orderEventRetryDelays) {
		t.Error("an item change must keep trying for longer than the order it belongs to")
	}
}

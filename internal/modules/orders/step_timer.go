package orders

import (
	"time"

	"go.uber.org/zap"
)

// StepTimer notes how long each part of posting an order took, so that a slow sale says in the log
// where the time went. All methods work on a nil timer, for callers that do not measure.
type StepTimer struct {
	start, last time.Time
	steps       []zap.Field
}

// NewStepTimer starts a timer.
func NewStepTimer() *StepTimer {
	now := time.Now()
	return &StepTimer{start: now, last: now}
}

// Mark closes the part that ran since the last mark (or the start) under the given name.
func (t *StepTimer) Mark(step string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.steps = append(t.steps, zap.Int64(step+"_ms", now.Sub(t.last).Milliseconds()))
	t.last = now
}

// LogIfSlow writes the parts when the whole took at least limit.
func (t *StepTimer) LogIfSlow(log *zap.Logger, msg string, limit time.Duration, about ...zap.Field) {
	if t == nil {
		return
	}
	total := time.Since(t.start)
	if total < limit {
		return
	}
	log.Info(msg, append(append(about, zap.Int64("total_ms", total.Milliseconds())), t.steps...)...)
}

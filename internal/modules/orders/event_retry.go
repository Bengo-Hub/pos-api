package orders

import (
	"time"

	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// orderEventRetryDelays spaces the redeliveries of an online order's events over about 36 minutes,
// so a short database or network outage does not cost the outlet an order. Without a delay all five
// deliveries were used up within a second.
//
// The consumers allow five deliveries, which is these four plus the first. Do not add a delay
// without a new durable name: NATS refuses to attach to an existing consumer with another
// MaxDeliver, and the subscription would not start.
var orderEventRetryDelays = []time.Duration{5 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute}

// retryDelay is the wait after the delivered-th delivery of a message failed; ok is false when that
// was the last one.
func retryDelay(delivered uint64, delays []time.Duration) (delay time.Duration, ok bool) {
	attempt := int(max(delivered, 1)) - 1
	if attempt >= len(delays) {
		return 0, false
	}
	return delays[attempt], true
}

// RetryEvent is retryOrDrop on the online order schedule, for the other modules' subscribers. Their
// consumers must allow at least five deliveries.
func RetryEvent(log *zap.Logger, msg *nats.Msg, what string, err error, fields ...zap.Field) {
	retryOrDrop(log, msg, orderEventRetryDelays, what, err, fields...)
}

// retryOrDrop sends a message whose handling failed back to the queue for later, or drops it after
// the last delivery. what names the event for whoever reads the log.
func retryOrDrop(log *zap.Logger, msg *nats.Msg, delays []time.Duration, what string, err error, fields ...zap.Field) {
	var delivered uint64
	if md, mErr := msg.Metadata(); mErr == nil {
		delivered = md.NumDelivered
	}
	fields = append(fields, zap.String("subject", msg.Subject), zap.Uint64("delivery", delivered), zap.Error(err))
	delay, ok := retryDelay(delivered, delays)
	if !ok {
		log.Error(what+": given up, bring the outlet's copy in line by hand", fields...)
		_ = msg.Term()
		return
	}
	log.Warn(what+": failed, will retry", append(fields, zap.Duration("retry_in", delay))...)
	_ = msg.NakWithDelay(delay)
}

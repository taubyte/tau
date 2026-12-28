package queue

import (
	"math"
	"time"
)

// maxDuration is the longest representable delay.
const maxDuration = time.Duration(math.MaxInt64)

// backoff is the delay before delivery n+1, given that delivery n just failed:
// RetryInterval * RetryFactor^(n-1), capped by RetryCeiling. A zero interval means
// the visibility timeout alone governs, so it returns zero. A zero attempts is
// treated as the first.
func backoff(cfg Config, attempts uint32) time.Duration {
	if cfg.RetryInterval == 0 {
		return 0
	}
	if attempts > 0 {
		attempts--
	}

	ceiling := maxDuration
	if cfg.RetryCeiling > 0 {
		ceiling = cfg.RetryCeiling
	}

	// math.Pow reaches +Inf long before a duration overflows, and converting
	// either +Inf or a float at or above 2^63 to an int64 is undefined, so the
	// comparison is made in float space and the cap is returned as itself.
	d := float64(cfg.RetryInterval) * math.Pow(cfg.RetryFactor, float64(attempts))
	if !(d < float64(ceiling)) { // also catches NaN and +Inf
		return ceiling
	}
	return time.Duration(d)
}

// horizon is the latest an item can still be out with a consumer, from its claim
// for attempt n that ends at deadline: each attempt it has left can wait a retry
// delay and hold a visibility timeout. backoff only grows or only shrinks with the
// attempt, so the larger of the first and last delay bounds every one between, and
// the bound costs the same for any number of attempts.
func horizon(cfg Config, n uint32, deadline time.Time) time.Time {
	if n >= cfg.MaxAttempts {
		return deadline
	}
	pause := max(backoff(cfg, n), backoff(cfg, cfg.MaxAttempts-1))
	each := sumClamped(cfg.VisibilityTimeout, pause)
	return addClamped(deadline, timesClamped(each, cfg.MaxAttempts-n))
}

// sumClamped is a+b for durations that are not negative, held at the longest one.
func sumClamped(a, b time.Duration) time.Duration {
	if a > maxDuration-b {
		return maxDuration
	}
	return a + b
}

// timesClamped is d*n for a duration that is not negative, held at the longest one.
func timesClamped(d time.Duration, n uint32) time.Duration {
	if d > 0 && int64(n) > int64(maxDuration/d) {
		return maxDuration
	}
	return d * time.Duration(n)
}

// unixNanos is t as a record stores it: zero for no time or one before the epoch,
// and the end of time for one past what nanoseconds can say.
func unixNanos(t time.Time) int64 {
	switch {
	case t.IsZero() || t.Before(time.Unix(0, 0)):
		return 0
	case t.After(time.Unix(0, math.MaxInt64)):
		return math.MaxInt64
	}
	return t.UnixNano()
}

// addClamped is t+d without wrapping past the end of the representable range,
// which an uncapped exponential backoff will otherwise reach.
func addClamped(t time.Time, d time.Duration) time.Time {
	nanos := t.UnixNano()
	if d > 0 && nanos > math.MaxInt64-int64(d) {
		return time.Unix(0, math.MaxInt64)
	}
	return time.Unix(0, nanos+int64(d))
}

package ratelimit

import (
	"fmt"
	"math"
	"time"
)

// FlowConfig configures a continuous token bucket and optional concurrency cap
// for a flow class.
type FlowConfig struct {
	RPM         int
	Burst       int
	MaxInflight int
}

// Validate checks that RPM and Burst are positive so token math is well-defined
// and Retry-After can never overflow or turn negative, and that MaxInflight is
// non-negative (0 disables the concurrency cap for the flow).
func (c FlowConfig) Validate(name string) error {
	if c.RPM < 1 {
		return fmt.Errorf("rate_limit.%s.rpm must be >= 1, got %d", name, c.RPM)
	}
	if c.Burst < 1 {
		return fmt.Errorf("rate_limit.%s.burst must be >= 1, got %d", name, c.Burst)
	}
	if c.MaxInflight < 0 {
		return fmt.Errorf("rate_limit.%s.max_inflight must be >= 0, got %d", name, c.MaxInflight)
	}
	return nil
}

// Decision describes the outcome of a single rate-limit check.
type Decision struct {
	Allowed    bool
	Exempt     bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration
	ResetAt    time.Time
}

type bucket struct {
	key        string
	limit      int
	capacity   float64
	refillRate float64 // tokens per second
	tokens     float64
	lastRefill time.Time
}

func newBucket(key string, cfg FlowConfig, now time.Time) *bucket {
	return &bucket{
		key:        key,
		limit:      cfg.RPM,
		capacity:   float64(cfg.Burst),
		refillRate: float64(cfg.RPM) / 60.0,
		tokens:     float64(cfg.Burst),
		lastRefill: now,
	}
}

func (b *bucket) effectiveTokens(now time.Time) float64 {
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed <= 0 {
		return b.tokens
	}
	return min(b.capacity, b.tokens+elapsed*b.refillRate)
}

func (b *bucket) refill(now time.Time) {
	if now.After(b.lastRefill) {
		b.tokens = b.effectiveTokens(now)
		b.lastRefill = now
	}
}

// isFull reports whether the bucket has refilled to full capacity at now.
// Only full buckets are safe to evict or sweep without resetting an active limit.
func (b *bucket) isFull(now time.Time) bool {
	return b.effectiveTokens(now) >= b.capacity
}

func (b *bucket) allow(now time.Time) Decision {
	// Defensive guard in case a bucket is constructed without Validate.
	if b.refillRate <= 0 || math.IsNaN(b.refillRate) || math.IsInf(b.refillRate, 0) || b.capacity < 1 {
		return Decision{
			Allowed:    false,
			Limit:      b.limit,
			Remaining:  0,
			RetryAfter: time.Second,
			ResetAt:    now.Add(time.Second),
		}
	}

	b.refill(now)

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		fullIn := durationFromSeconds((b.capacity - b.tokens) / b.refillRate)
		return Decision{
			Allowed:   true,
			Limit:     b.limit,
			Remaining: int(math.Floor(b.tokens)),
			ResetAt:   now.Add(fullIn),
		}
	}

	wait := durationFromSeconds((1.0 - b.tokens) / b.refillRate)
	if wait < time.Nanosecond {
		wait = time.Nanosecond
	}
	return Decision{
		Allowed:    false,
		Limit:      b.limit,
		Remaining:  0,
		RetryAfter: wait,
		ResetAt:    now.Add(wait),
	}
}

func durationFromSeconds(sec float64) time.Duration {
	if sec <= 0 || math.IsNaN(sec) {
		return 0
	}
	if math.IsInf(sec, 1) || sec >= float64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(sec * float64(time.Second))
}

// retryAfterSeconds rounds d up to whole seconds with a minimum of 1, using
// integer arithmetic to avoid floating-point rounding drift.
func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	// Guard against overflow when adding time.Second - 1 near MaxInt64.
	if d > time.Duration(math.MaxInt64)-time.Second+1 {
		return math.MaxInt
	}
	secs := (d + time.Second - 1) / time.Second
	if secs < 1 {
		return 1
	}
	return int(secs)
}

// resetUnixSeconds rounds t up to whole Unix seconds so X-RateLimit-Reset is
// never slightly in the past relative to sub-second refill deadlines.
func resetUnixSeconds(t time.Time) int64 {
	if t.Nanosecond() > 0 {
		return t.Truncate(time.Second).Add(time.Second).Unix()
	}
	return t.Unix()
}

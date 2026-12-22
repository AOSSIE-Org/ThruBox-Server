package ratelimit

import (
	"math"
	"testing"
	"time"
)

func TestFlowConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     FlowConfig
		wantErr bool
	}{
		{name: "valid", cfg: FlowConfig{RPM: 30, Burst: 10}},
		{name: "zero max_inflight allowed", cfg: FlowConfig{RPM: 30, Burst: 10, MaxInflight: 0}},
		{name: "positive max_inflight allowed", cfg: FlowConfig{RPM: 30, Burst: 10, MaxInflight: 8}},
		{name: "negative max_inflight rejected", cfg: FlowConfig{RPM: 30, Burst: 10, MaxInflight: -1}, wantErr: true},
		{name: "zero rpm rejected", cfg: FlowConfig{RPM: 0, Burst: 10}, wantErr: true},
		{name: "negative rpm rejected", cfg: FlowConfig{RPM: -5, Burst: 10}, wantErr: true},
		{name: "zero burst rejected", cfg: FlowConfig{RPM: 30, Burst: 0}, wantErr: true},
		{name: "negative burst rejected", cfg: FlowConfig{RPM: 30, Burst: -1}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate("test")
			if tc.wantErr && err == nil {
				t.Errorf("Validate() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate() unexpected error: %v", err)
			}
		})
	}
}

func TestBucket_RefillAndRetryAfter(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	b := newBucket("client1", FlowConfig{RPM: 60, Burst: 2}, start) // 1 token/sec

	d1 := b.allow(start)
	if !d1.Allowed || d1.Remaining != 1 || d1.Limit != 60 {
		t.Fatalf("d1 = %+v, want allowed remaining=1 limit=60", d1)
	}

	d2 := b.allow(start)
	if !d2.Allowed || d2.Remaining != 0 {
		t.Fatalf("d2 = %+v, want allowed remaining=0", d2)
	}

	d3 := b.allow(start)
	if d3.Allowed {
		t.Fatalf("d3 = %+v, want denied", d3)
	}
	if d3.RetryAfter != time.Second {
		t.Errorf("d3.RetryAfter = %v, want 1s", d3.RetryAfter)
	}
	if got := retryAfterSeconds(d3.RetryAfter); got != 1 {
		t.Errorf("retryAfterSeconds = %d, want 1", got)
	}

	// Half a second later, still denied with ~500ms wait -> rounded up to 1s.
	d4 := b.allow(start.Add(500 * time.Millisecond))
	if d4.Allowed {
		t.Fatalf("d4 = %+v, want denied at +500ms", d4)
	}
	if got := retryAfterSeconds(d4.RetryAfter); got != 1 {
		t.Errorf("retryAfterSeconds(d4) = %d, want 1", got)
	}

	// At +1s, one full token has refilled.
	d5 := b.allow(start.Add(time.Second))
	if !d5.Allowed || d5.Remaining != 0 {
		t.Fatalf("d5 = %+v, want allowed at +1s", d5)
	}

	// Clock moving backwards must not reduce tokens or panic.
	d6 := b.allow(start.Add(-10 * time.Second))
	if d6.Allowed {
		t.Fatalf("d6 = %+v, want denied on clock regression", d6)
	}

	// After 10s idle, bucket refills back to full capacity (2).
	if !b.isFull(start.Add(10 * time.Second)) {
		t.Error("expected bucket to be full after 10s")
	}
}

func TestBucket_DegenerateConfigFailsClosed(t *testing.T) {
	now := time.Now()
	b := &bucket{key: "bad", limit: 0, capacity: 0, refillRate: 0, tokens: 0, lastRefill: now}
	dec := b.allow(now)
	if dec.Allowed {
		t.Fatal("expected degenerate bucket to deny")
	}
	if dec.RetryAfter <= 0 {
		t.Errorf("RetryAfter = %v, want > 0", dec.RetryAfter)
	}
	if got := retryAfterSeconds(dec.RetryAfter); got < 1 {
		t.Errorf("retryAfterSeconds = %d, want >= 1", got)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want int
	}{
		{0, 1},
		{-time.Second, 1},
		{time.Nanosecond, 1},
		{time.Second, 1},
		{time.Second + time.Millisecond, 2},
		{2500 * time.Millisecond, 3},
		{time.Duration(math.MaxInt64), math.MaxInt},
	}
	for _, tc := range tests {
		if got := retryAfterSeconds(tc.d); got != tc.want {
			t.Errorf("retryAfterSeconds(%v) = %d, want %d", tc.d, got, tc.want)
		}
	}
}

package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AOSSIE-Org/ThruBox-Server/internal/middleware"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestLimiter_ConfigValidation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBuckets = 1
	if _, err := New(context.Background(), cfg); err == nil {
		t.Error("expected error for MaxBuckets < 2")
	}

	cfg = DefaultConfig()
	cfg.CleanupInterval = 0
	if _, err := New(context.Background(), cfg); err == nil {
		t.Error("expected error for CleanupInterval <= 0")
	}

	cfg = DefaultConfig()
	cfg.Write.RPM = 0
	if _, err := New(context.Background(), cfg); err == nil {
		t.Error("expected error for Write.RPM < 1")
	}
}

func TestLimiter_SeparateMapsPreventReadFloodEvictingWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := &fakeClock{now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	cfg := DefaultConfig()
	cfg.MaxBuckets = 10 // write=3, read=7
	cfg.Write = FlowConfig{RPM: 6, Burst: 1}
	cfg.Read = FlowConfig{RPM: 60, Burst: 1}
	cfg.Now = clk.Now

	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Exhaust writer's single token.
	if dec := lim.Allow(FlowWrite, "writer"); !dec.Allowed {
		t.Fatal("first write should succeed")
	}
	if dec := lim.Allow(FlowWrite, "writer"); dec.Allowed {
		t.Fatal("second write should be limited")
	}

	// Flood reads with many unique clients far exceeding total MaxBuckets.
	for i := 0; i < 100; i++ {
		lim.Allow(FlowRead, fmt.Sprintf("198.51.100.%d", i))
	}

	wCount, rCount := lim.Stats()
	if wCount != 1 {
		t.Errorf("write buckets = %d, want 1", wCount)
	}
	if rCount != 7 {
		t.Errorf("read buckets = %d, want 7 (70%% of 10)", rCount)
	}

	// Writer must still be limited (read flood did not evict it).
	if dec := lim.Allow(FlowWrite, "writer"); dec.Allowed {
		t.Error("writer bucket was evicted/reset by read flood")
	}
}

func TestLimiter_IdleFirstEvictionAndSweeperPreservesDepletedBuckets(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := &fakeClock{now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	cfg := DefaultConfig()
	cfg.MaxBuckets = 10 // write=3, read=7
	// Low RPM (1 token per minute) with burst 5 => full refill takes 5 minutes.
	cfg.Write = FlowConfig{RPM: 1, Burst: 5}
	cfg.Now = clk.Now

	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Client A depletes all 5 tokens (needs 5 full minutes to refill).
	for i := 0; i < 5; i++ {
		if dec := lim.Allow(FlowWrite, "A"); !dec.Allowed {
			t.Fatalf("A request %d should be allowed", i)
		}
	}
	// Client B uses 1 token (needs only 1 minute to refill).
	lim.Allow(FlowWrite, "B")
	// Client C uses 1 token (needs only 1 minute to refill).
	lim.Allow(FlowWrite, "C")

	// After 2 minutes, B and C are full, A is still depleted (2/5 tokens).
	clk.Advance(2 * time.Minute)

	// Adding D must evict B or C (idle/full), NOT A (still depleted).
	lim.Allow(FlowWrite, "D")
	// Verify A's remaining tokens were not reset to 5.
	allowedAfterEvict := 0
	for i := 0; i < 5; i++ {
		if lim.Allow(FlowWrite, "A").Allowed {
			allowedAfterEvict++
		}
	}
	if allowedAfterEvict != 2 {
		t.Errorf("A allowed %d times after eviction, want 2 (bucket should not have been reset)", allowedAfterEvict)
	}

	// Now A is at 0 tokens again. Sweeping at +1m must remove full D/B/C but keep A.
	clk.Advance(1 * time.Minute)
	removed := lim.Sweep()
	if removed == 0 {
		t.Error("expected sweeper to remove at least one full bucket")
	}
	// A should have only 1 token (not reset to 5).
	if !lim.Allow(FlowWrite, "A").Allowed {
		t.Error("A should have 1 token after +1m")
	}
	if lim.Allow(FlowWrite, "A").Allowed {
		t.Error("A should be denied after using its 1 refilled token (sweeper reset it)")
	}
}

func TestLimiter_UnmatchedUsesSharedBucket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Unmatched = FlowConfig{RPM: 60, Burst: 2}
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := newTestMux()
	h := lim.Middleware(mux)(mux)

	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/scan/%d", i), nil)
		r.RemoteAddr = fmt.Sprintf("203.0.113.%d:1234", i)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		want := http.StatusNotFound
		if i >= 2 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Errorf("req %d: status = %d, want %d", i, rec.Code, want)
		}
	}

	wCount, rCount := lim.Stats()
	if wCount != 0 || rCount != 0 {
		t.Errorf("unmatched flood polluted per-client maps: write=%d read=%d", wCount, rCount)
	}
}

func TestLimiter_MiddlewareHeadersHealthAndCORS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Write = FlowConfig{RPM: 60, Burst: 1}
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := newTestMux()
	chain := middleware.CORS([]string{"https://app.example.com"}, false)(lim.Middleware(mux)(mux))

	// /health is always exempt and emits no rate-limit headers.
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodGet, "/health", nil)
		r.RemoteAddr = "203.0.113.1:1234"
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("health req %d: status = %d, want 200", i, rec.Code)
		}
		if got := rec.Header().Get("X-RateLimit-Limit"); got != "" {
			t.Errorf("health req %d: X-RateLimit-Limit = %q, want empty", i, got)
		}
	}

	// First POST succeeds with X-RateLimit-* and CORS expose headers.
	r1 := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
	r1.RemoteAddr = "203.0.113.1:1234"
	r1.Header.Set("Origin", "https://app.example.com")
	rec1 := httptest.NewRecorder()
	chain.ServeHTTP(rec1, r1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first POST: status = %d, want 200", rec1.Code)
	}
	if rec1.Header().Get("X-RateLimit-Limit") != "60" {
		t.Errorf("X-RateLimit-Limit = %q, want 60", rec1.Header().Get("X-RateLimit-Limit"))
	}
	if rec1.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Errorf("X-RateLimit-Remaining = %q, want 0", rec1.Header().Get("X-RateLimit-Remaining"))
	}
	if rec1.Header().Get("X-RateLimit-Reset") == "" {
		t.Error("X-RateLimit-Reset missing")
	}

	// Second POST returns 429 with Retry-After exposed via CORS.
	r2 := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
	r2.RemoteAddr = "203.0.113.1:1234"
	r2.Header.Set("Origin", "https://app.example.com")
	rec2 := httptest.NewRecorder()
	chain.ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second POST: status = %d, want 429", rec2.Code)
	}
	retryAfter, err := strconv.Atoi(rec2.Header().Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Errorf("Retry-After = %q, want integer >= 1", rec2.Header().Get("Retry-After"))
	}
	exposed := rec2.Header().Get("Access-Control-Expose-Headers")
	for _, h := range []string{"Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if !strings.Contains(exposed, h) {
			t.Errorf("Access-Control-Expose-Headers = %q, missing %s", exposed, h)
		}
	}
}

func TestLimiter_LogThrottling(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	lt := &logThrottler{interval: 10 * time.Second}

	ok, sup := lt.allow(now)
	if !ok || sup != 0 {
		t.Fatalf("first allow = (%v, %d), want (true, 0)", ok, sup)
	}
	for i := 0; i < 4; i++ {
		if ok, _ := lt.allow(now.Add(time.Second)); ok {
			t.Fatalf("call %d within throttle window should be suppressed", i)
		}
	}
	ok, sup = lt.allow(now.Add(10 * time.Second))
	if !ok || sup != 4 {
		t.Fatalf("after interval allow = (%v, %d), want (true, 4)", ok, sup)
	}
}

func TestLimiter_ConcurrentAccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Write = FlowConfig{RPM: 600, Burst: 100}
	cfg.Read = FlowConfig{RPM: 600, Burst: 100}
	cfg.MaxBuckets = 20
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				key := fmt.Sprintf("198.51.100.%d", (id+i)%30)
				lim.Allow(FlowWrite, key)
				lim.Allow(FlowRead, key)
				if i%10 == 0 {
					lim.Sweep()
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestLimiter_MaxInflightDistributedFlood(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Write = FlowConfig{RPM: 60, Burst: 5, MaxInflight: 1}
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	mux := newTestMux()
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/messages" {
			close(entered)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	})
	h := lim.Middleware(mux)(backend)

	done := make(chan int, 1)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
		r.RemoteAddr = "198.51.100.1:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		done <- rec.Code
	}()

	<-entered

	// Second distinct IP passes its own token bucket, then hits max_inflight=1.
	r2 := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
	r2.RemoteAddr = "198.51.100.2:1234"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("overflow POST status = %d, want 429", rec2.Code)
	}
	if rec2.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q, want 1", rec2.Header().Get("Retry-After"))
	}

	// /health and unmatched requests never consume write in-flight slots.
	for _, target := range []string{"/health", "/missing"} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr = "198.51.100.3:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			t.Errorf("%s should not be blocked by write max_inflight", target)
		}
	}

	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first POST status = %d, want 200", code)
	}

	if w, r := lim.InflightStats(); w != 0 || r != 0 {
		t.Errorf("inflight stats after completion = (%d, %d), want (0, 0)", w, r)
	}
}

func TestLimiter_MaxInflightReleasedOnPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Write = FlowConfig{RPM: 60, Burst: 5, MaxInflight: 1}
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := newTestMux()
	panicker := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	h := lim.Middleware(mux)(panicker)

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		r := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
		r.RemoteAddr = "198.51.100.1:1234"
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()

	if w, r := lim.InflightStats(); w != 0 || r != 0 {
		t.Errorf("inflight stats after panic = (%d, %d), want (0, 0)", w, r)
	}
}

func TestLimiter_DistinctLogThrottlersPerReason(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := &fakeClock{now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	cfg := DefaultConfig()
	cfg.Now = clk.Now
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if ok, _ := lim.shouldLog(FlowWrite, "rate_limit"); !ok {
		t.Fatal("first rate_limit log should be allowed")
	}
	if ok, _ := lim.shouldLog(FlowWrite, "inflight_cap"); !ok {
		t.Fatal("first inflight_cap log should not be suppressed by rate_limit log")
	}
	if ok, _ := lim.shouldLog(FlowWrite, "rate_limit"); ok {
		t.Fatal("second immediate rate_limit log should be suppressed")
	}
}

func TestLimiter_MiddlewareOrderCORSBeforeRateLimiterBeforeAPIKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultConfig()
	cfg.Write = FlowConfig{RPM: 60, Burst: 1, MaxInflight: 1}
	lim, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := newTestMux()
	chain := http.Handler(mux)
	chain = middleware.APIKeyAuth("secret")(chain)
	chain = lim.Middleware(mux)(chain)
	chain = middleware.CORS([]string{"https://app.example.com"}, true)(chain)

	// Preflight bypasses both RateLimiter and APIKeyAuth.
	pre := httptest.NewRequest(http.MethodOptions, "/api/messages", nil)
	pre.Header.Set("Origin", "https://app.example.com")
	pre.Header.Set("Access-Control-Request-Method", http.MethodPost)
	preRec := httptest.NewRecorder()
	chain.ServeHTTP(preRec, pre)
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", preRec.Code)
	}

	// First invalid-key request gets 401 and consumes the client's write token.
	bad1 := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
	bad1.RemoteAddr = "203.0.113.50:1234"
	bad1.Header.Set("X-API-Key", "wrong")
	bad1Rec := httptest.NewRecorder()
	chain.ServeHTTP(bad1Rec, bad1)
	if bad1Rec.Code != http.StatusUnauthorized {
		t.Fatalf("first bad key status = %d, want 401", bad1Rec.Code)
	}
	if w, r := lim.InflightStats(); w != 0 || r != 0 {
		t.Errorf("401 leaked inflight slot: (%d, %d)", w, r)
	}

	// Second invalid-key request is stopped by RateLimiter with 429 before auth.
	bad2 := httptest.NewRequest(http.MethodPost, "/api/messages", nil)
	bad2.RemoteAddr = "203.0.113.50:1234"
	bad2.Header.Set("X-API-Key", "wrong")
	bad2Rec := httptest.NewRecorder()
	chain.ServeHTTP(bad2Rec, bad2)
	if bad2Rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second bad key status = %d, want 429", bad2Rec.Code)
	}

	// /health remains exempt even with API key enabled.
	health := httptest.NewRequest(http.MethodGet, "/health", nil)
	health.RemoteAddr = "203.0.113.50:1234"
	healthRec := httptest.NewRecorder()
	chain.ServeHTTP(healthRec, health)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", healthRec.Code)
	}
}

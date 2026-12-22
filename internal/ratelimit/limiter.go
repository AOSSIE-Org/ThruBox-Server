package ratelimit

import (
	"container/list"
	"context"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxBuckets caps total tracked client buckets across read and write flows.
	DefaultMaxBuckets = 50000
	// DefaultCleanupInterval is how often the background sweeper removes full buckets.
	DefaultCleanupInterval = 5 * time.Minute
	// DefaultWriteMaxInflight conservatively caps concurrent SQLite writers.
	DefaultWriteMaxInflight = 8
	// DefaultReadMaxInflight caps concurrent reads (WAL handles parallel reads well).
	DefaultReadMaxInflight = 32
	// defaultLogInterval throttles repeated 429 warning logs per flow and reason.
	defaultLogInterval = 10 * time.Second
	// evictScanLimit bounds the idle-first search from the LRU tail so eviction stays O(1).
	evictScanLimit = 64
)

// Config holds parameters for constructing a Limiter.
type Config struct {
	Write                FlowConfig
	Read                 FlowConfig
	Unmatched            FlowConfig
	MaxBuckets           int
	CleanupInterval      time.Duration
	TrustedProxies       []netip.Prefix
	LegacyTrustedProxies int
	LogInterval          time.Duration
	Now                  func() time.Time
}

// DefaultConfig returns sensible starting defaults matching ThruBox Server's
// baseline 30 RPM write limit, higher read polling headroom, bounded memory,
// and conservative per-flow concurrency caps.
func DefaultConfig() Config {
	return Config{
		Write:           FlowConfig{RPM: 30, Burst: 10, MaxInflight: DefaultWriteMaxInflight},
		Read:            FlowConfig{RPM: 60, Burst: 20, MaxInflight: DefaultReadMaxInflight},
		Unmatched:       FlowConfig{RPM: 30, Burst: 10},
		MaxBuckets:      DefaultMaxBuckets,
		CleanupInterval: DefaultCleanupInterval,
		LogInterval:     defaultLogInterval,
	}
}

// Validate checks all limiter settings before startup.
func (c Config) Validate() error {
	if err := c.Write.Validate("write"); err != nil {
		return err
	}
	if err := c.Read.Validate("read"); err != nil {
		return err
	}
	if err := c.Unmatched.Validate("unmatched"); err != nil {
		return err
	}
	if c.MaxBuckets < 2 {
		return fmt.Errorf("rate_limit.max_buckets must be >= 2, got %d", c.MaxBuckets)
	}
	if c.CleanupInterval <= 0 {
		return fmt.Errorf("rate_limit.cleanup_interval must be > 0, got %s", c.CleanupInterval)
	}
	if c.LegacyTrustedProxies < 0 {
		return fmt.Errorf("security.trusted_proxies must be >= 0, got %d", c.LegacyTrustedProxies)
	}
	if c.LogInterval < 0 {
		return fmt.Errorf("rate_limit.log_interval must be >= 0, got %s", c.LogInterval)
	}
	return nil
}

// bucketStore holds bounded per-client token buckets for a single flow class.
// Separate stores prevent a flood on one flow (e.g. reads) from evicting
// buckets belonging to another flow (e.g. writes).
type bucketStore struct {
	mu         sync.Mutex
	cfg        FlowConfig
	maxBuckets int
	buckets    map[string]*list.Element
	lru        *list.List // front = most recently used, back = least recently used
	now        func() time.Time
}

func newBucketStore(cfg FlowConfig, maxBuckets int, now func() time.Time) *bucketStore {
	return &bucketStore{
		cfg:        cfg,
		maxBuckets: maxBuckets,
		buckets:    make(map[string]*list.Element),
		lru:        list.New(),
		now:        now,
	}
}

func (s *bucketStore) allow(key string) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if elem, ok := s.buckets[key]; ok {
		s.lru.MoveToFront(elem)
		return elem.Value.(*bucket).allow(now)
	}

	if len(s.buckets) >= s.maxBuckets {
		s.evictOneLocked(now)
	}

	b := newBucket(key, s.cfg, now)
	elem := s.lru.PushFront(b)
	s.buckets[key] = elem
	return b.allow(now)
}

// evictOneLocked prefers dropping an idle (fully refilled) bucket near the LRU
// tail so active penalized clients cannot easily force a reset. The scan is
// bounded by evictScanLimit to keep insertion O(1).
func (s *bucketStore) evictOneLocked(now time.Time) {
	if s.lru.Len() == 0 {
		return
	}

	var victim *list.Element
	scanned := 0
	for elem := s.lru.Back(); elem != nil && scanned < evictScanLimit; elem = elem.Prev() {
		scanned++
		if elem.Value.(*bucket).isFull(now) {
			victim = elem
			break
		}
	}
	if victim == nil {
		victim = s.lru.Back()
	}

	b := victim.Value.(*bucket)
	s.lru.Remove(victim)
	delete(s.buckets, b.key)
}

// sweep removes only buckets that have refilled to full capacity so low-RPM,
// high-burst buckets are never reset early.
func (s *bucketStore) sweep(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := 0
	for elem := s.lru.Back(); elem != nil; {
		prev := elem.Prev()
		b := elem.Value.(*bucket)
		if b.isFull(now) {
			s.lru.Remove(elem)
			delete(s.buckets, b.key)
			removed++
		}
		elem = prev
	}
	return removed
}

func (s *bucketStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buckets)
}

type logThrottler struct {
	mu         sync.Mutex
	interval   time.Duration
	lastLog    time.Time
	suppressed int64
}

func (t *logThrottler) allow(now time.Time) (bool, int64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.lastLog.IsZero() || now.Sub(t.lastLog) >= t.interval {
		suppressed := t.suppressed
		t.suppressed = 0
		t.lastLog = now
		return true, suppressed
	}
	t.suppressed++
	return false, 0
}

type inflightCap struct {
	max     int64
	current atomic.Int64
}

func (c *inflightCap) acquire() bool {
	if c.max <= 0 {
		return true
	}
	for {
		cur := c.current.Load()
		if cur >= c.max {
			return false
		}
		if c.current.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (c *inflightCap) release() {
	if c.max <= 0 {
		return
	}
	c.current.Add(-1)
}

func (c *inflightCap) count() int64 {
	return c.current.Load()
}

type logKey struct {
	flow   FlowClass
	reason string
}

// Limiter enforces route-classified, per-client token-bucket rate limits and
// optional per-flow concurrency caps with bounded memory and context-managed
// background cleanup.
type Limiter struct {
	write         *bucketStore
	read          *bucketStore
	writeInflight inflightCap
	readInflight  inflightCap

	unmatchedMu sync.Mutex
	unmatched   *bucket

	trusted       []netip.Prefix
	legacyProxies int
	now           func() time.Time
	logs          map[logKey]*logThrottler
}

// New constructs a Limiter and starts its background sweeper goroutine, which
// exits cleanly when ctx is canceled.
func New(ctx context.Context, cfg Config) (*Limiter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	logInterval := cfg.LogInterval
	if logInterval == 0 {
		logInterval = defaultLogInterval
	}

	// Give reads a larger share (70%) because clients poll GET more frequently
	// than they send POST and WAL mode handles concurrent reads well.
	writeMax := cfg.MaxBuckets * 3 / 10
	if writeMax < 1 {
		writeMax = 1
	}
	readMax := cfg.MaxBuckets - writeMax
	if readMax < 1 {
		readMax = 1
	}

	trusted := make([]netip.Prefix, len(cfg.TrustedProxies))
	copy(trusted, cfg.TrustedProxies)

	l := &Limiter{
		write:         newBucketStore(cfg.Write, writeMax, nowFn),
		read:          newBucketStore(cfg.Read, readMax, nowFn),
		writeInflight: inflightCap{max: int64(cfg.Write.MaxInflight)},
		readInflight:  inflightCap{max: int64(cfg.Read.MaxInflight)},
		unmatched:     newBucket("unmatched", cfg.Unmatched, nowFn()),
		trusted:       trusted,
		legacyProxies: cfg.LegacyTrustedProxies,
		now:           nowFn,
		logs: map[logKey]*logThrottler{
			{FlowWrite, "rate_limit"}:     {interval: logInterval},
			{FlowWrite, "inflight_cap"}:   {interval: logInterval},
			{FlowRead, "rate_limit"}:      {interval: logInterval},
			{FlowRead, "inflight_cap"}:    {interval: logInterval},
			{FlowUnmatched, "rate_limit"}: {interval: logInterval},
		},
	}

	if ctx == nil {
		ctx = context.Background()
	}
	go l.cleanupLoop(ctx, cfg.CleanupInterval)

	return l, nil
}

// AcquireInflight attempts to claim an aggregate concurrency slot for flow.
// Only FlowWrite and FlowRead are capped; exempt and unmatched requests never
// consume global slots. Callers must invoke the returned release function via
// defer when ok is true.
func (l *Limiter) AcquireInflight(flow FlowClass) (release func(), ok bool) {
	switch flow {
	case FlowWrite:
		if !l.writeInflight.acquire() {
			return nil, false
		}
		return l.writeInflight.release, true
	case FlowRead:
		if !l.readInflight.acquire() {
			return nil, false
		}
		return l.readInflight.release, true
	default:
		return func() {}, true
	}
}

// InflightStats returns the current active in-flight counts for write and read flows.
func (l *Limiter) InflightStats() (writeInflight, readInflight int64) {
	return l.writeInflight.count(), l.readInflight.count()
}

// Allow evaluates a single request for flow and clientKey.
// For FlowUnmatched, clientKey is ignored and the shared catch-all bucket is used.
func (l *Limiter) Allow(flow FlowClass, clientKey string) Decision {
	switch flow {
	case FlowExempt:
		return Decision{Allowed: true, Exempt: true}
	case FlowWrite:
		return l.write.allow(clientKey)
	case FlowRead:
		return l.read.allow(clientKey)
	default:
		l.unmatchedMu.Lock()
		defer l.unmatchedMu.Unlock()
		return l.unmatched.allow(l.now())
	}
}

// Sweep removes fully refilled buckets from the write and read stores.
func (l *Limiter) Sweep() int {
	now := l.now()
	return l.write.sweep(now) + l.read.sweep(now)
}

// Stats returns the current number of tracked client buckets for write and read flows.
func (l *Limiter) Stats() (writeBuckets, readBuckets int) {
	return l.write.len(), l.read.len()
}

func (l *Limiter) shouldLog(flow FlowClass, reason string) (bool, int64) {
	t, ok := l.logs[logKey{flow: flow, reason: reason}]
	if !ok {
		return true, 0
	}
	return t.allow(l.now())
}

func (l *Limiter) cleanupLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			l.Sweep()
		case <-ctx.Done():
			return
		}
	}
}

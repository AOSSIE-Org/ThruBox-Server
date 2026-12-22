package ratelimit

import (
	"log/slog"
	"net/http"
	"strconv"
)

// Middleware enforces route-classified rate limits and optional per-flow
// concurrency caps using mux to identify the matched route pattern before
// calling next.
//
// GET/HEAD /health bypasses rate limiting completely. The per-client bucket is
// checked before acquiring a global in-flight slot so already-limited clients
// cannot drain shared concurrency capacity. Allowed and rejected non-exempt
// requests receive X-RateLimit-Limit, X-RateLimit-Remaining, and
// X-RateLimit-Reset headers; rejected requests also receive Retry-After and
// HTTP 429 Too Many Requests.
func (l *Limiter) Middleware(mux *http.ServeMux) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flow := Classify(mux, r)
			if flow == FlowExempt {
				next.ServeHTTP(w, r)
				return
			}

			var key string
			if flow != FlowUnmatched {
				key = ClientKeyWithFallback(r, l.trusted, l.legacyProxies)
			}

			dec := l.Allow(flow, key)

			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(dec.Limit))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(dec.Remaining))
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetUnixSeconds(dec.ResetAt), 10))

			if !dec.Allowed {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(dec.RetryAfter)))
				l.logRejection(flow, key, r.RemoteAddr, "rate_limit")
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}

			release, ok := l.AcquireInflight(flow)
			if !ok {
				w.Header().Set("Retry-After", "1")
				l.logRejection(flow, key, r.RemoteAddr, "inflight_cap")
				http.Error(w, "server busy: too many concurrent requests", http.StatusTooManyRequests)
				return
			}
			defer release()

			next.ServeHTTP(w, r)
		})
	}
}

func (l *Limiter) logRejection(flow FlowClass, key, remoteAddr, reason string) {
	ok, suppressed := l.shouldLog(flow, reason)
	if !ok {
		return
	}
	logClient := key
	if logClient == "" {
		logClient = remoteAddr
	}
	slog.Warn("rate limit exceeded",
		"flow", string(flow),
		"client", logClient,
		"reason", reason,
		"suppressed", suppressed,
	)
}

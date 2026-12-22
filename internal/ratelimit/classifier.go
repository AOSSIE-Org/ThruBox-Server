package ratelimit

import (
	"net/http"
	"path"
)

// FlowClass identifies which rate-limit bucket class a request belongs to.
type FlowClass string

const (
	// FlowExempt marks endpoints that are never rate limited (GET/HEAD /health).
	FlowExempt FlowClass = "exempt"
	// FlowWrite marks mutating message endpoints (POST /api/messages).
	FlowWrite FlowClass = "write"
	// FlowRead marks mailbox read endpoints (GET /api/messages/{address}).
	FlowRead FlowClass = "read"
	// FlowUnmatched marks 404/405/redirect/other requests routed to a small
	// shared catch-all bucket so path-scan floods cannot grow memory.
	FlowUnmatched FlowClass = "unmatched"
)

// Classify assigns r to a FlowClass using the application's real http.ServeMux
// route table via mux.Handler(r), keeping rate-limit classification in sync
// with registered routes without invoking the handler.
func Classify(mux *http.ServeMux, r *http.Request) FlowClass {
	if mux == nil || r == nil || r.URL == nil {
		return FlowUnmatched
	}

	// ServeMux.Handler cleans the path before matching, so dirty URLs such as
	// "//health" or "/a/../health" report the target pattern even though
	// ServeHTTP responds with a 301 redirect. Route them to unmatched.
	if path.Clean(r.URL.Path) != r.URL.Path {
		return FlowUnmatched
	}

	_, pattern := mux.Handler(r)
	switch pattern {
	case "GET /health":
		return FlowExempt
	case "POST /api/messages":
		return FlowWrite
	case "GET /api/messages/{address}":
		return FlowRead
	default:
		return FlowUnmatched
	}
}

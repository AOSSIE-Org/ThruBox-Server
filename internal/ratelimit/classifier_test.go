package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	noop := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("GET /health", noop)
	mux.HandleFunc("POST /api/messages", noop)
	mux.HandleFunc("GET /api/messages/{address}", noop)
	return mux
}

func TestClassify(t *testing.T) {
	mux := newTestMux()

	tests := []struct {
		name   string
		method string
		target string
		want   FlowClass
	}{
		{name: "GET health is exempt", method: http.MethodGet, target: "/health", want: FlowExempt},
		{name: "HEAD health is exempt", method: http.MethodHead, target: "/health", want: FlowExempt},
		{name: "trailing slash health is unmatched", method: http.MethodGet, target: "/health/", want: FlowUnmatched},
		{name: "double slash health is unmatched", method: http.MethodGet, target: "//health", want: FlowUnmatched},
		{name: "dot-segment health is unmatched", method: http.MethodGet, target: "/a/../health", want: FlowUnmatched},
		{name: "double slash messages is unmatched", method: http.MethodPost, target: "//api/messages", want: FlowUnmatched},
		{name: "POST health is unmatched", method: http.MethodPost, target: "/health", want: FlowUnmatched},
		{name: "POST messages is write", method: http.MethodPost, target: "/api/messages", want: FlowWrite},
		{name: "GET mailbox is read", method: http.MethodGet, target: "/api/messages/0xabc", want: FlowRead},
		{name: "DELETE messages is unmatched (removed in v1.0.0)", method: http.MethodDelete, target: "/api/messages/123", want: FlowUnmatched},
		{name: "POST mailbox is unmatched (405)", method: http.MethodPost, target: "/api/messages/0xabc", want: FlowUnmatched},
		{name: "unknown path is unmatched (404)", method: http.MethodGet, target: "/does/not/exist", want: FlowUnmatched},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.target, nil)
			if got := Classify(mux, r); got != tc.want {
				t.Errorf("Classify(%s %s) = %q, want %q", tc.method, tc.target, got, tc.want)
			}
		})
	}
}

func TestClassify_NilSafety(t *testing.T) {
	if got := Classify(nil, nil); got != FlowUnmatched {
		t.Errorf("Classify(nil, nil) = %q, want %q", got, FlowUnmatched)
	}
}

package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestParseTrustedProxies(t *testing.T) {
	tests := []struct {
		name    string
		raw     []string
		want    []string
		wantErr bool
	}{
		{name: "empty list", raw: nil, want: []string{}},
		{name: "ignores blank entries", raw: []string{"", "   "}, want: []string{}},
		{
			name: "bare IPv4 becomes /32",
			raw:  []string{"127.0.0.1"},
			want: []string{"127.0.0.1/32"},
		},
		{
			name: "bare IPv6 becomes /128",
			raw:  []string{"::1"},
			want: []string{"::1/128"},
		},
		{
			name: "CIDR is masked",
			raw:  []string{"10.0.0.5/8", "2001:db8::1/32"},
			want: []string{"10.0.0.0/8", "2001:db8::/32"},
		},
		{
			name: "IPv4-mapped IPv6 bare addr is unmapped",
			raw:  []string{"::ffff:10.0.0.1"},
			want: []string{"10.0.0.1/32"},
		},
		{
			name: "IPv4-mapped IPv6 CIDR is unmapped",
			raw:  []string{"::ffff:10.0.0.0/104"},
			want: []string{"10.0.0.0/8"},
		},
		{
			name:    "invalid CIDR fails",
			raw:     []string{"10.0.0.0/99"},
			wantErr: true,
		},
		{
			name:    "garbage fails",
			raw:     []string{"not-an-ip"},
			wantErr: true,
		},
		{
			name:    "zone ID fails",
			raw:     []string{"fe80::1%eth0"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTrustedProxies(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseTrustedProxies(%v) error = nil, want error", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTrustedProxies(%v) unexpected error: %v", tc.raw, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("ParseTrustedProxies(%v) len = %d, want %d (%v)", tc.raw, len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i].String() != tc.want[i] {
					t.Errorf("prefix[%d] = %q, want %q", i, got[i].String(), tc.want[i])
				}
			}
		})
	}
}

func TestExtractClientIPAndKey(t *testing.T) {
	trusted, err := ParseTrustedProxies([]string{"10.0.0.0/8", "127.0.0.1", "::1"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	tests := []struct {
		name       string
		trusted    bool
		remoteAddr string
		xff        []string
		wantIP     string
		wantKey    string
	}{
		{
			name:       "empty trusted list ignores XFF",
			trusted:    false,
			remoteAddr: "203.0.113.7:54321",
			xff:        []string{"9.9.9.9"},
			wantIP:     "203.0.113.7",
			wantKey:    "203.0.113.7",
		},
		{
			name:       "untrusted peer ignores XFF",
			trusted:    true,
			remoteAddr: "203.0.113.7:54321",
			xff:        []string{"9.9.9.9"},
			wantIP:     "203.0.113.7",
			wantKey:    "203.0.113.7",
		},
		{
			name:       "trusted peer extracts rightmost untrusted hop",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"1.1.1.1, 198.51.100.4, 10.0.0.2"},
			wantIP:     "198.51.100.4",
			wantKey:    "198.51.100.4",
		},
		{
			name:       "multiple XFF header lines are walked right to left",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"9.9.9.9, 198.51.100.4", "10.0.0.2"},
			wantIP:     "198.51.100.4",
			wantKey:    "198.51.100.4",
		},
		{
			name:       "malformed hop halts walk and falls back to peer",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"198.51.100.4, not-an-ip, 10.0.0.2"},
			wantIP:     "10.0.0.1",
			wantKey:    "10.0.0.1",
		},
		{
			name:       "empty hop halts walk and falls back to peer",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"198.51.100.4, , 10.0.0.2"},
			wantIP:     "10.0.0.1",
			wantKey:    "10.0.0.1",
		},
		{
			name:       "zone ID in XFF falls back to peer",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"fe80::1%eth0"},
			wantIP:     "10.0.0.1",
			wantKey:    "10.0.0.1",
		},
		{
			name:       "all hops trusted falls back to peer",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"10.0.0.3, 127.0.0.1"},
			wantIP:     "10.0.0.1",
			wantKey:    "10.0.0.1",
		},
		{
			name:       "IPv4-mapped IPv6 peer matches IPv4 trusted CIDR",
			trusted:    true,
			remoteAddr: "[::ffff:10.0.0.1]:443",
			xff:        []string{"198.51.100.9"},
			wantIP:     "198.51.100.9",
			wantKey:    "198.51.100.9",
		},
		{
			name:       "IPv4-mapped IPv6 client does NOT collapse to ::ffff::/64",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"::ffff:203.0.113.5"},
			wantIP:     "203.0.113.5",
			wantKey:    "203.0.113.5",
		},
		{
			name:       "true IPv6 client is normalized to masked /64 prefix",
			trusted:    true,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"2001:db8:abcd:1234::beef"},
			wantIP:     "2001:db8:abcd:1234::beef",
			wantKey:    "2001:db8:abcd:1234::/64",
		},
		{
			name:       "zone ID on peer is stripped",
			trusted:    false,
			remoteAddr: "[fe80::1%eth0]:1234",
			wantIP:     "fe80::1",
			wantKey:    "fe80::/64",
		},
		{
			name:       "invalid remoteAddr falls back without returning empty key",
			trusted:    false,
			remoteAddr: "unix-socket",
			wantIP:     "",
			wantKey:    "unix-socket",
		},
		{
			name:       "empty remoteAddr returns unknown",
			trusted:    false,
			remoteAddr: "",
			wantIP:     "",
			wantKey:    "unknown",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/messages/alice", nil)
			r.RemoteAddr = tc.remoteAddr
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}

			var list = trusted
			if !tc.trusted {
				list = nil
			}

			gotIP := ExtractClientIP(r, list)
			if tc.wantIP == "" {
				if gotIP.IsValid() {
					t.Errorf("ExtractClientIP() = %v, want invalid", gotIP)
				}
			} else if gotIP.String() != tc.wantIP {
				t.Errorf("ExtractClientIP() = %q, want %q", gotIP.String(), tc.wantIP)
			}

			if gotKey := ClientKey(r, list); gotKey != tc.wantKey {
				t.Errorf("ClientKey() = %q, want %q", gotKey, tc.wantKey)
			}
		})
	}
}

func TestClientKey_IPv6RotationSharesBucketKey(t *testing.T) {
	r1 := httptest.NewRequest(http.MethodGet, "/api/messages/alice", nil)
	r1.RemoteAddr = "[2001:db8:1111:2222::1]:1234"
	r2 := httptest.NewRequest(http.MethodGet, "/api/messages/alice", nil)
	r2.RemoteAddr = "[2001:db8:1111:2222:aaaa:bbbb:cccc:dddd]:5678"

	k1 := ClientKey(r1, nil)
	k2 := ClientKey(r2, nil)
	if k1 != k2 {
		t.Errorf("expected same /64 key for rotated host bits, got %q and %q", k1, k2)
	}
	if k1 != "2001:db8:1111:2222::/64" {
		t.Errorf("key = %q, want 2001:db8:1111:2222::/64", k1)
	}
}

func TestExtractClientIPWithFallback(t *testing.T) {
	cidrs, err := ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	tests := []struct {
		name       string
		cidrs      []netip.Prefix
		legacyHops int
		remoteAddr string
		xff        []string
		wantKey    string
	}{
		{
			name:       "CIDR mode takes priority over legacy hop count",
			cidrs:      cidrs,
			legacyHops: 2,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"9.9.9.9, 198.51.100.4"},
			wantKey:    "198.51.100.4",
		},
		{
			name:       "legacy hop count works when CIDRs are empty",
			cidrs:      nil,
			legacyHops: 1,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"9.9.9.9, 198.51.100.5"},
			wantKey:    "198.51.100.5",
		},
		{
			name:       "legacy hop count supports multiple header lines",
			cidrs:      nil,
			legacyHops: 2,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"9.9.9.9, 198.51.100.6", "10.0.0.2"},
			wantKey:    "198.51.100.6",
		},
		{
			name:       "legacy hop count with too few hops falls back to peer",
			cidrs:      nil,
			legacyHops: 2,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"198.51.100.6"},
			wantKey:    "10.0.0.1",
		},
		{
			name:       "legacy hop count rejects malformed entry",
			cidrs:      nil,
			legacyHops: 1,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"not-an-ip"},
			wantKey:    "10.0.0.1",
		},
		{
			name:       "legacy hop count normalizes IPv6 to /64",
			cidrs:      nil,
			legacyHops: 1,
			remoteAddr: "10.0.0.1:443",
			xff:        []string{"2001:db8:abcd:1234::42"},
			wantKey:    "2001:db8:abcd:1234::/64",
		},
		{
			name:       "no CIDRs and zero legacy hops stays fail-closed",
			cidrs:      nil,
			legacyHops: 0,
			remoteAddr: "203.0.113.9:1234",
			xff:        []string{"9.9.9.9"},
			wantKey:    "203.0.113.9",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/messages/alice", nil)
			r.RemoteAddr = tc.remoteAddr
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := ClientKeyWithFallback(r, tc.cidrs, tc.legacyHops); got != tc.wantKey {
				t.Errorf("ClientKeyWithFallback() = %q, want %q", got, tc.wantKey)
			}
		})
	}
}

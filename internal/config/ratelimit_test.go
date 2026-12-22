package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearRateLimitEnv(t *testing.T) {
	t.Helper()
	clearEnvOverrides(t)
	for _, k := range []string{
		"RELAY_RATE_LIMIT_ENABLED",
		"RELAY_RATE_LIMIT_MAX_BUCKETS",
		"RELAY_RATE_LIMIT_CLEANUP_INTERVAL",
		"RELAY_RATE_LIMIT_TRUSTED_PROXIES",
		"RELAY_RATE_LIMIT_WRITE_RPM",
		"RELAY_RATE_LIMIT_WRITE_BURST",
		"RELAY_RATE_LIMIT_WRITE_MAX_INFLIGHT",
		"RELAY_RATE_LIMIT_READ_RPM",
		"RELAY_RATE_LIMIT_READ_BURST",
		"RELAY_RATE_LIMIT_READ_MAX_INFLIGHT",
	} {
		t.Setenv(k, "")
	}
}

func TestRateLimit_Defaults(t *testing.T) {
	clearRateLimitEnv(t)

	cfg, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	rl := cfg.RateLimit
	if !rl.Enabled {
		t.Error("Enabled = false, want true")
	}
	if rl.MaxBuckets != 50000 {
		t.Errorf("MaxBuckets = %d, want 50000", rl.MaxBuckets)
	}
	if d, err := rl.CleanupDuration(); err != nil || d != 5*time.Minute {
		t.Errorf("CleanupDuration = (%v, %v), want (5m, nil)", d, err)
	}
	if len(rl.TrustedProxies) != 0 {
		t.Errorf("TrustedProxies = %v, want empty", rl.TrustedProxies)
	}
	if rl.Flows.Write.RPM != 30 || rl.Flows.Write.Burst != 10 || rl.Flows.Write.MaxInflight != 8 {
		t.Errorf("Write flow = %+v, want {30 10 8}", rl.Flows.Write)
	}
	if rl.Flows.Read.RPM != 60 || rl.Flows.Read.Burst != 20 || rl.Flows.Read.MaxInflight != 32 {
		t.Errorf("Read flow = %+v, want {60 20 32}", rl.Flows.Read)
	}
}

func TestRateLimit_YAMLAndEnvOverrides(t *testing.T) {
	clearRateLimitEnv(t)

	path := writeConfig(t, `
rate_limit:
  enabled: true
  max_buckets: 10000
  cleanup_interval: "2m"
  trusted_proxies:
    - "10.0.0.0/8"
  flows:
    write:
      rpm: 15
      burst: 5
      max_inflight: 4
    read:
      rpm: 90
      burst: 30
      max_inflight: 16
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RateLimit.MaxBuckets != 10000 {
		t.Errorf("MaxBuckets = %d, want 10000", cfg.RateLimit.MaxBuckets)
	}
	if cfg.RateLimit.Flows.Write.RPM != 15 || cfg.RateLimit.Flows.Read.RPM != 90 {
		t.Errorf("flows = %+v, want write=15 read=90", cfg.RateLimit.Flows)
	}

	// Env overrides replace YAML values, including replacing (not appending) slices.
	t.Setenv("RELAY_RATE_LIMIT_MAX_BUCKETS", "2000")
	t.Setenv("RELAY_RATE_LIMIT_CLEANUP_INTERVAL", "30s")
	t.Setenv("RELAY_RATE_LIMIT_TRUSTED_PROXIES", "127.0.0.1, ::1/128")
	t.Setenv("RELAY_RATE_LIMIT_WRITE_RPM", "12")
	t.Setenv("RELAY_RATE_LIMIT_WRITE_BURST", "3")
	t.Setenv("RELAY_RATE_LIMIT_WRITE_MAX_INFLIGHT", "2")
	t.Setenv("RELAY_RATE_LIMIT_READ_RPM", "120")
	t.Setenv("RELAY_RATE_LIMIT_READ_BURST", "40")
	t.Setenv("RELAY_RATE_LIMIT_READ_MAX_INFLIGHT", "24")

	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load() with env error = %v", err)
	}
	rl := cfg.RateLimit
	if rl.MaxBuckets != 2000 || rl.CleanupInterval != "30s" {
		t.Errorf("got max_buckets=%d cleanup=%q", rl.MaxBuckets, rl.CleanupInterval)
	}
	if len(rl.TrustedProxies) != 2 || rl.TrustedProxies[0] != "127.0.0.1" || rl.TrustedProxies[1] != "::1/128" {
		t.Errorf("TrustedProxies = %v, want [127.0.0.1 ::1/128]", rl.TrustedProxies)
	}
	if rl.Flows.Write != (RateLimitFlowConfig{RPM: 12, Burst: 3, MaxInflight: 2}) {
		t.Errorf("Write = %+v", rl.Flows.Write)
	}
	if rl.Flows.Read != (RateLimitFlowConfig{RPM: 120, Burst: 40, MaxInflight: 24}) {
		t.Errorf("Read = %+v", rl.Flows.Read)
	}
}

func TestRateLimit_LegacyPrecedence(t *testing.T) {
	t.Run("legacy security.rate_limit populates unset flows", func(t *testing.T) {
		clearRateLimitEnv(t)
		path := writeConfig(t, "security:\n  rate_limit: 45\n")
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.RateLimit.Flows.Write.RPM != 45 || cfg.RateLimit.Flows.Read.RPM != 45 {
			t.Errorf("flows = %+v, want both rpm=45", cfg.RateLimit.Flows)
		}
	})

	t.Run("explicit new flow rpm beats legacy", func(t *testing.T) {
		clearRateLimitEnv(t)
		path := writeConfig(t, `
security:
  rate_limit: 45
rate_limit:
  flows:
    write:
      rpm: 10
`)
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.RateLimit.Flows.Write.RPM != 10 {
			t.Errorf("Write.RPM = %d, want 10", cfg.RateLimit.Flows.Write.RPM)
		}
		if cfg.RateLimit.Flows.Read.RPM != 45 {
			t.Errorf("Read.RPM = %d, want 45 (inherited from legacy)", cfg.RateLimit.Flows.Read.RPM)
		}
	})

	t.Run("legacy env overrides defaults when new rpm unset", func(t *testing.T) {
		clearRateLimitEnv(t)
		t.Setenv("RELAY_SECURITY_RATE_LIMIT", "75")
		cfg, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.RateLimit.Flows.Write.RPM != 75 || cfg.RateLimit.Flows.Read.RPM != 75 {
			t.Errorf("flows = %+v, want both rpm=75", cfg.RateLimit.Flows)
		}
	})

	t.Run("rpm=0 allowed only when rate_limit.enabled=false", func(t *testing.T) {
		clearRateLimitEnv(t)
		path := writeConfig(t, `
rate_limit:
  enabled: false
  flows:
    write:
      rpm: 0
    read:
      rpm: 0
`)
		if _, err := Load(path); err != nil {
			t.Fatalf("Load() error = %v, want nil when disabled", err)
		}

		enabledPath := writeConfig(t, `
rate_limit:
  enabled: true
  flows:
    write:
      rpm: 0
`)
		if _, err := Load(enabledPath); err == nil {
			t.Fatal("Load() error = nil, want error for rpm=0 when enabled")
		}
	})
}

func TestRateLimit_ValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "invalid CIDR fails",
			yaml:    "rate_limit:\n  trusted_proxies:\n    - \"999.0.0.1/24\"\n",
			wantErr: "invalid trusted proxy",
		},
		{
			name:    "invalid cleanup_interval fails",
			yaml:    "rate_limit:\n  cleanup_interval: \"not-a-duration\"\n",
			wantErr: "cleanup_interval",
		},
		{
			name:    "zero cleanup_interval fails",
			yaml:    "rate_limit:\n  cleanup_interval: \"0s\"\n",
			wantErr: "cleanup_interval",
		},
		{
			name:    "max_buckets too small fails",
			yaml:    "rate_limit:\n  max_buckets: 1\n",
			wantErr: "max_buckets",
		},
		{
			name:    "negative max_inflight fails",
			yaml:    "rate_limit:\n  flows:\n    write:\n      max_inflight: -1\n",
			wantErr: "max_inflight",
		},
		{
			name:    "invalid bool env fails",
			env:     map[string]string{"RELAY_RATE_LIMIT_ENABLED": "maybe"},
			wantErr: "RELAY_RATE_LIMIT_ENABLED",
		},
		{
			name:    "invalid int env fails",
			env:     map[string]string{"RELAY_RATE_LIMIT_WRITE_RPM": "fast"},
			wantErr: "RELAY_RATE_LIMIT_WRITE_RPM",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearRateLimitEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			path := filepath.Join(t.TempDir(), "absent.yaml")
			if tc.yaml != "" {
				path = writeConfig(t, tc.yaml)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatalf("Load() error = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Load() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

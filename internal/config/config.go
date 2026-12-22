package config

import (
	"fmt"
	"log"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/AOSSIE-Org/ThruBox-Server/internal/ratelimit"
)

// Config holds all configuration for the relay server.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Storage   StorageConfig   `yaml:"storage"`
	Messages  MessageConfig   `yaml:"messages"`
	Security  SecurityConfig  `yaml:"security"`
	RateLimit RateLimitConfig `yaml:"rate_limit"`

	// Source is the path of the YAML file this config was read from, or the
	// empty string when no file was found and the built-in defaults are in
	// use. It is populated by Load and is never read from the YAML itself.
	Source string `yaml:"-"`

	// envErr records invalid environment values for security-sensitive fields
	// that cannot be represented in their typed struct field (e.g. a bad bool).
	envErr error `yaml:"-"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port int    `yaml:"port"`
	Host string `yaml:"host"`
}

// StorageConfig holds database settings.
type StorageConfig struct {
	Driver string `yaml:"driver"`
	Path   string `yaml:"path"`
}

// MessageConfig holds message-related settings.
type MessageConfig struct {
	TTLDays        int `yaml:"ttl_days"`
	MaxPayloadSize int `yaml:"max_payload_size"`
}

// SecurityConfig holds security-related settings.
type SecurityConfig struct {
	RateLimit int `yaml:"rate_limit"`
	// TrustedProxies is how many reverse proxies sit in front of the relay.
	// 0 (the default) ignores X-Forwarded-For and rate-limits by the
	// connecting address. N > 0 takes the client IP from the Nth
	// X-Forwarded-For entry counted from the right, the last one a trusted
	// proxy appended, so a client cannot spoof it by sending the header.
	TrustedProxies int    `yaml:"trusted_proxies"`
	APIKey         string `yaml:"api_key"`
	// AllowedOrigins is the CORS allowlist. Empty (the default) serves no
	// CORS headers at all. "*" allows any origin.
	AllowedOrigins []string `yaml:"allowed_origins"`
}

// RateLimitConfig holds route-aware rate-limiting settings.
type RateLimitConfig struct {
	Enabled         bool           `yaml:"enabled"`
	MaxBuckets      int            `yaml:"max_buckets"`
	CleanupInterval string         `yaml:"cleanup_interval"`
	TrustedProxies  []string       `yaml:"trusted_proxies"`
	Flows           RateLimitFlows `yaml:"flows"`
}

// RateLimitFlows groups per-flow limits for mutating and read routes.
type RateLimitFlows struct {
	Write RateLimitFlowConfig `yaml:"write"`
	Read  RateLimitFlowConfig `yaml:"read"`
}

// RateLimitFlowConfig configures a single flow class's token bucket and
// aggregate concurrency cap.
type RateLimitFlowConfig struct {
	RPM         int `yaml:"rpm"`
	Burst       int `yaml:"burst"`
	MaxInflight int `yaml:"max_inflight"`
}

// CleanupDuration parses RateLimitConfig.CleanupInterval as a time.Duration.
func (r RateLimitConfig) CleanupDuration() (time.Duration, error) {
	if r.CleanupInterval == "" {
		return 0, fmt.Errorf("invalid rate_limit.cleanup_interval: must not be empty")
	}
	d, err := time.ParseDuration(r.CleanupInterval)
	if err != nil {
		return 0, fmt.Errorf("invalid rate_limit.cleanup_interval %q: %w", r.CleanupInterval, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid rate_limit.cleanup_interval %q: must be > 0", r.CleanupInterval)
	}
	return d, nil
}

// ParsedTrustedProxies validates and parses RateLimitConfig.TrustedProxies into
// normalized netip.Prefix entries.
func (r RateLimitConfig) ParsedTrustedProxies() ([]netip.Prefix, error) {
	return ratelimit.ParseTrustedProxies(r.TrustedProxies)
}

// Default returns a Config with sensible defaults.
// Used as the base — YAML file and env vars override these.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Port: 3000,
			Host: "0.0.0.0",
		},
		Storage: StorageConfig{
			Driver: "sqlite",
			Path:   "./data/relay.db",
		},
		Messages: MessageConfig{
			TTLDays:        7,
			MaxPayloadSize: 524288, // 500KB
		},
		Security: SecurityConfig{
			RateLimit: 30,
			// No proxies: X-Forwarded-For is ignored unless configured.
			TrustedProxies: 0,
			APIKey:         "",
			// No origins: CORS stays off unless explicitly configured.
			AllowedOrigins: nil,
		},
		RateLimit: RateLimitConfig{
			Enabled:         true,
			MaxBuckets:      ratelimit.DefaultMaxBuckets,
			CleanupInterval: ratelimit.DefaultCleanupInterval.String(),
			TrustedProxies:  nil,
			Flows: RateLimitFlows{
				Write: RateLimitFlowConfig{
					RPM:         30,
					Burst:       10,
					MaxInflight: ratelimit.DefaultWriteMaxInflight,
				},
				Read: RateLimitFlowConfig{
					RPM:         60,
					Burst:       20,
					MaxInflight: ratelimit.DefaultReadMaxInflight,
				},
			},
		},
	}
}

// yamlPresence tracks whether specific rate-limit keys were explicitly present
// in the YAML file so legacy security.rate_limit fallback never overrides an
// explicit new key (including an explicit 0).
type yamlPresence struct {
	Security struct {
		RateLimit *int `yaml:"rate_limit"`
	} `yaml:"security"`
	RateLimit struct {
		Flows struct {
			Write struct {
				RPM *int `yaml:"rpm"`
			} `yaml:"write"`
			Read struct {
				RPM *int `yaml:"rpm"`
			} `yaml:"read"`
		} `yaml:"flows"`
	} `yaml:"rate_limit"`
}

// Load reads configuration from a YAML file at the given path,
// then applies environment variable overrides.
// If the file does not exist, defaults are used.
func Load(path string) (*Config, error) {
	cfg := Default()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// No config file — use defaults + env overrides.
			// Source stays empty so the caller can report that fact.
			applyRateLimitPrecedence(cfg, yamlPresence{})
			if err := cfg.Validate(); err != nil {
				return nil, fmt.Errorf("invalid default configuration: %w", err)
			}
			return cfg, nil
		}
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing config file: %w", err)
	}

	var presence yamlPresence
	if err := yaml.Unmarshal(data, &presence); err != nil {
		return nil, fmt.Errorf("parsing config file: %w", err)
	}

	cfg.Source = path
	applyRateLimitPrecedence(cfg, presence)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// applyRateLimitPrecedence applies env overrides and then lets legacy
// security.rate_limit fill in flows.*.rpm only when those newer keys were not
// explicitly set in YAML or environment variables.
func applyRateLimitPrecedence(cfg *Config, presence yamlPresence) {
	applyEnvOverrides(cfg)

	legacySet := presence.Security.RateLimit != nil || os.Getenv("RELAY_SECURITY_RATE_LIMIT") != ""
	writeSet := presence.RateLimit.Flows.Write.RPM != nil || os.Getenv("RELAY_RATE_LIMIT_WRITE_RPM") != ""
	readSet := presence.RateLimit.Flows.Read.RPM != nil || os.Getenv("RELAY_RATE_LIMIT_READ_RPM") != ""

	if legacySet {
		if !writeSet {
			cfg.RateLimit.Flows.Write.RPM = cfg.Security.RateLimit
		}
		if !readSet {
			cfg.RateLimit.Flows.Read.RPM = cfg.Security.RateLimit
		}
	}
}

// applyEnvOverrides checks for environment variables and overrides
// the corresponding config values if set.
func applyEnvOverrides(cfg *Config) {
	// Port resolution: RELAY_SERVER_PORT is authoritative. PORT is only a
	// fallback, for managed platforms (Render, Railway, Heroku, Cloud Run)
	// that inject it and expect the process to bind to it.
	portVar, portVal := "RELAY_SERVER_PORT", os.Getenv("RELAY_SERVER_PORT")
	if portVal == "" {
		portVar, portVal = "PORT", os.Getenv("PORT")
	}
	if portVal != "" {
		if port, err := strconv.Atoi(portVal); err == nil {
			cfg.Server.Port = port
		} else {
			log.Printf("warning: invalid %s=%q, using default", portVar, portVal)
		}
	}

	if v := os.Getenv("RELAY_SERVER_HOST"); v != "" {
		cfg.Server.Host = v
	}

	if v := os.Getenv("RELAY_STORAGE_DRIVER"); v != "" {
		cfg.Storage.Driver = v
	}

	if v := os.Getenv("RELAY_STORAGE_PATH"); v != "" {
		cfg.Storage.Path = v
	}

	if v := os.Getenv("RELAY_MESSAGES_TTL_DAYS"); v != "" {
		if days, err := strconv.Atoi(v); err == nil {
			cfg.Messages.TTLDays = days
		} else {
			log.Printf("warning: invalid RELAY_MESSAGES_TTL_DAYS=%q, using default", v)
		}
	}

	if v := os.Getenv("RELAY_MESSAGES_MAX_PAYLOAD_SIZE"); v != "" {
		if size, err := strconv.Atoi(v); err == nil {
			cfg.Messages.MaxPayloadSize = size
		} else {
			log.Printf("warning: invalid RELAY_MESSAGES_MAX_PAYLOAD_SIZE=%q, using default", v)
		}
	}

	if v := os.Getenv("RELAY_SECURITY_RATE_LIMIT"); v != "" {
		if limit, err := strconv.Atoi(v); err == nil {
			cfg.Security.RateLimit = limit
		} else {
			log.Printf("warning: invalid RELAY_SECURITY_RATE_LIMIT=%q, using default", v)
		}
	}

	if v := os.Getenv("RELAY_SECURITY_TRUSTED_PROXIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Security.TrustedProxies = n
		} else {
			log.Printf("warning: invalid RELAY_SECURITY_TRUSTED_PROXIES=%q, using default", v)
		}
	}

	if v := os.Getenv("RELAY_SECURITY_API_KEY"); v != "" {
		cfg.Security.APIKey = v
	}

	if v := os.Getenv("RELAY_SECURITY_ALLOWED_ORIGINS"); v != "" {
		cfg.Security.AllowedOrigins = splitList(v)
	}

	if v := os.Getenv("RELAY_RATE_LIMIT_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			cfg.envErr = fmt.Errorf("invalid RELAY_RATE_LIMIT_ENABLED=%q: must be a boolean", v)
		} else {
			cfg.RateLimit.Enabled = enabled
		}
	}

	if v := os.Getenv("RELAY_RATE_LIMIT_MAX_BUCKETS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.RateLimit.MaxBuckets = n
		} else {
			cfg.envErr = fmt.Errorf("invalid RELAY_RATE_LIMIT_MAX_BUCKETS=%q: must be an integer", v)
		}
	}

	if v := os.Getenv("RELAY_RATE_LIMIT_CLEANUP_INTERVAL"); v != "" {
		cfg.RateLimit.CleanupInterval = v
	}

	if v := os.Getenv("RELAY_RATE_LIMIT_TRUSTED_PROXIES"); v != "" {
		cfg.RateLimit.TrustedProxies = splitList(v)
	}

	applyEnvInt(cfg, "RELAY_RATE_LIMIT_WRITE_RPM", &cfg.RateLimit.Flows.Write.RPM)
	applyEnvInt(cfg, "RELAY_RATE_LIMIT_WRITE_BURST", &cfg.RateLimit.Flows.Write.Burst)
	applyEnvInt(cfg, "RELAY_RATE_LIMIT_WRITE_MAX_INFLIGHT", &cfg.RateLimit.Flows.Write.MaxInflight)
	applyEnvInt(cfg, "RELAY_RATE_LIMIT_READ_RPM", &cfg.RateLimit.Flows.Read.RPM)
	applyEnvInt(cfg, "RELAY_RATE_LIMIT_READ_BURST", &cfg.RateLimit.Flows.Read.Burst)
	applyEnvInt(cfg, "RELAY_RATE_LIMIT_READ_MAX_INFLIGHT", &cfg.RateLimit.Flows.Read.MaxInflight)
}

func applyEnvInt(cfg *Config, envKey string, dst *int) {
	v := os.Getenv(envKey)
	if v == "" {
		return
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		cfg.envErr = fmt.Errorf("invalid %s=%q: must be an integer", envKey, v)
		return
	}
	*dst = n
}

// splitList parses a comma-separated list from an environment variable,
// trimming spaces and dropping empty entries so values like
// "https://a.example, https://b.example," behave as expected.
func splitList(v string) []string {
	parts := strings.Split(v, ",")
	items := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			items = append(items, p)
		}
	}
	return items
}

// Validate checks the configuration values for validity.
func (c *Config) Validate() error {
	if c.envErr != nil {
		return c.envErr
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port: %d", c.Server.Port)
	}
	if c.Messages.TTLDays < 0 {
		return fmt.Errorf("invalid ttl_days: %d", c.Messages.TTLDays)
	}
	if c.Messages.MaxPayloadSize < 0 {
		return fmt.Errorf("invalid max_payload_size: %d", c.Messages.MaxPayloadSize)
	}
	if c.Security.RateLimit < 0 {
		return fmt.Errorf("invalid rate_limit: %d", c.Security.RateLimit)
	}
	if c.Security.TrustedProxies < 0 {
		return fmt.Errorf("invalid trusted_proxies: %d", c.Security.TrustedProxies)
	}
	if err := validateAllowedOrigins(c.Security.AllowedOrigins); err != nil {
		return err
	}
	if err := c.validateRateLimit(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateRateLimit() error {
	rl := c.RateLimit
	if rl.MaxBuckets < 2 {
		return fmt.Errorf("invalid rate_limit.max_buckets: %d (must be >= 2)", rl.MaxBuckets)
	}
	if _, err := rl.CleanupDuration(); err != nil {
		return err
	}
	if _, err := rl.ParsedTrustedProxies(); err != nil {
		return err
	}

	if !rl.Enabled {
		// rpm=0 is permitted when rate limiting is disabled; still reject negatives.
		if rl.Flows.Write.RPM < 0 || rl.Flows.Write.Burst < 0 || rl.Flows.Write.MaxInflight < 0 {
			return fmt.Errorf("invalid rate_limit.flows.write: values must be >= 0")
		}
		if rl.Flows.Read.RPM < 0 || rl.Flows.Read.Burst < 0 || rl.Flows.Read.MaxInflight < 0 {
			return fmt.Errorf("invalid rate_limit.flows.read: values must be >= 0")
		}
		return nil
	}

	if err := (ratelimit.FlowConfig{
		RPM:         rl.Flows.Write.RPM,
		Burst:       rl.Flows.Write.Burst,
		MaxInflight: rl.Flows.Write.MaxInflight,
	}).Validate("flows.write"); err != nil {
		return err
	}
	if err := (ratelimit.FlowConfig{
		RPM:         rl.Flows.Read.RPM,
		Burst:       rl.Flows.Read.Burst,
		MaxInflight: rl.Flows.Read.MaxInflight,
	}).Validate("flows.read"); err != nil {
		return err
	}
	return nil
}

// validateAllowedOrigins rejects configurations that would not do what the
// operator expects: a wildcard mixed with specific origins (the wildcard
// silently wins, making the list misleading), and entries that are not
// scheme-qualified origins, which can never match a browser Origin header.
func validateAllowedOrigins(origins []string) error {
	hasWildcard, hasSpecific := false, false

	for _, o := range origins {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if o == "*" {
			hasWildcard = true
			continue
		}
		hasSpecific = true

		scheme, rest, found := strings.Cut(o, "://")
		if !found || scheme == "" {
			return fmt.Errorf(
				"invalid allowed_origins entry %q: must be a full origin such as https://app.example.com", o)
		}
		// A single trailing slash is tolerated; anything more is a path.
		host := strings.TrimSuffix(rest, "/")
		if host == "" {
			return fmt.Errorf(
				"invalid allowed_origins entry %q: missing host", o)
		}
		if strings.Contains(host, "/") {
			return fmt.Errorf(
				"invalid allowed_origins entry %q: an origin has no path component", o)
		}
	}

	if hasWildcard && hasSpecific {
		return fmt.Errorf(`invalid allowed_origins: "*" cannot be combined with specific origins`)
	}
	return nil
}

// Addr returns the listen address as "host:port".
func (c *Config) Addr() string {
	return fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)
}

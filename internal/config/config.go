// Package config handles loading and validating the GoEdge YAML configuration.
//
// WHY A SEPARATE PACKAGE?
// By isolating config loading here, every other package (proxy, cache, waf…)
// can import a clean, strongly-typed Config struct instead of reading YAML
// themselves. This is the "single responsibility" principle — one package,
// one job.
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3" // Third-party YAML parser
)

// ─────────────────────────────────────────────────────────────────────────────
// Top-level Config struct
// ─────────────────────────────────────────────────────────────────────────────

// Config is the root struct that mirrors the shape of config.yaml.
// The `yaml:"field_name"` tags tell the YAML parser which YAML key maps to
// which Go field. Without tags, it uses the lowercase field name by default.
type Config struct {
	Server      ServerConfig      `yaml:"server"`
	Routes      []RouteConfig     `yaml:"routes"`
	Cache       CacheConfig       `yaml:"cache"`
	RateLimit   RateLimitConfig   `yaml:"rate_limit"`
	WAF         WAFConfig         `yaml:"waf"`
	HealthCheck HealthCheckConfig `yaml:"health_check"`
	Logging     LoggingConfig     `yaml:"logging"`
}

// ─────────────────────────────────────────────────────────────────────────────
// Server
// ─────────────────────────────────────────────────────────────────────────────

// ServerConfig controls the HTTP listener settings.
type ServerConfig struct {
	Port         int `yaml:"port"`          // e.g. 8080
	ReadTimeout  int `yaml:"read_timeout"`  // seconds
	WriteTimeout int `yaml:"write_timeout"` // seconds
}

// ReadTimeoutDuration converts the raw integer to a time.Duration.
// Go's net/http uses time.Duration, not plain integers.
func (s ServerConfig) ReadTimeoutDuration() time.Duration {
	return time.Duration(s.ReadTimeout) * time.Second
}

func (s ServerConfig) WriteTimeoutDuration() time.Duration {
	return time.Duration(s.WriteTimeout) * time.Second
}

// ─────────────────────────────────────────────────────────────────────────────
// Routes & Origins
// ─────────────────────────────────────────────────────────────────────────────

// RouteConfig defines one routing rule.
// A route maps an incoming request to one or more backend origin servers.
type RouteConfig struct {
	Name         string         `yaml:"name"`
	MatchType    string         `yaml:"match_type"`    // "path" or "host"
	MatchValue   string         `yaml:"match_value"`   // e.g. "/api" or "api.example.com"
	StripPrefix  bool           `yaml:"strip_prefix"`  // remove prefix before forwarding
	LoadBalancer string         `yaml:"load_balancer"` // "round-robin" or "least-connections"
	Origins      []OriginConfig `yaml:"origins"`
}

// OriginConfig describes a single backend server.
type OriginConfig struct {
	URL    string `yaml:"url"`    // e.g. "http://localhost:9001"
	Weight int    `yaml:"weight"` // future: weighted load balancing
}

// ─────────────────────────────────────────────────────────────────────────────
// Cache
// ─────────────────────────────────────────────────────────────────────────────

// CacheConfig controls the edge caching behaviour.
type CacheConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Backend    string `yaml:"backend"`     // "memory" or "redis"
	DefaultTTL int    `yaml:"default_ttl"` // seconds
	MaxEntries int    `yaml:"max_entries"`
	RedisAddr  string `yaml:"redis_addr"`
}

func (c CacheConfig) DefaultTTLDuration() time.Duration {
	return time.Duration(c.DefaultTTL) * time.Second
}

// ─────────────────────────────────────────────────────────────────────────────
// Rate Limiting
// ─────────────────────────────────────────────────────────────────────────────

// RateLimitConfig controls the per-IP token-bucket limiter.
type RateLimitConfig struct {
	Enabled           bool `yaml:"enabled"`
	RequestsPerSecond int  `yaml:"requests_per_second"` // token refill rate
	BurstSize         int  `yaml:"burst_size"`          // max token accumulation
	BlockThreshold    int  `yaml:"block_threshold"`     // hits over limit before block
	BlockDuration     int  `yaml:"block_duration"`      // seconds to block IP
}

func (r RateLimitConfig) BlockDurationDuration() time.Duration {
	return time.Duration(r.BlockDuration) * time.Second
}

// ─────────────────────────────────────────────────────────────────────────────
// WAF
// ─────────────────────────────────────────────────────────────────────────────

// WAFConfig controls the Web Application Firewall rule engine.
type WAFConfig struct {
	Enabled bool        `yaml:"enabled"`
	Rules   []WAFRule   `yaml:"rules"`
}

// WAFRule is a single signature (regex pattern) the WAF checks against requests.
type WAFRule struct {
	ID      string `yaml:"id"`      // e.g. "sqli-001"
	Name    string `yaml:"name"`    // Human-readable description
	Pattern string `yaml:"pattern"` // Go-compatible regex string
}

// ─────────────────────────────────────────────────────────────────────────────
// Health Check
// ─────────────────────────────────────────────────────────────────────────────

// HealthCheckConfig controls periodic origin health probing.
type HealthCheckConfig struct {
	Enabled            bool   `yaml:"enabled"`
	Interval           int    `yaml:"interval"`            // seconds between pings
	Timeout            int    `yaml:"timeout"`             // seconds to wait for ping
	Path               string `yaml:"path"`                // e.g. "/health"
	HealthyThreshold   int    `yaml:"healthy_threshold"`   // successes to mark healthy
	UnhealthyThreshold int    `yaml:"unhealthy_threshold"` // failures to mark unhealthy
}

func (h HealthCheckConfig) IntervalDuration() time.Duration {
	return time.Duration(h.Interval) * time.Second
}

func (h HealthCheckConfig) TimeoutDuration() time.Duration {
	return time.Duration(h.Timeout) * time.Second
}

// ─────────────────────────────────────────────────────────────────────────────
// Logging
// ─────────────────────────────────────────────────────────────────────────────

// LoggingConfig controls log format and verbosity.
type LoggingConfig struct {
	Level  string `yaml:"level"`  // "debug" | "info" | "warn" | "error"
	Format string `yaml:"format"` // "json" | "text"
	Output string `yaml:"output"` // "stdout" | file path
}

// ─────────────────────────────────────────────────────────────────────────────
// Loader
// ─────────────────────────────────────────────────────────────────────────────

// Load reads the YAML file at the given path and parses it into a Config struct.
//
// HOW IT WORKS:
//  1. os.ReadFile reads the entire file into a []byte (byte slice)
//  2. yaml.Unmarshal decodes those bytes into our Config struct
//  3. We validate required fields
//
// Returns an error if the file can't be read or the YAML is malformed.
func Load(path string) (*Config, error) {
	// Read the raw file bytes
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: cannot read file %q: %w", path, err)
	}

	// Decode YAML into our struct.
	// yaml.Unmarshal fills in fields matching the yaml tags.
	// Unknown fields are silently ignored (helpful during development).
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: invalid YAML in %q: %w", path, err)
	}

	// Basic validation
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// validate checks for missing required fields and applies sensible defaults.
func (c *Config) validate() error {
	if c.Server.Port == 0 {
		c.Server.Port = 8080 // default port
	}
	if c.Server.ReadTimeout == 0 {
		c.Server.ReadTimeout = 30
	}
	if c.Server.WriteTimeout == 0 {
		c.Server.WriteTimeout = 30
	}
	if len(c.Routes) == 0 {
		return fmt.Errorf("config: at least one route must be defined")
	}
	for i, r := range c.Routes {
		if len(r.Origins) == 0 {
			return fmt.Errorf("config: route %d (%q) has no origins", i, r.Name)
		}
	}
	if c.Cache.DefaultTTL == 0 {
		c.Cache.DefaultTTL = 60
	}
	if c.Cache.MaxEntries == 0 {
		c.Cache.MaxEntries = 10000
	}
	if c.HealthCheck.Path == "" {
		c.HealthCheck.Path = "/health"
	}
	return nil
}

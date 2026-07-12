// Package waf implements a lightweight Web Application Firewall.
//
// HOW A WAF WORKS:
// A WAF sits in front of your application and inspects every incoming request.
// It matches the request content against known attack signatures (regex patterns).
// If any signature matches → block the request (403 Forbidden) before it ever
// reaches your application code.
//
// WHAT WE INSPECT:
//   - r.URL.Path       — the URL path (/api/users, /../etc/passwd)
//   - r.URL.RawQuery   — query parameters (?q=1'+OR+'1'='1)
//   - r.Header values  — headers can carry XSS payloads
//   - r.Body           — POST bodies can contain SQL injection
//
// PERFORMANCE NOTE:
// We compile all regex patterns ONCE at startup (regexp.MustCompile).
// Compiling regex is expensive; matching is fast. Pre-compiling is essential.
package waf

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

// ─────────────────────────────────────────────────────────────────────────────
// Rule & Engine
// ─────────────────────────────────────────────────────────────────────────────

// Rule is a compiled WAF signature ready to match against requests.
type Rule struct {
	ID      string         // e.g. "sqli-001"
	Name    string         // human-readable description
	Pattern *regexp.Regexp // pre-compiled regex for fast matching
}

// Engine is the WAF rule engine. It holds all compiled rules and runs them
// against each incoming request.
type Engine struct {
	rules []*Rule
}

// NewEngine compiles all rule patterns and returns a ready Engine.
// Panics if any pattern is invalid regex (fail-fast at startup is safer than
// silently skipping a broken rule at runtime).
func NewEngine(rawRules []RuleConfig) (*Engine, error) {
	compiled := make([]*Rule, 0, len(rawRules))
	for _, r := range rawRules {
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("waf: invalid regex for rule %q: %w", r.ID, err)
		}
		compiled = append(compiled, &Rule{
			ID:      r.ID,
			Name:    r.Name,
			Pattern: re,
		})
	}
	return &Engine{rules: compiled}, nil
}

// RuleConfig is the raw YAML representation of a WAF rule (mirrors config.yaml).
type RuleConfig struct {
	ID      string `yaml:"id"`
	Name    string `yaml:"name"`
	Pattern string `yaml:"pattern"`
}

// ─────────────────────────────────────────────────────────────────────────────
// Inspection
// ─────────────────────────────────────────────────────────────────────────────

// Inspect checks the request against all WAF rules.
// Returns the matching rule (if any) and nil if the request is clean.
func (e *Engine) Inspect(r *http.Request) *Rule {
	// Build a single string containing everything we want to scan.
	// This simplifies matching — one regex.MatchString call per rule.
	target := buildTarget(r)

	for _, rule := range e.rules {
		if rule.Pattern.MatchString(target) {
			return rule // first match wins
		}
	}
	return nil // clean request
}

// buildTarget concatenates all inspectable request fields into one string.
// Separated by newlines so patterns don't accidentally span across fields.
func buildTarget(r *http.Request) string {
	var sb strings.Builder

	// 1. URL path
	sb.WriteString(r.URL.Path)
	sb.WriteByte('\n')

	// 2. Raw query string (before URL-decoding, to catch encoded attacks)
	sb.WriteString(r.URL.RawQuery)
	sb.WriteByte('\n')

	// 3. Selected headers (User-Agent, Referer can carry payloads)
	for _, name := range []string{"User-Agent", "Referer", "Cookie", "X-Forwarded-For"} {
		if val := r.Header.Get(name); val != "" {
			sb.WriteString(val)
			sb.WriteByte('\n')
		}
	}

	// 4. Request body (for POST/PUT requests with form data or JSON)
	// io.TeeReader lets us read the body AND put it back so the proxy
	// can still forward it to the origin.
	if r.Body != nil && r.ContentLength > 0 && r.ContentLength < 1024*1024 { // skip bodies > 1MB
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
		if err == nil {
			// Put the body back! If we don't, the reverse proxy gets an empty body.
			// bytes.NewReader creates a new reader from the bytes we just read.
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			sb.Write(bodyBytes)
		}
	}

	return sb.String()
}

// ─────────────────────────────────────────────────────────────────────────────
// Middleware
// ─────────────────────────────────────────────────────────────────────────────

// Middleware returns an http.Handler that blocks requests matching WAF rules.
func (e *Engine) Middleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if matched := e.Inspect(r); matched != nil {
			// Log the block with structured fields for easy querying
			logger.Warn("WAF block",
				"rule_id", matched.ID,
				"rule_name", matched.Name,
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
			)

			// Return 403 Forbidden. Don't reveal which rule matched
			// (that would help attackers tune their evasion).
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}

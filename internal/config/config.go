// Package config loads the AFR YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
)

// DefaultListen is used when the config file does not set "listen".
const DefaultListen = "127.0.0.1:8080"

// DefaultMaxBodyBytes is the default recording limit for each body (32 MiB).
const DefaultMaxBodyBytes = 32 << 20

// Config is the top-level AFR configuration.
type Config struct {
	// Listen is the address the proxy binds to, e.g. "127.0.0.1:8080".
	Listen string `yaml:"listen"`
	// Routes maps path prefixes on the proxy to upstream APIs.
	Routes []Route `yaml:"routes"`
	// Redact adds secret names to the built-in redaction lists.
	Redact Redact `yaml:"redact"`
	// Limits caps how much of each body is recorded.
	Limits Limits `yaml:"limits"`
	// Match changes which requests replay treats as the same.
	Match Match `yaml:"match"`
	// Diff changes what `afr diff` reports.
	Diff Diff `yaml:"diff"`
}

// Match holds the JSON paths left out of request bodies before matching.
// Recordings are not changed, so the list can be edited after recording.
type Match struct {
	IgnoreRequestPaths []string `yaml:"ignore_request_paths"`
}

// Diff holds the JSON paths `afr diff` ignores in responses, on top of the
// built-in list (compare.DefaultIgnoreResponsePaths).
type Diff struct {
	IgnoreResponsePaths []string `yaml:"ignore_response_paths"`
}

// Redact lists extra secrets to remove from recordings, on top of the
// built-in lists (see internal/redact).
type Redact struct {
	// Headers are header names, matched case-insensitively.
	Headers []string `yaml:"headers"`
	// QueryParams are query parameter names, matched case-insensitively.
	QueryParams []string `yaml:"query_params"`
}

// Limits caps how many bytes of each body are recorded. Bodies over the
// limit are still forwarded in full; the recording keeps the first bytes
// and is marked incomplete ("truncated"). Zero or absent means 32 MiB.
type Limits struct {
	MaxRequestBodyBytes  int64 `yaml:"max_request_body_bytes"`
	MaxResponseBodyBytes int64 `yaml:"max_response_body_bytes"`
}

// Route forwards requests whose path starts with Prefix to Upstream.
// The prefix is stripped before forwarding, so with prefix "/openai" and
// upstream "https://api.openai.com", a request for
// "/openai/v1/chat/completions" goes to "https://api.openai.com/v1/chat/completions".
type Route struct {
	Name     string `yaml:"name"`
	Prefix   string `yaml:"prefix"`
	Upstream string `yaml:"upstream"`
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates config YAML. Unknown keys are rejected so
// typos surface immediately instead of being silently ignored.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	// A second document (after "---") would otherwise be silently ignored.
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse yaml: the file must contain exactly one YAML document (found a \"---\" separator followed by more content)")
	}
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks the config, normalizes route prefixes (leading slash, no
// trailing slash) and fills in default limits.
func (c *Config) Validate() error {
	if err := c.validateRedact(); err != nil {
		return err
	}
	if _, err := match.ParsePaths(c.Match.IgnoreRequestPaths); err != nil {
		return fmt.Errorf("match.ignore_request_paths: %w", err)
	}
	if _, err := match.ParsePaths(c.Diff.IgnoreResponsePaths); err != nil {
		return fmt.Errorf("diff.ignore_response_paths: %w", err)
	}
	if c.Limits.MaxRequestBodyBytes < 0 || c.Limits.MaxResponseBodyBytes < 0 {
		return errors.New("limits: body limits must be positive byte counts")
	}
	if c.Limits.MaxRequestBodyBytes == 0 {
		c.Limits.MaxRequestBodyBytes = DefaultMaxBodyBytes
	}
	if c.Limits.MaxResponseBodyBytes == 0 {
		c.Limits.MaxResponseBodyBytes = DefaultMaxBodyBytes
	}
	if len(c.Routes) == 0 {
		return errors.New("at least one route is required")
	}
	names := map[string]bool{}
	prefixes := map[string]bool{}
	for i := range c.Routes {
		r := &c.Routes[i]
		if r.Name == "" {
			return fmt.Errorf("route %d: name is required", i)
		}
		if names[r.Name] {
			return fmt.Errorf("route %q: duplicate name", r.Name)
		}
		names[r.Name] = true

		r.Prefix = NormalizePrefix(r.Prefix)
		if r.Prefix == "" {
			return fmt.Errorf("route %q: prefix is required and cannot be \"/\"", r.Name)
		}
		if prefixes[r.Prefix] {
			return fmt.Errorf("route %q: duplicate prefix %q", r.Name, r.Prefix)
		}
		prefixes[r.Prefix] = true

		if err := validateUpstream(r.Upstream); err != nil {
			return fmt.Errorf("route %q: %w", r.Name, err)
		}
	}
	return nil
}

func (c *Config) validateRedact() error {
	for _, h := range c.Redact.Headers {
		if !isHeaderName(h) {
			return fmt.Errorf("redact.headers: %q is not a valid header name", h)
		}
	}
	for _, q := range c.Redact.QueryParams {
		if strings.TrimSpace(q) == "" || strings.ContainsAny(q, "&= \t") {
			return fmt.Errorf("redact.query_params: %q is not a valid parameter name", q)
		}
	}
	return nil
}

// isHeaderName reports whether s is a valid HTTP header name (an RFC 9110 token).
func isHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// validateUpstream checks an upstream URL. Its error messages only echo the
// URL when it is known to hold no credentials.
func validateUpstream(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors quote the whole input, which may hold a password.
		return errors.New("upstream is not a valid URL")
	}
	if u.User != nil {
		return errors.New("upstream must not contain a username or password; send credentials as headers from the agent instead")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("upstream must be an absolute http(s) URL, got %q", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("upstream must not contain a query or fragment")
	}
	return nil
}

// NormalizePrefix returns p with a single leading slash and no trailing slash.
// It returns "" for an empty or root prefix.
func NormalizePrefix(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	return "/" + p
}

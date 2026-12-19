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
)

// DefaultListen is used when the config file does not set "listen".
const DefaultListen = "127.0.0.1:8080"

// Config is the top-level AFR configuration.
type Config struct {
	// Listen is the address the proxy binds to, e.g. "127.0.0.1:8080".
	Listen string `yaml:"listen"`
	// Routes maps path prefixes on the proxy to upstream APIs.
	Routes []Route `yaml:"routes"`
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
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks routes and normalizes prefixes (leading slash, no trailing slash).
func (c *Config) Validate() error {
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

		u, err := url.Parse(r.Upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("route %q: upstream must be an absolute http(s) URL, got %q", r.Name, r.Upstream)
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("route %q: upstream must not contain a query or fragment", r.Name)
		}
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

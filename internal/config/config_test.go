package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(`
routes:
  - name: openai
    prefix: openai/
    upstream: https://api.openai.com
  - name: mock
    prefix: /mock
    upstream: http://127.0.0.1:9090/base
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != DefaultListen {
		t.Errorf("listen = %q, want default %q", cfg.Listen, DefaultListen)
	}
	if got := cfg.Routes[0].Prefix; got != "/openai" {
		t.Errorf("prefix not normalized: %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"empty file":     ``,
		"no routes":      `listen: ":8080"`,
		"unknown key":    "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n    upstrem: http://y\n",
		"missing name":   "routes:\n  - prefix: /a\n    upstream: http://x\n",
		"root prefix":    "routes:\n  - name: a\n    prefix: /\n    upstream: http://x\n",
		"bad scheme":     "routes:\n  - name: a\n    prefix: /a\n    upstream: ftp://x\n",
		"relative url":   "routes:\n  - name: a\n    prefix: /a\n    upstream: api.openai.com\n",
		"dup prefix":     "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n  - name: b\n    prefix: a/\n    upstream: http://y\n",
		"dup name":       "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n  - name: a\n    prefix: /b\n    upstream: http://y\n",
		"query upstream": "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x?k=v\n",
	}
	for name, yml := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(yml)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoadExampleConfig(t *testing.T) {
	path := filepath.Join("..", "..", "afr.example.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Skip("example config not present")
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("example config should be valid: %v", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil || !strings.Contains(err.Error(), "read config") {
		t.Fatalf("got %v", err)
	}
}

// Item 13: a file with several YAML documents must be rejected, not
// silently reduced to the first one.
func TestParseRejectsMultipleDocuments(t *testing.T) {
	yml := "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n---\nroutes:\n  - name: b\n    prefix: /b\n    upstream: http://y\n"
	_, err := Parse([]byte(yml))
	if err == nil || !strings.Contains(err.Error(), "document") {
		t.Fatalf("want a multiple-documents error, got %v", err)
	}
}

// Item 13: credentials in an upstream URL are rejected, and the password
// never appears in the error message, even when the URL is otherwise invalid.
func TestParseRejectsUpstreamCredentials(t *testing.T) {
	for _, upstream := range []string{
		"https://user:hunter2@api.example.com",
		"https://hunter2@api.example.com",
		"http://user:hunter2@api.example.com:badport", // url.Parse itself fails
		"ftp://user:hunter2@api.example.com",          // wrong scheme too
	} {
		yml := "routes:\n  - name: a\n    prefix: /a\n    upstream: " + upstream + "\n"
		_, err := Parse([]byte(yml))
		if err == nil {
			t.Errorf("%s: expected an error", upstream)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error leaks the secret: %v", upstream, err)
		}
	}
}

// Items 9 and 10: redaction lists and body limits.
func TestParseRedactAndLimits(t *testing.T) {
	base := "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n"
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.MaxRequestBodyBytes != DefaultMaxBodyBytes || cfg.Limits.MaxResponseBodyBytes != DefaultMaxBodyBytes {
		t.Errorf("default limits = %+v, want 32 MiB each", cfg.Limits)
	}

	cfg, err = Parse([]byte(base + `
redact:
  headers: [X-Custom-Token]
  query_params: [sig]
limits:
  max_request_body_bytes: 1024
  max_response_body_bytes: 2048
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Redact.Headers) != 1 || cfg.Redact.Headers[0] != "X-Custom-Token" ||
		len(cfg.Redact.QueryParams) != 1 || cfg.Redact.QueryParams[0] != "sig" {
		t.Errorf("redact = %+v", cfg.Redact)
	}
	if cfg.Limits.MaxRequestBodyBytes != 1024 || cfg.Limits.MaxResponseBodyBytes != 2048 {
		t.Errorf("limits = %+v", cfg.Limits)
	}
}

func TestParseRejectsBadRedactAndLimits(t *testing.T) {
	base := "routes:\n  - name: a\n    prefix: /a\n    upstream: http://x\n"
	cases := map[string]string{
		"empty header":       "redact:\n  headers: [\"\"]\n",
		"header with space":  "redact:\n  headers: [\"X Token\"]\n",
		"header with colon":  "redact:\n  headers: [\"X-Token:\"]\n",
		"empty query param":  "redact:\n  query_params: [\" \"]\n",
		"param with equals":  "redact:\n  query_params: [\"a=b\"]\n",
		"negative limit":     "limits:\n  max_request_body_bytes: -1\n",
		"unknown nested key": "redact:\n  header: [X-Token]\n",
		"unknown limit key":  "limits:\n  max_body: 10\n",
		"limit not a number": "limits:\n  max_response_body_bytes: 32MB\n",
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(base + extra)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestIgnorePaths(t *testing.T) {
	route := "routes:\n  - {name: a, prefix: /a, upstream: http://x}\n"
	cfg, err := Parse([]byte(route + "diff:\n  ignore_response_paths: ['data[*].ts']\nmatch:\n  ignore_request_paths: [metadata.request_id]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Diff.IgnoreResponsePaths) != 1 || len(cfg.Match.IgnoreRequestPaths) != 1 {
		t.Errorf("%+v", cfg)
	}
	for _, key := range []string{"diff:\n  ignore_response_paths", "match:\n  ignore_request_paths"} {
		_, err := Parse([]byte(route + key + ": ['a..b']\n"))
		if err == nil || !strings.Contains(err.Error(), "a..b") || !strings.Contains(err.Error(), strings.TrimSpace(strings.Split(key, "\n")[1])) {
			t.Errorf("%s: %v", key, err)
		}
	}
}

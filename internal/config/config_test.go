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

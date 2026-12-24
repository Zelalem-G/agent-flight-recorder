package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestVersionText(t *testing.T) {
	installed := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0", Sum: "h1:abc="}}
	// go build in a clone invents a version from the last commit, without a sum.
	local := &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261224-abcdef+dirty"}}
	for name, tc := range map[string]struct {
		version, commit, date string
		info                  *debug.BuildInfo
		want                  string
	}{
		"plain go build":    {"dev", "", "", local, "afr dev"},
		"no build info":     {"dev", "", "", nil, "afr dev"},
		"go install":        {"dev", "", "", installed, "afr v0.1.0"},
		"release":           {"v0.1.0", "abc123", "2026-12-24T10:00:00Z", local, "afr v0.1.0 (commit abc123, built 2026-12-24T10:00:00Z)"},
		"stamped installed": {"v0.2.0", "abc123", "2026-12-24T10:00:00Z", installed, "afr v0.2.0 (commit abc123, built 2026-12-24T10:00:00Z)"},
	} {
		if got := versionText(tc.version, tc.commit, tc.date, tc.info); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// The release workflow sets these variables by name; -X ignores a wrong name
// without a word.
func TestVersionIsStampedByLdflags(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "afr.exe")
	flags := "-X main.version=v9.8.7 -X main.commit=abc123 -X main.date=2026-12-24T10:00:00Z"
	if out, err := exec.Command("go", "build", "-ldflags", flags, "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != "afr v9.8.7 (commit abc123, built 2026-12-24T10:00:00Z)" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestVersionCommandOfAPlainBuild(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 || stdout.String() != "afr dev\n" {
		t.Errorf("exit code %d, %q", code, stdout.String())
	}
}

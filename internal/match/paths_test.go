package match

import (
	"strings"
	"testing"
)

func mustPaths(t *testing.T, list ...string) Paths {
	t.Helper()
	p, err := ParsePaths(list)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPathsMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"id", "id", true},
		{"id", "identity", false},
		{"id", "data.id", false}, // paths start at the root
		{"usage", "usage.total_tokens", true},
		{"usage.total_time", "usage", false}, // the parent itself changed
		{"m[*].id", "m[12].id", true},
		{"m[*].id", "m.id", false},
		{"m[1].id", "m[1].id", true},
		{"m[1].id", "m[2].id", false},
		{"m[*]", "m[3].a.b[0]", true},
		{"[*].id", "[0].id", true},
		{`["a.b"].c`, `["a.b"].c`, true},
		{`["a.b"]`, "a.b", false},
	}
	for _, c := range cases {
		if got := mustPaths(t, c.pattern).Match(c.path); got != c.want {
			t.Errorf("%q matches %q = %t, want %t", c.pattern, c.path, got, c.want)
		}
	}
}

func TestParsePathsRejectsMistakes(t *testing.T) {
	for _, bad := range []string{"", " ", ".a", "a.", "a..b", "a[", "a[]", "a[x]", "a[-1]", "a[*", "a.*", "*", `a["b]`, "a[0]b", "$.a"} {
		if _, err := ParsePaths([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		} else if !strings.Contains(err.Error(), `"`+strings.ReplaceAll(bad, `"`, `\"`)+`"`) {
			t.Errorf("error does not quote %q: %v", bad, err)
		}
	}
}

func TestStrip(t *testing.T) {
	cases := []struct{ name, patterns, body, want string }{
		{"key", "metadata.request_id", `{"metadata":{"request_id":"x","user":"u"},"a":1}`, `{"a":1,"metadata":{"user":"u"}}`},
		{"subtree", "metadata", `{"metadata":{"request_id":"x"},"a":1}`, `{"a":1}`},
		{"every item", "m[*].ts", `{"m":[{"ts":1,"c":"a"},{"ts":2,"c":"b"}]}`, `{"m":[{"c":"a"},{"c":"b"}]}`},
		{"absent path", "nope.x", `{"a":1.0}`, `{"a":1.0}`},
		{"wrong type on the way", "a.b[0]", `{"a":5}`, `{"a":5}`},
		{"whole items", "m[*]", `{"m":[1,2]}`, `{"m":[]}`},
		{"one item keeps the others in place", "m[1]", `{"m":[1,2,3]}`, `{"m":[1,null,3]}`},
		{"not JSON", "a", `a=1`, `a=1`},
	}
	for _, c := range cases {
		if got := string(mustPaths(t, c.patterns).Strip([]byte(c.body))); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	if got := string(Paths(nil).Strip([]byte(`{ "a": 1 }`))); got != `{ "a": 1 }` {
		t.Errorf("an empty list must leave the body alone: %s", got)
	}
}

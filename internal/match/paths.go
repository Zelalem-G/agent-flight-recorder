package match

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Paths is a list of JSON paths to ignore, in the syntax the diff engine
// prints: messages[3].content, ["key.with.dots"].x. [*] stands for any array
// index. A path covers everything below it.
type Paths [][]step

// step is one level of a path: an object key, an array index, or any index.
type step struct {
	key     string
	index   int
	isIndex bool
	any     bool // [*]
}

// ParsePaths parses a list of paths from the config file.
func ParsePaths(list []string) (Paths, error) {
	var out Paths
	for _, s := range list {
		steps, err := parsePath(s)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", s, err)
		}
		out = append(out, steps)
	}
	return out, nil
}

func parsePath(s string) ([]step, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("it is empty")
	}
	var steps []step
	rest := s
	for rest != "" {
		if rest[0] == '[' {
			st, after, err := parseBracket(rest[1:])
			if err != nil {
				return nil, err
			}
			steps, rest = append(steps, st), after
			if rest != "" && rest[0] != '.' && rest[0] != '[' {
				return nil, fmt.Errorf("expected . or [ after ]")
			}
			continue
		}
		if len(steps) > 0 { // every key but the first follows a dot
			rest = rest[1:]
		}
		end := strings.IndexAny(rest, ".[")
		if end < 0 {
			end = len(rest)
		}
		key := rest[:end]
		switch key {
		case "":
			return nil, fmt.Errorf("a key is missing")
		case "*":
			return nil, fmt.Errorf("* only works for array items, as [*]")
		case "$":
			return nil, fmt.Errorf("paths start at the first key, without $")
		}
		steps, rest = append(steps, step{key: key}), rest[end:]
	}
	return steps, nil
}

// parseBracket parses what follows a "[", up to and including the "]".
func parseBracket(s string) (step, string, error) {
	if strings.HasPrefix(s, `"`) {
		quoted, err := strconv.QuotedPrefix(s)
		if err != nil || !strings.HasPrefix(s[len(quoted):], "]") {
			return step{}, "", fmt.Errorf(`expected ["key"]`)
		}
		key, err := strconv.Unquote(quoted)
		return step{key: key}, s[len(quoted)+1:], err
	}
	inside, after, ok := strings.Cut(s, "]")
	if !ok {
		return step{}, "", fmt.Errorf("a ] is missing")
	}
	if inside == "*" {
		return step{isIndex: true, any: true}, after, nil
	}
	n, err := strconv.ParseUint(inside, 10, 31)
	if err != nil {
		return step{}, "", fmt.Errorf(`[%s] is not an index, [*] or ["key"]`, inside)
	}
	return step{isIndex: true, index: int(n)}, after, nil
}

// Match reports whether path, as printed by the diff engine, is covered by
// one of the paths.
func (p Paths) Match(path string) bool {
	if len(p) == 0 {
		return false
	}
	got, err := parsePath(path)
	if err != nil {
		return false // the root (""), or a key named * or $: never ignored
	}
	for _, pattern := range p {
		if covers(pattern, got) {
			return true
		}
	}
	return false
}

func covers(pattern, path []step) bool {
	if len(pattern) > len(path) {
		return false
	}
	for i, want := range pattern {
		if want.any && path[i].isIndex {
			continue
		}
		if want != path[i] {
			return false
		}
	}
	return true
}

// Strip returns the body without the listed paths, so that two bodies which
// differ only there get the same fingerprint. A body that is not JSON, or an
// empty list, is returned as it is.
func (p Paths) Strip(body []byte) []byte {
	if len(p) == 0 {
		return body
	}
	v, ok := DecodeJSON(body)
	if !ok {
		return body
	}
	for _, steps := range p {
		v, _ = strip(v, steps)
	}
	out, ok := encodeCanonical(clean(v))
	if !ok {
		return body
	}
	return out
}

// gone marks a removed array item. Items are not simply deleted, because
// that would shift the ones after it to another index.
type gone struct{}

// strip removes one path from v. The second result is true if v itself is
// what the path points at.
func strip(v any, steps []step) (any, bool) {
	if len(steps) == 0 {
		return gone{}, true
	}
	s := steps[0]
	switch node := v.(type) {
	case map[string]any:
		if child, ok := node[s.key]; ok && !s.isIndex {
			if next, remove := strip(child, steps[1:]); remove {
				delete(node, s.key)
			} else {
				node[s.key] = next
			}
		}
	case []any:
		for i := range node {
			if s.isIndex && (s.any || s.index == i) {
				node[i], _ = strip(node[i], steps[1:])
			}
		}
	}
	return v, false
}

// clean drops removed items from the end of arrays, where a missing item and
// an ignored one are the same thing, and turns the others into null.
func clean(v any) any {
	switch node := v.(type) {
	case map[string]any:
		for k := range node {
			node[k] = clean(node[k])
		}
	case []any:
		for len(node) > 0 && node[len(node)-1] == (gone{}) {
			node = node[:len(node)-1]
		}
		for i := range node {
			node[i] = clean(node[i])
		}
		return node
	case gone:
		return json.RawMessage("null")
	}
	return v
}

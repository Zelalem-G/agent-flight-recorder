// Package diff says exactly where two recorded exchanges differ, down to the
// JSON field. It is the only diff implementation in AFR: the replay
// divergence report and both halves of `afr diff` use it.
//
// Bodies are parsed by the same rules as replay matching (match.DecodeJSON),
// so two bodies have no differences exactly when they match.
package diff

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
)

// Kind is the kind of change. The values are part of the --json contract.
type Kind string

const (
	Changed      Kind = "changed"
	TypeChanged  Kind = "type_changed"
	Added        Kind = "added"         // key only in the new object
	Removed      Kind = "removed"       // key only in the old object
	ArrayLonger  Kind = "array_longer"  // one per item past the end of the old array
	ArrayShorter Kind = "array_shorter" // one per item past the end of the new array
	BodyDiffers  Kind = "body_differs"  // not comparable as JSON; the values are sizes
)

// Part is the part of the exchange a difference is in.
type Part string

const (
	PartMethod       Part = "method"
	PartPath         Part = "path"
	PartQuery        Part = "query"
	PartBody         Part = "body"
	PartStatus       Part = "status"
	PartCompleteness Part = "completeness"
)

// Difference is one place where two exchanges differ.
type Difference struct {
	Part Part `json:"part"`
	// Path locates the value, like messages[3].content. Empty is the root.
	Path string `json:"path"`
	Kind Kind   `json:"kind"`
	// Old and New are JSON text, shortened for display. Empty means the
	// value does not exist on that side (JSON text itself is never empty).
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

// Label names the place that differs, for people.
func (d Difference) Label() string {
	switch {
	case d.Part == PartQuery && d.Path != "":
		return "query parameter " + d.Path
	case d.Part == PartBody && d.Path != "":
		return d.Path
	}
	return string(d.Part)
}

// Summary is the label and the kind of change, without the values.
func (d Difference) Summary() string {
	what := map[Kind]string{
		Changed:      "changed",
		TypeChanged:  "changed type",
		Added:        "added",
		Removed:      "removed",
		ArrayLonger:  "added (array is longer)",
		ArrayShorter: "removed (array is shorter)",
		BodyDiffers:  "differs (not comparable as JSON)",
	}[d.Kind]
	return d.Label() + " " + what
}

// Describe is the summary followed by the values, each after its side's name.
func (d Difference) Describe(oldName, newName string) string {
	var vals []string
	if d.Old != "" {
		vals = append(vals, oldName+" "+d.Old)
	}
	if d.New != "" {
		vals = append(vals, newName+" "+d.New)
	}
	if len(vals) == 0 {
		return d.Summary() + " (values not shown)"
	}
	return d.Summary() + ": " + strings.Join(vals, ", ")
}

// Request is the part of a request that replay matching looks at. Query must
// already be canonical, with secrets replaced.
type Request struct {
	Method, Path, Query string
	Body                []byte
}

// Options changes how values are reported. The zero value shows them.
type Options struct {
	// HideValues replaces each value with its length and a short hash, for
	// logs that other people can read. Paths and kinds stay.
	HideValues bool
}

// Requests compares two requests, showing values. See Options.Requests.
func Requests(a, b Request) []Difference { return Options{}.Requests(a, b) }

// Bodies compares two bodies, showing values. See Options.Bodies.
func Bodies(a, b []byte) []Difference { return Options{}.Bodies(a, b) }

// Ignore drops the differences in one part whose path is on the list, and
// says how many it dropped.
func Ignore(ds []Difference, part Part, paths match.Paths) (kept []Difference, ignored int) {
	for _, d := range ds {
		if d.Part == part && paths.Match(d.Path) {
			ignored++
		} else {
			kept = append(kept, d)
		}
	}
	return kept, ignored
}

// Requests compares method, path, query and body, in that order.
func (o Options) Requests(a, b Request) []Difference {
	out := o.scalar(PartMethod, a.Method, b.Method)
	out = append(out, o.scalar(PartPath, a.Path, b.Path)...)
	if a.Query != b.Query {
		q := o.walk(PartQuery, "", queryDoc(a.Query), queryDoc(b.Query), nil)
		if len(q) == 0 { // differs only in text that cannot be decoded
			q = o.scalar(PartQuery, a.Query, b.Query)
		}
		out = append(out, q...)
	}
	return append(out, o.Bodies(a.Body, b.Body)...)
}

// Response is the part of a response worth comparing. Headers are left out:
// dates and request IDs differ on every call.
type Response struct {
	Status     int
	Body       []byte
	Incomplete string // why the recording is incomplete; empty if complete
}

// Responses compares status, completeness and body, in that order.
func Responses(a, b Response) []Difference {
	state := func(reason string) string {
		if reason == "" {
			return "complete"
		}
		return "incomplete: " + reason
	}
	out := Options{}.walk(PartStatus, "", json.Number(strconv.Itoa(a.Status)), json.Number(strconv.Itoa(b.Status)), nil)
	out = append(out, Options{}.scalar(PartCompleteness, state(a.Incomplete), state(b.Incomplete))...)
	return append(out, Bodies(a.Body, b.Body)...)
}

func (o Options) scalar(p Part, a, b string) []Difference {
	return o.walk(p, "", a, b, nil)
}

// Bodies compares two bodies field by field. The result is ordered by path:
// keys by name, array items by number. Unless both are JSON objects or
// arrays, any difference is reported as a single BodyDiffers with the sizes.
func (o Options) Bodies(a, b []byte) []Difference {
	if bytes.Equal(a, b) {
		return nil
	}
	va, okA := match.DecodeJSON(a)
	vb, okB := match.DecodeJSON(b)
	if !okA || !okB {
		return []Difference{{Part: PartBody, Kind: BodyDiffers, Old: size(a), New: size(b)}}
	}
	return o.walk(PartBody, "", va, vb, nil)
}

func size(b []byte) string {
	if len(b) == 1 {
		return "1 byte"
	}
	return fmt.Sprintf("%d bytes", len(b))
}

// queryDoc turns a query string into a JSON-like object, so it goes through
// the same comparison as a body. A repeated parameter becomes an array.
func queryDoc(q string) any {
	doc := map[string]any{}
	for _, piece := range strings.Split(q, "&") {
		if piece == "" {
			continue
		}
		k, v, _ := strings.Cut(piece, "=")
		key, errK := url.QueryUnescape(k)
		val, errV := url.QueryUnescape(v)
		if errK != nil || errV != nil {
			key, val = k, v
		}
		switch prev := doc[key].(type) {
		case nil:
			doc[key] = val
		case []any:
			doc[key] = append(prev, val)
		default:
			doc[key] = []any{prev, val}
		}
	}
	return doc
}

// walk appends the differences between two decoded JSON values. Objects are
// visited in key order and arrays by index, which keeps the output sorted.
func (o Options) walk(part Part, path string, a, b any, out []Difference) []Difference {
	add := func(path string, kind Kind, old, new string) {
		out = append(out, Difference{Part: part, Path: path, Kind: kind, Old: old, New: new})
	}
	if typeName(a) != typeName(b) {
		add(path, TypeChanged, o.render(a, 0), o.render(b, 0))
		return out
	}
	switch a := a.(type) {
	case map[string]any:
		b := b.(map[string]any)
		keys := make([]string, 0, len(a)+len(b))
		for k := range a {
			keys = append(keys, k)
		}
		for k := range b {
			if _, both := a[k]; !both {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			va, inA := a[k]
			vb, inB := b[k]
			switch {
			case !inA:
				add(joinKey(path, k), Added, "", o.render(vb, 0))
			case !inB:
				add(joinKey(path, k), Removed, o.render(va, 0), "")
			default:
				out = o.walk(part, joinKey(path, k), va, vb, out)
			}
		}
	case []any:
		b := b.([]any)
		for i := range max(len(a), len(b)) {
			item := path + "[" + strconv.Itoa(i) + "]"
			switch {
			case i >= len(a):
				add(item, ArrayLonger, "", o.render(b[i], 0))
			case i >= len(b):
				add(item, ArrayShorter, o.render(a[i], 0), "")
			default:
				out = o.walk(part, item, a[i], b[i], out)
			}
		}
	case string:
		if b := b.(string); a != b {
			at := commonPrefix(a, b)
			add(path, Changed, o.render(a, at), o.render(b, at))
		}
	default: // json.Number (compared as written: 1 is not 1.0), bool, nil
		if a != b {
			add(path, Changed, o.render(a, 0), o.render(b, 0))
		}
	}
	return out
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	default:
		return "object"
	}
}

// joinKey adds an object key to a path. Keys that would make the path
// ambiguous are written as ["some key"].
func joinKey(path, key string) string {
	special := func(r rune) bool {
		return strings.ContainsRune(`.[]"`, r) || unicode.IsSpace(r) || !unicode.IsPrint(r)
	}
	switch {
	case key == "" || strings.ContainsFunc(key, special):
		return path + "[" + strconv.Quote(key) + "]"
	case path == "":
		return key
	}
	return path + "." + key
}

const (
	maxValue = 120 // characters shown of a value
	lead     = 40  // of which this many come before the change
)

// render returns v as compact JSON, shortened to maxValue characters. at is
// the byte offset in a string where it starts to differ from the other side:
// a long string is cut around that point, so that the change stays visible.
func (o Options) render(v any, at int) string {
	s, isString := v.(string)
	if !isString {
		s = encode(v)
	}
	total := utf8.RuneCountInString(s)
	if o.HideValues {
		sum := sha256.Sum256([]byte(s))
		unit := "characters"
		if total == 1 {
			unit = "character"
		}
		return fmt.Sprintf("[%d %s, sha256 %x]", total, unit, sum[:6])
	}
	if total <= maxValue {
		if isString {
			return encode(s)
		}
		return s
	}

	start := back(s, at, lead)
	end := forward(s, start, maxValue)
	if end == len(s) {
		start = back(s, end, maxValue) // use the whole window
	}
	cut := s[start:end]
	if start > 0 {
		cut = "..." + cut
	}
	if end < len(s) {
		cut += "..."
	}
	if isString {
		cut = encode(cut)
	}
	return fmt.Sprintf("%s [%d of %d characters]", cut, maxValue, total)
}

// back returns the offset n characters before i; forward, n after.
func back(s string, i, n int) int {
	for ; n > 0 && i > 0; n-- {
		_, w := utf8.DecodeLastRuneInString(s[:i])
		i -= w
	}
	return i
}

func forward(s string, i, n int) int {
	for ; n > 0 && i < len(s); n-- {
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return i
}

// commonPrefix returns how many leading bytes a and b share, without
// splitting a character.
func commonPrefix(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	return i
}

func encode(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "(cannot be shown)" // decoded JSON always encodes
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

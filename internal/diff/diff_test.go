package diff

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
)

func body(path string, kind Kind, old, new string) Difference {
	return Difference{Part: PartBody, Path: path, Kind: kind, Old: old, New: new}
}

func TestBodies(t *testing.T) {
	cases := []struct {
		name, a, b string
		want       []Difference
	}{
		{"identical", `{"a":[1,{"b":null}]}`, `{"a":[1,{"b":null}]}`, nil},
		{"key order and whitespace do not matter", `{"a":1,"b":2}`, "{ \"b\": 2,\n \"a\": 1 }", nil},
		{"changed value", `{"model":"x"}`, `{"model":"y"}`, []Difference{body("model", Changed, `"x"`, `"y"`)}},
		{"added key", `{"a":1}`, `{"a":1,"b":true}`, []Difference{body("b", Added, "", "true")}},
		{"removed key", `{"a":1,"b":{"c":1}}`, `{"a":1}`, []Difference{body("b", Removed, `{"c":1}`, "")}},
		{"added null is not absent", `{}`, `{"a":null}`, []Difference{body("a", Added, "", "null")}},
		{"type change", `{"t":1}`, `{"t":"1"}`, []Difference{body("t", TypeChanged, "1", `"1"`)}},
		{"null to value is a type change", `{"t":null}`, `{"t":false}`, []Difference{body("t", TypeChanged, "null", "false")}},
		{"object to array at the root", `{"a":1}`, `[1]`, []Difference{body("", TypeChanged, `{"a":1}`, "[1]")}},
		{"array longer", `{"m":[1]}`, `{"m":[1,2,3]}`,
			[]Difference{body("m[1]", ArrayLonger, "", "2"), body("m[2]", ArrayLonger, "", "3")}},
		{"array shorter", `{"m":[1,2]}`, `{"m":[1]}`, []Difference{body("m[1]", ArrayShorter, "2", "")}},
		{"element changed", `[1,2,3]`, `[1,9,3]`, []Difference{body("[1]", Changed, "2", "9")}},
		{"element changed and array longer", `{"m":["a"]}`, `{"m":["b","c"]}`,
			[]Difference{body("m[0]", Changed, `"a"`, `"b"`), body("m[1]", ArrayLonger, "", `"c"`)}},
		{"nested objects and arrays", `{"tools":[{"function":{"name":"f"}}]}`, `{"tools":[{"function":{"name":"g"}}]}`,
			[]Difference{body("tools[0].function.name", Changed, `"f"`, `"g"`)}},
		{"deeply nested", `{"a":[{"b":{"c":[[{"d":{"e":[0,0,{"f":1}]}}]]}}]}`, `{"a":[{"b":{"c":[[{"d":{"e":[0,0,{"f":2}]}}]]}}]}`,
			[]Difference{body("a[0].b.c[0][0].d.e[2].f", Changed, "1", "2")}},
		{"1 and 1.0 are different", `{"n":1}`, `{"n":1.0}`, []Difference{body("n", Changed, "1", "1.0")}},
		{"large integers keep every digit", `{"n":9007199254740993}`, `{"n":9007199254740992}`,
			[]Difference{body("n", Changed, "9007199254740993", "9007199254740992")}},
		{"keys that would make a path ambiguous are quoted", `{"a.b":1,"":1,"x y":{"k":1}}`, `{"a.b":2,"":2,"x y":{"k":2}}`,
			[]Difference{body(`[""]`, Changed, "1", "2"), body(`["a.b"]`, Changed, "1", "2"), body(`["x y"].k`, Changed, "1", "2")}},
		{"HTML characters shown as is", `{"a":"<b>"}`, `{"a":"&"}`, []Difference{body("a", Changed, `"<b>"`, `"&"`)}},

		{"non-JSON pair", "plain text", "other text!", []Difference{body("", BodyDiffers, "10 bytes", "11 bytes")}},
		{"identical non-JSON", "plain text", "plain text", nil},
		{"JSON against non-JSON", `{"a":1}`, "a=1", []Difference{body("", BodyDiffers, "7 bytes", "3 bytes")}},
		{"empty against JSON", "", `{}`, []Difference{body("", BodyDiffers, "0 bytes", "2 bytes")}},
		{"cut-off JSON", `{"a":[1,`, `{"a":[2,`, []Difference{body("", BodyDiffers, "8 bytes", "8 bytes")}},
		{"trailing content", `{} x`, `{}`, []Difference{body("", BodyDiffers, "4 bytes", "2 bytes")}},
		{"duplicate keys are not comparable by field", `{"a":1,"a":2}`, `{"a":2}`, []Difference{body("", BodyDiffers, "13 bytes", "7 bytes")}},
		{"binary", "\xff\x00", "\x00", []Difference{body("", BodyDiffers, "2 bytes", "1 byte")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Bodies([]byte(c.a), []byte(c.b))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
			// The report must agree with replay matching: no differences
			// exactly when the two bodies hash the same.
			if same := match.BodyHash([]byte(c.a)) == match.BodyHash([]byte(c.b)); same != (len(got) == 0) {
				t.Errorf("BodyHash equal = %t, but %d differences", same, len(got))
			}
		})
	}
}

// Keys sort by name and array items by number: [2] before [10].
func TestResultsAreOrderedByPath(t *testing.T) {
	a, b := make([]string, 12), make([]string, 12)
	for i := range a {
		a[i], b[i] = "0", "0"
	}
	b[2], b[10] = "1", "1"
	docA := fmt.Sprintf(`{"z":1,"m":[%s],"b":1}`, strings.Join(a, ","))
	docB := fmt.Sprintf(`{"b":2,"m":[%s],"z":2}`, strings.Join(b, ","))
	for range 20 { // map iteration order must not leak through
		var paths []string
		for _, d := range Bodies([]byte(docA), []byte(docB)) {
			paths = append(paths, d.Path)
		}
		if got := strings.Join(paths, " "); got != "b m[2] m[10] z" {
			t.Fatalf("order: %s", got)
		}
	}
}

func TestVeryDeepNestingDoesNotCrash(t *testing.T) {
	for _, depth := range []int{5000, 200000} {
		a := strings.Repeat("[", depth) + "1" + strings.Repeat("]", depth)
		b := strings.Repeat("[", depth) + "2" + strings.Repeat("]", depth)
		if got := Bodies([]byte(a), []byte(b)); len(got) != 1 {
			t.Errorf("depth %d: %d differences, want 1", depth, len(got))
		}
	}
}

func TestLongValuesAreTruncated(t *testing.T) {
	long := strings.Repeat("é", 500)
	got := Bodies([]byte(`{}`), []byte(`{"a":"`+long+`"}`))[0].New
	if want := `"` + strings.Repeat("é", 120) + `..." [120 of 500 characters]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	exact := strings.Repeat("x", 120)
	if got := Bodies([]byte(`{}`), []byte(`{"a":"`+exact+`"}`))[0].New; got != `"`+exact+`"` {
		t.Errorf("120 characters should not be truncated: %s", got)
	}
	if got := Bodies([]byte(`{}`), []byte(`{"a":[`+strings.Repeat("1,", 200)+`1]}`))[0].New; !strings.HasSuffix(got, "... [120 of 403 characters]") {
		t.Errorf("long array: %s", got)
	}
}

// One word changed deep inside a long prompt: showing the first 120
// characters of each would print two identical values.
func TestTruncationShowsTheChangedPart(t *testing.T) {
	pre, post := strings.Repeat("before ", 100), strings.Repeat(" after", 100)
	d := Bodies([]byte(`{"p":"`+pre+`PARIS`+post+`"}`), []byte(`{"p":"`+pre+`TOKYO`+post+`"}`))[0]
	if !strings.Contains(d.Old, "before PARIS after") || !strings.Contains(d.New, "before TOKYO after") {
		t.Errorf("the change is not visible:\n%s\n%s", d.Old, d.New)
	}
	for _, v := range []string{d.Old, d.New} {
		if !strings.HasPrefix(v, `"...`) || !strings.HasSuffix(v, `..." [120 of 1305 characters]`) {
			t.Errorf("truncation not marked: %s", v)
		}
	}
	// A change at the very end still fills the window, and is not marked as cut there.
	d = Bodies([]byte(`{"p":"`+pre+`X"}`), []byte(`{"p":"`+pre+`Y"}`))[0]
	if !strings.HasSuffix(d.Old, `before X" [120 of 701 characters]`) || !strings.HasPrefix(d.Old, `"...`) {
		t.Errorf("change at the end: %s", d.Old)
	}
}

func TestRequests(t *testing.T) {
	a := Request{Method: "POST", Path: "/a", Query: "k=1&t=x&t=y", Body: []byte(`{"q":1}`)}
	if got := Requests(a, a); len(got) != 0 {
		t.Errorf("identical requests: %+v", got)
	}
	b := Request{Method: "PUT", Path: "/b", Query: "n=5&t=x&t=z", Body: []byte(`{"q":2}`)}
	want := []Difference{
		{Part: PartMethod, Kind: Changed, Old: `"POST"`, New: `"PUT"`},
		{Part: PartPath, Kind: Changed, Old: `"/a"`, New: `"/b"`},
		{Part: PartQuery, Path: "k", Kind: Removed, Old: `"1"`},
		{Part: PartQuery, Path: "n", Kind: Added, New: `"5"`},
		{Part: PartQuery, Path: "t[1]", Kind: Changed, Old: `"y"`, New: `"z"`},
		{Part: PartBody, Path: "q", Kind: Changed, Old: "1", New: "2"},
	}
	if got := Requests(a, b); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// Queries that cannot be decoded still count as different.
	if got := Requests(Request{Query: "a=%zz"}, Request{Query: "a=%yy"}); len(got) == 0 {
		t.Error("undecodable queries: no difference reported")
	}
}

func TestResponses(t *testing.T) {
	got := Responses(Response{Status: 200, Body: []byte(`{"a":1}`)}, Response{Status: 500, Body: []byte(`{"a":2}`), Incomplete: "truncated"})
	want := []Difference{
		{Part: PartStatus, Kind: Changed, Old: "200", New: "500"},
		{Part: PartCompleteness, Kind: Changed, Old: `"complete"`, New: `"incomplete: truncated"`},
		{Part: PartBody, Path: "a", Kind: Changed, Old: "1", New: "2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestDescribe(t *testing.T) {
	cases := []struct {
		d    Difference
		want string
	}{
		{body("a", Changed, "1", "2"), "a changed: recorded 1, received 2"},
		{body("a", TypeChanged, "1", `"1"`), `a changed type: recorded 1, received "1"`},
		{body("a", Added, "", "2"), "a added: received 2"},
		{body("a", Removed, "1", ""), "a removed: recorded 1"},
		{body("m[1]", ArrayLonger, "", "2"), "m[1] added (array is longer): received 2"},
		{body("m[1]", ArrayShorter, "2", ""), "m[1] removed (array is shorter): recorded 2"},
		{body("", BodyDiffers, "3 bytes", "4 bytes"), "body differs (not comparable as JSON): recorded 3 bytes, received 4 bytes"},
		{body("", TypeChanged, "{}", "[]"), "body changed type: recorded {}, received []"},
		{Difference{Part: PartQuery, Path: "q", Kind: Changed}, "query parameter q changed (values not shown)"},
		{Difference{Part: PartStatus, Kind: Changed, Old: "200", New: "500"}, "status changed: recorded 200, received 500"},
	}
	for _, c := range cases {
		if got := c.d.Describe("recorded", "received"); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

// Ignoring differences after a diff (afr diff) and removing the paths before
// hashing (replay matching) must agree on whether two bodies are the same.
func TestIgnoringAgreesWithMatching(t *testing.T) {
	docs := []string{
		`{}`, `{"m":[]}`, `{"m":[1]}`, `{"m":[2]}`, `{"m":[1,2]}`, `{"m":[1,null]}`, `{"m":[1,2,3]}`, `{"m":[1,3]}`, `{"m":[1,null,3]}`,
		`{"m":{"id":1}}`, `{"m":[{"id":1}]}`, `{"m":[{"id":2}]}`, `{"m":[{"id":2,"x":1}]}`, `{"m":[{}]}`, `{"id":1}`, `{"id":{"a":1},"m":[]}`, `[]`, `[{"id":1}]`, `[{}]`,
	}
	for _, patterns := range [][]string{{"id"}, {"m[*].id"}, {"m[1]"}, {"m[0]"}, {"m[*]"}, {"m"}, {"[*].id"}, {"m[1]", "m[2]"}, {"m[0].id", "id"}} {
		p, err := match.ParsePaths(patterns)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range docs {
			for _, b := range docs {
				kept, _ := Ignore(Bodies([]byte(a), []byte(b)), PartBody, p)
				same := match.BodyHash(p.Strip([]byte(a))) == match.BodyHash(p.Strip([]byte(b)))
				if same != (len(kept) == 0) {
					t.Errorf("%v: %s and %s: matching says same=%t, diff keeps %+v", patterns, a, b, same, kept)
				}
			}
		}
	}
}

func TestIgnoreCountsAndOnlyTouchesItsPart(t *testing.T) {
	p, _ := match.ParsePaths([]string{"id"})
	ds := []Difference{body("id", Changed, "1", "2"), body("a", Changed, "1", "2"), {Part: PartQuery, Path: "id", Kind: Changed}}
	kept, n := Ignore(ds, PartBody, p)
	if n != 1 || len(kept) != 2 || kept[0].Path != "a" || kept[1].Part != PartQuery {
		t.Errorf("%d %+v", n, kept)
	}
}

func TestHiddenValues(t *testing.T) {
	hide := Options{HideValues: true}
	long := strings.Repeat("secret prompt ", 50)
	a, b := `{"p":"`+long+`A","n":1,"o":{"k":"secret"}}`, `{"p":"`+long+`B","n":"1"}`
	ds := hide.Bodies([]byte(a), []byte(b))
	plain := Bodies([]byte(a), []byte(b))
	if len(ds) != 3 || len(plain) != 3 {
		t.Fatalf("%+v", ds)
	}
	for i, d := range ds {
		if d.Path != plain[i].Path || d.Kind != plain[i].Kind {
			t.Errorf("path or kind lost: %+v", d)
		}
		if strings.Contains(d.Old+d.New, "secret") || strings.Contains(d.Old+d.New, "prompt") {
			t.Errorf("value shown: %+v", d)
		}
	}
	p := ds[2]
	if p.Path != "p" || !strings.HasPrefix(p.Old, "[701 characters, sha256 ") || p.Old == p.New {
		t.Errorf("length and hash should tell values apart: %+v", p)
	}
	if again := hide.Bodies([]byte(a), []byte(b)); again[2] != p {
		t.Error("hashes are not stable")
	}
	// Sizes say nothing about the content and stay.
	if d := hide.Bodies([]byte("x"), []byte("yy"))[0]; d.Old != "1 byte" || d.New != "2 bytes" {
		t.Errorf("%+v", d)
	}
}

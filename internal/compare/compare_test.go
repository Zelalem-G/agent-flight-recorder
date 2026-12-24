package compare

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/diff"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

type ex struct {
	seq       int
	req, resp string
	ms        int
	truncated bool
}

func compareSessions(t *testing.T, a, b []ex) *Report { return compareWith(t, a, b, Options{}) }

func compareWith(t *testing.T, a, b []ex, opts Options) *Report {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "afr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	add := func(name string, exs []ex) *store.Session {
		s, err := st.CreateSession(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range exs {
			x := &store.Interaction{Seq: e.seq, Method: "POST", Path: "/p", RequestBody: []byte(e.req), ResponseBody: []byte(e.resp),
				Fingerprint: match.Fingerprint("POST", "/p", "", []byte(e.req)), Status: 200, Complete: true,
				RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}, StartedAt: time.Now(),
				Duration: time.Duration(e.ms) * time.Millisecond, TTFBMs: -1}
			if e.truncated {
				x.Fingerprint, x.Complete, x.IncompleteReason = "", false, "truncated"
			}
			if err := (&store.SessionRecorder{Store: st, SessionID: s.ID}).Record(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	r, err := Sessions(ctx, st, add("a", a), add("b", b), opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestIdenticalSessions(t *testing.T) {
	// Latency always varies, so it never makes sessions different.
	r := compareSessions(t, []ex{{seq: 1, req: `{"q":1}`, resp: `{"r":1}`, ms: 5}}, []ex{{seq: 1, req: `{ "q": 1 }`, resp: `{"r":1}`, ms: 9}})
	if !r.Identical || r.StoppedEarly != nil || r.Requests.Count != 0 || r.Responses.Count != 0 {
		t.Errorf("%+v", r)
	}
	if r.Deltas.LatencyMs != 4 || r.Deltas.Requests != 0 || r.Deltas.Tokens != nil {
		t.Errorf("deltas %+v", r.Deltas)
	}
}

func TestShorterSession(t *testing.T) {
	r := compareSessions(t, []ex{{seq: 1, req: "x"}, {seq: 2, req: "y"}, {seq: 3, req: "z"}}, []ex{{seq: 1, req: "x"}})
	if r.Identical || r.StoppedEarly == nil || *r.StoppedEarly != (Stop{Session: "b", AfterSeq: 1, OtherLastSeq: 3}) || r.Deltas.Requests != -2 {
		t.Errorf("%+v %+v", r, r.StoppedEarly)
	}
	if r.Positions != 1 || len(r.MissingInB) != 0 {
		t.Errorf("%+v", r)
	}
	if r := compareSessions(t, nil, []ex{{seq: 1, req: "x"}}); r.Identical || r.StoppedEarly.AfterSeq != 0 || r.StoppedEarly.Session != "a" {
		t.Errorf("empty session: %+v", r.StoppedEarly)
	}
}

// A recording that could not be saved leaves a hole in seq; the rest must
// still be compared position by position.
func TestGapIsReportedNotShifted(t *testing.T) {
	r := compareSessions(t, []ex{{seq: 1, req: "x"}, {seq: 2, req: "y"}, {seq: 3, req: "z"}}, []ex{{seq: 1, req: "x"}, {seq: 3, req: "z"}})
	if r.Identical || !reflect.DeepEqual(r.MissingInB, []int{2}) || r.Requests.Count != 0 || r.StoppedEarly != nil {
		t.Errorf("%+v", r)
	}
}

func TestFirstRequestDifference(t *testing.T) {
	r := compareSessions(t,
		[]ex{{seq: 1, req: `{"q":1}`}, {seq: 2, req: `{"q":1,"m":[1]}`}, {seq: 3, req: `{"q":1}`}},
		[]ex{{seq: 1, req: `{"q":1}`}, {seq: 2, req: `{"q":2,"m":[1,2]}`}, {seq: 3, req: `{"q":3}`}})
	if r.Identical || r.Requests.Count != 2 || r.Requests.First == nil || r.Requests.First.Seq != 2 {
		t.Fatalf("%+v", r.Requests)
	}
	want := []diff.Difference{
		{Part: diff.PartBody, Path: "m[1]", Kind: diff.ArrayLonger, New: "2"},
		{Part: diff.PartBody, Path: "q", Kind: diff.Changed, Old: "1", New: "2"},
	}
	if !reflect.DeepEqual(r.Requests.First.Differences, want) {
		t.Errorf("%+v", r.Requests.First.Differences)
	}
}

// Same prompt, different answer: only where the requests match, and only the
// first three are shown in full.
func TestResponseDifferences(t *testing.T) {
	var a, b []ex
	for i := 1; i <= 5; i++ {
		a = append(a, ex{seq: i, req: "same", resp: `{"r":1}`})
		b = append(b, ex{seq: i, req: "same", resp: `{"r":2}`})
	}
	b[0].req = "other"
	r := compareSessions(t, a, b)
	if r.Requests.Count != 1 || r.Responses.Count != 4 || len(r.Responses.First) != 3 || r.Responses.First[0].Seq != 2 {
		t.Fatalf("%+v", r.Responses)
	}
	if d := r.Responses.First[0].Differences; len(d) != 1 || d[0].Path != "r" {
		t.Errorf("%+v", d)
	}
}

func TestTruncatedRequestNeverMatches(t *testing.T) {
	e := []ex{{seq: 1, req: "same start", truncated: true}}
	r := compareSessions(t, e, e)
	if r.Identical || r.Requests.Count != 1 || r.Requests.First.Note == "" {
		t.Errorf("%+v", r.Requests)
	}
}

func TestTokensOnlyWhereKnownOnBothSides(t *testing.T) {
	u := func(in, out string) string {
		return `{"usage":{"input_tokens":` + in + `,"output_tokens":` + out + `}}`
	}
	r := compareSessions(t,
		[]ex{{seq: 1, req: "x", resp: u("1", "2")}, {seq: 2, req: "y", resp: u("100", "100")}},
		[]ex{{seq: 1, req: "x", resp: u("4", "2")}, {seq: 2, req: "y", resp: `{}`}})
	want := &TokenDeltas{Positions: 1, Input: Delta{1, 4, 3}, Output: Delta{2, 2, 0}, Total: Delta{3, 6, 3}}
	if !reflect.DeepEqual(r.Deltas.Tokens, want) {
		t.Errorf("%+v", r.Deltas.Tokens)
	}
}

func TestIgnoredFieldsAreCounted(t *testing.T) {
	paths := func(s ...string) match.Paths {
		p, err := match.ParsePaths(s)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := []ex{{seq: 1, req: `{"rid":1,"q":1}`, resp: `{"id":1,"r":1}`}, {seq: 2, req: `{"q":2}`, resp: `{"id":2,"r":1}`}}
	b := []ex{{seq: 1, req: `{"rid":2,"q":1}`, resp: `{"id":3,"r":1}`}, {seq: 2, req: `{"q":2}`, resp: `{"id":4,"r":2}`}}
	r := compareWith(t, a, b, Options{IgnoreRequest: paths("rid"), IgnoreResponse: paths("id")})
	if r.Requests.Count != 0 || r.Responses.Count != 1 || r.Responses.First[0].Seq != 2 || r.Ignored != (Ignored{Requests: 1, Responses: 2}) || r.Identical {
		t.Errorf("%+v", r)
	}
	if d := r.Responses.First[0].Differences; len(d) != 1 || d[0].Path != "r" {
		t.Errorf("%+v", d)
	}
	r = compareWith(t, a[:1], b[:1], Options{IgnoreRequest: paths("rid"), IgnoreResponse: paths("id")})
	if !r.Identical || r.Ignored.Responses != 1 {
		t.Errorf("only ignored fields differ, so the sessions match: %+v", r)
	}
	if r := compareWith(t, a[:1], b[:1], Options{}); r.Identical || r.Requests.Count != 1 || r.Ignored != (Ignored{}) {
		t.Errorf("without lists everything counts: %+v", r)
	}
}

// The defaults cover what was seen to differ between identical live calls,
// and not the token counts or the answer.
func TestDefaultIgnoredResponsePaths(t *testing.T) {
	p, err := match.ParsePaths(DefaultIgnoreResponsePaths)
	if err != nil {
		t.Fatal(err)
	}
	for _, yes := range []string{"id", "created", "system_fingerprint", "usage.queue_time", "usage.total_time", "x_groq.id", "x_groq.seed",
		"choices[0].message.tool_calls[1].id", "generationtime_ms"} {
		if !p.Match(yes) {
			t.Errorf("%s should be ignored", yes)
		}
	}
	for _, no := range []string{"usage.total_tokens", "usage.prompt_tokens", "usage.completion_tokens", "usage", "model", "x_groq.usage",
		"choices[0].message.content", "choices[0].message.tool_calls[0].function.arguments", "choices[0].finish_reason", "results[0].id"} {
		if p.Match(no) {
			t.Errorf("%s must not be ignored", no)
		}
	}
}

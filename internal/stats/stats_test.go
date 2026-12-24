package stats

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

func ix(ms int, mod func(*store.Interaction)) *store.Interaction {
	x := &store.Interaction{Status: 200, Complete: true, Duration: time.Duration(ms) * time.Millisecond, TTFBMs: -1}
	if mod != nil {
		mod(x)
	}
	return x
}

func collect(ixs ...*store.Interaction) Report {
	var c Collector
	for _, x := range ixs {
		c.Add(x)
	}
	return c.Report()
}

func TestCounts(t *testing.T) {
	status := func(n int) func(*store.Interaction) { return func(x *store.Interaction) { x.Status = n } }
	broken := func(reason string) func(*store.Interaction) {
		return func(x *store.Interaction) { x.Complete, x.IncompleteReason = false, reason }
	}
	r := collect(
		ix(1, status(200)), ix(1, status(204)), ix(1, status(302)), ix(1, status(404)), ix(1, status(500)), ix(1, status(101)),
		ix(1, broken("truncated")), ix(1, broken("client_disconnected,truncated")), ix(1, broken("panic: a, b c,truncated")),
		ix(1, func(x *store.Interaction) {
			x.Streamed, x.RequestBody, x.ResponseBody = true, []byte("12345"), []byte("123")
		}),
	)
	if r.Requests != 10 || r.Streamed != 1 || r.NonStreamed != 9 || r.RequestBytes != 5 || r.ResponseBytes != 3 {
		t.Errorf("%+v", r)
	}
	if want := (StatusCounts{S2xx: 6, S3xx: 1, S4xx: 1, S5xx: 1, Other: 1}); r.Status != want {
		t.Errorf("status %+v, want %+v", r.Status, want)
	}
	want := map[string]int{"truncated": 3, "client_disconnected": 1, "panic": 1}
	if r.Incomplete.Total != 3 || !reflect.DeepEqual(r.Incomplete.ByReason, want) {
		t.Errorf("incomplete %+v", r.Incomplete)
	}
}

func TestNearestRankPercentiles(t *testing.T) {
	var ixs []*store.Interaction
	for i := 100; i >= 1; i-- {
		ixs = append(ixs, ix(i, nil))
	}
	check := func(d Distribution, n int, p50, p95, max int64) {
		t.Helper()
		if d.Count != n || d.P50 == nil || *d.P50 != p50 || *d.P95 != p95 || *d.Max != max || d.Values != nil {
			b, _ := json.Marshal(d)
			t.Errorf("got %s, want n=%d p50=%d p95=%d max=%d", b, n, p50, p95, max)
		}
	}
	check(collect(ixs...).Latency, 100, 50, 95, 100)
	// 5 values: ranks ceil(2.5)=3 and ceil(4.75)=5.
	check(collect(ix(50, nil), ix(10, nil), ix(40, nil), ix(20, nil), ix(30, nil)).Latency, 5, 30, 50, 50)
}

func TestFewerThanFiveGivesRawValues(t *testing.T) {
	d := collect(ix(9, nil), ix(3, nil), ix(7, nil), ix(3, nil)).Latency
	if d.P50 != nil || d.P95 != nil || d.Max != nil || !reflect.DeepEqual(d.Values, []int64{3, 3, 7, 9}) {
		t.Errorf("%+v", d)
	}
	if d := collect().Latency; d.Count != 0 || d.Values == nil {
		t.Errorf("no interactions: %+v", d)
	}
}

func TestTTFBCountsStreamedOnly(t *testing.T) {
	r := collect(
		ix(1, func(x *store.Interaction) { x.TTFBMs = 5 }), // not streamed
		ix(1, func(x *store.Interaction) { x.Streamed, x.TTFBMs = true, 8 }),
		ix(1, func(x *store.Interaction) { x.Streamed, x.TTFBMs = true, -1 }), // before v3: not measured
	)
	if !reflect.DeepEqual(r.TTFB.Values, []int64{8}) {
		t.Errorf("%+v", r.TTFB)
	}
}

// The mock produces both provider shapes, streamed and not.
func TestTokensFromMockResponses(t *testing.T) {
	srv := httptest.NewServer(mock.New(mock.Options{}))
	defer srv.Close()
	get := func(path string, stream bool) *store.Interaction {
		body := fmt.Sprintf(`{"model":"m","max_tokens":9,"stream":%t,"messages":[{"role":"user","content":"one two"}]}`, stream)
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return ix(1, func(x *store.Interaction) { x.Streamed, x.ResponseBody = stream, b })
	}
	want := Usage{Input: 2, Output: 8, Total: 10} // "This is a mock response to: one two"
	for _, c := range []struct {
		path   string
		stream bool
		known  bool
	}{
		{"/v1/chat/completions", false, true}, {"/v1/messages", false, true}, {"/v1/messages", true, true},
		{"/v1/chat/completions", true, false}, // no stream_options.include_usage
	} {
		u, ok := UsageOf(get(c.path, c.stream))
		if ok != c.known || (ok && u != want) {
			t.Errorf("%s stream=%t: %+v %t", c.path, c.stream, u, ok)
		}
	}
	tok := collect(get("/v1/chat/completions", false), get("/v1/messages", true), get("/v1/chat/completions", true)).Tokens
	if tok.Known != 2 || tok.Unknown != 1 || *tok.Input != 4 || *tok.Output != 16 || *tok.Total != 20 {
		t.Errorf("%+v", tok)
	}
	if tok := collect(get("/v1/chat/completions", true)).Tokens; tok.Unknown != 1 || tok.Input != nil || tok.Total != nil {
		t.Errorf("all unknown must not be zero: %+v", tok)
	}
}

func TestUsageShapes(t *testing.T) {
	sse := func(events ...string) string { return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n" }
	cases := []struct {
		name, body string
		streamed   bool
		want       Usage
		ok         bool
	}{
		{"OpenAI total is read, not summed", `{"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":9}}`, false, Usage{1, 2, 9}, true},
		{"zero is a reported value", `{"usage":{"input_tokens":0,"output_tokens":0}}`, false, Usage{0, 0, 0}, true},
		{"null usage", `{"usage":null}`, false, Usage{}, false},
		{"half a usage", `{"usage":{"prompt_tokens":5}}`, false, Usage{}, false},
		{"wrong type", `{"usage":{"prompt_tokens":"5","completion_tokens":1}}`, false, Usage{}, false},
		{"negative", `{"usage":{"prompt_tokens":-5,"completion_tokens":1}}`, false, Usage{}, false},
		{"not JSON", `<html>`, false, Usage{}, false},
		{"empty", ``, false, Usage{}, false},
		{"OpenAI stream with include_usage", sse(`{"choices":[{}],"usage":null}`, `{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`, `[DONE]`), true, Usage{3, 4, 7}, true},
		{"Anthropic stream, last message_delta wins", sse(`{"type":"message_start","message":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
			`{"type":"message_delta","usage":{"output_tokens":4}}`, `{"type":"message_delta","usage":{"output_tokens":6}}`), true, Usage{3, 6, 9}, true},
		// message_start carries a placeholder output count, not the result.
		{"Anthropic stream cut before message_delta", sse(`{"type":"message_start","message":{"usage":{"input_tokens":3,"output_tokens":1}}}`), true, Usage{}, false},
		{"CRLF and no space after data:", "data:{\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\r\n\r\n", true, Usage{3, 4, 7}, true},
	}
	for _, c := range cases {
		got, ok := UsageOf(&store.Interaction{Streamed: c.streamed, ResponseBody: []byte(c.body)})
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %+v %t, want %+v %t", c.name, got, ok, c.want, c.ok)
		}
	}
}

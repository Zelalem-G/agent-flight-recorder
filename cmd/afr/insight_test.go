package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func chatBody(prompt string) string {
	return `{"model":"mock-gpt","messages":[{"role":"user","content":"` + prompt + `"}]}`
}

func contains(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, got)
		}
	}
}

// keys lists the object keys of a JSON document as sorted dotted paths, to
// pin the --json contract. Array items share the path "x[]".
func keys(t *testing.T, doc string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, doc)
	}
	seen := map[string]bool{}
	var walk func(p string, v any)
	walk = func(p string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				q := strings.TrimPrefix(p+"."+k, ".")
				seen[q] = true
				walk(q, x)
			}
		case []any:
			for _, x := range v {
				walk(p+"[]", x)
			}
		}
	}
	walk("", v)
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// recordTwo records sessions "one" and "two" against the mock.
func recordTwo(t *testing.T, one, two []call) (cfgPath, dbPath string) {
	t.Helper()
	up, _ := countingUpstream(t)
	dir := t.TempDir()
	cfgPath, dbPath = writeConfig(t, dir, up.URL), filepath.Join(dir, "afr.db")
	recordSession(t, cfgPath, dbPath, "one", one)
	if two != nil {
		recordSession(t, cfgPath, dbPath, "two", two)
	}
	return cfgPath, dbPath
}

const chat = "/up/v1/chat/completions"

// The centrepiece, end to end: record against the mock, change one word of
// the prompt, replay, and be told which field changed, in all three places.
func TestDivergenceReportEndToEnd(t *testing.T) {
	cfgPath, dbPath := recordTwo(t, []call{{"POST", chat, chatBody("weather in Paris"), false}}, nil)
	for _, asJSON := range []bool{false, true} {
		args := []string{"-config", cfgPath, "-db", dbPath, "-session", "one"}
		if asJSON {
			args = append(args, "--json")
		}
		addr, stop := runReplay(t, args...)
		waitHealthy(t, addr)
		got := send(t, addr, call{"POST", chat, chatBody("weather in Tokyo"), false})
		if got.status != 404 || got.header.Get("X-AFR-Replay") != "miss" {
			t.Errorf("got %d %s", got.status, got.body)
		}
		contains(t, "404 body", string(got.body), "afr_replay_miss", "messages[0].content", "weather in Paris", "weather in Tokyo")
		code, stdout, stderr := stop()
		if code != 1 {
			t.Errorf("exit code %d, want 1", code)
		}
		contains(t, "log", stderr, "messages[0].content", "weather in Paris", "weather in Tokyo")
		if !asJSON {
			contains(t, "summary", stdout, "POST "+chat+": messages[0].content changed (compared with seq 1)")
			continue
		}
		const want = "distinct_misses distinct_misses[].count distinct_misses[].divergence distinct_misses[].divergence.candidates" +
			" distinct_misses[].divergence.compared distinct_misses[].divergence.difference_count distinct_misses[].divergence.differences" +
			" distinct_misses[].divergence.differences[].kind distinct_misses[].divergence.differences[].new distinct_misses[].divergence.differences[].old" +
			" distinct_misses[].divergence.differences[].part distinct_misses[].divergence.differences[].path distinct_misses[].divergence.nearest_seq" +
			" distinct_misses[].divergence.reason distinct_misses[].method distinct_misses[].path" +
			" hits misses recordings requests session session.id session.name unused"
		if k := keys(t, stdout); k != want {
			t.Errorf("JSON shape changed:\n%s\nwant\n%s", k, want)
		}
	}
}

func TestStatsCommand(t *testing.T) {
	calls := []call{
		{"POST", chat, chatBody("one two"), false},
		{"POST", chat, `{"model":"mock-error","messages":[{"role":"user","content":"x"}]}`, false},
		{"POST", chat, `{"model":"m","stream":true,"messages":[{"role":"user","content":"x"}]}`, false},
	}
	_, db := recordTwo(t, calls, nil)

	out, stderr, code := runCLI(t, "stats", "one", "-db", db)
	if code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	contains(t, "stats", out, "requests", "2xx 2, 4xx 0, 5xx 1", "fewer than 5", "1 streamed, 2 not streamed",
		"2 in, 8 out, 10 total", "unknown for 2 of 3")
	if strings.Contains(out, "p95") || strings.Contains(out, "cost") {
		t.Errorf("p95 of 3 values, or a cost nobody asked for:\n%s", out)
	}

	out, _, code = runCLI(t, "stats", "--json", "-db", db, "--price-per-1m-input", "500000", "--price-per-1m-output", "1000000", "1")
	if code != 0 {
		t.Fatalf("json: code %d", code)
	}
	const want = "estimated_cost estimated_cost.amount estimated_cost.based_on estimated_cost.price_per_1m_input estimated_cost.price_per_1m_output" +
		" incomplete incomplete.by_reason incomplete.total latency_ms latency_ms.count latency_ms.max latency_ms.p50 latency_ms.p95 latency_ms.values" +
		" non_streamed record_failures request_bytes requests response_bytes session session.id session.name" +
		" status status.2xx status.3xx status.4xx status.5xx status.other streamed" +
		" tokens tokens.input tokens.known tokens.output tokens.total tokens.unknown ttfb_ms ttfb_ms.count ttfb_ms.max ttfb_ms.p50 ttfb_ms.p95 ttfb_ms.values"
	if k := keys(t, out); k != want {
		t.Errorf("JSON shape changed:\n%s\nwant\n%s", k, want)
	}
	contains(t, "cost", out, `"amount": 9`, "prices you supplied") // 2 x 0.5 + 8 x 1
	out, _, _ = runCLI(t, "stats", "1", "-db", db, "--price-per-1m-input", "0", "--price-per-1m-output", "1000000")
	contains(t, "cost", out, "estimated cost", "8", "prices you supplied", "leaves out 2 requests")

	for _, bad := range [][]string{
		{"stats", "-db", db}, {"stats", "one", "two", "-db", db}, {"stats", "nope", "-db", db},
		{"stats", "one", "-db", db, "--price-per-1m-input", "3"},
		{"stats", "one", "-db", db, "--price-per-1m-input", "-3", "--price-per-1m-output", "1"},
		{"stats", "one", "-db", db, "--price-per-1m-input", "NaN", "--price-per-1m-output", "1"},
	} {
		if out, stderr, code := runCLI(t, bad...); code == 0 || stderr == "" || out != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q", bad, code, out, stderr)
		}
	}
}

func TestDiffCommand(t *testing.T) {
	same := call{"POST", chat, chatBody("hello"), false}
	_, db := recordTwo(t,
		[]call{same, {"POST", chat, chatBody("weather in Paris"), false}, same},
		[]call{same, {"POST", chat, chatBody("weather in Tokyo"), false}})

	out, stderr, code := runCLI(t, "diff", "one", "one", "-db", db)
	if code != 0 {
		t.Errorf("identical: code %d\n%s%s", code, out, stderr)
	}
	contains(t, "identical", out, "identical")

	out, _, code = runCLI(t, "diff", "one", "2", "-db", db)
	if code != 1 {
		t.Errorf("different: code %d", code)
	}
	contains(t, "diff", out, "B stopped after seq 2", "seq 2", `messages[0].content changed: A "weather in Paris", B "weather in Tokyo"`, "-1")

	out, _, code = runCLI(t, "diff", "one", "two", "--json", "-db", db)
	if code != 1 {
		t.Errorf("json: code %d", code)
	}
	const want = "a a.id a.last_seq a.latency_ms a.name a.requests b b.id b.last_seq b.latency_ms b.name b.requests" +
		" deltas deltas.latency_ms deltas.requests deltas.tokens deltas.tokens.input deltas.tokens.input.a deltas.tokens.input.b deltas.tokens.input.delta" +
		" deltas.tokens.output deltas.tokens.output.a deltas.tokens.output.b deltas.tokens.output.delta deltas.tokens.positions" +
		" deltas.tokens.total deltas.tokens.total.a deltas.tokens.total.b deltas.tokens.total.delta identical ignored_differences ignored_differences.requests ignored_differences.responses missing_in_a missing_in_b positions" +
		" request_differences request_differences.count request_differences.first request_differences.first.differences" +
		" request_differences.first.differences[].kind request_differences.first.differences[].new request_differences.first.differences[].old" +
		" request_differences.first.differences[].part request_differences.first.differences[].path request_differences.first.seq" +
		" response_differences response_differences.count response_differences.first" +
		" stopped_early stopped_early.after_seq stopped_early.other_last_seq stopped_early.session"
	if k := keys(t, out); k != want {
		t.Errorf("JSON shape changed:\n%s\nwant\n%s", k, want)
	}
}

// 2 means the command broke, so CI can tell it from "they differ" (1).
func TestDiffErrorsExit2(t *testing.T) {
	_, db := recordTwo(t, []call{{"GET", "/up/v1/models", "", false}}, []call{})
	recordAgain := seedDB(t)
	for _, args := range [][]string{
		{"diff"}, {"diff", "one", "-db", db}, {"diff", "one", "two", "one", "-db", db}, {"diff", "one", "nope", "-db", db},
		{"diff", "one", "two", "-db", db + ".missing"}, {"diff", "-no-such-flag"}, {"diff", "demo", "9", "-db", recordAgain},
	} {
		if out, stderr, code := runCLI(t, args...); code != 2 || stderr == "" || out != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out, stderr)
		}
	}
	if _, _, code := runCLI(t, "diff", "-h"); code != 0 {
		t.Errorf("diff -h: code %d", code)
	}
}

// Built-in volatile fields are ignored but counted; -no-ignore shows them.
func TestDiffIgnoresVolatileFields(t *testing.T) {
	n := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprintf(w, `{"id":"resp-%d","created":%d,"usage":{"total_time":%d},"answer":"same"}`, n, n, n)
	}))
	defer up.Close()
	dir := t.TempDir()
	cfgPath, db := writeConfig(t, dir, up.URL), filepath.Join(dir, "afr.db")
	body := func(rid string) []call { return []call{{"POST", "/up/x", `{"rid":"` + rid + `","q":1}`, false}} }
	recordSession(t, cfgPath, db, "one", body("a"))
	recordSession(t, cfgPath, db, "two", body("b"))

	out, _, code := runCLI(t, "diff", "one", "two", "-db", db, "-config", cfgPath)
	contains(t, "request difference", out, "rid changed")
	if code != 1 {
		t.Errorf("code %d", code)
	}

	raw, _ := os.ReadFile(cfgPath)
	cfg2 := filepath.Join(dir, "ignore.yaml")
	if err := os.WriteFile(cfg2, append(raw, "match:\n  ignore_request_paths: [rid]\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code := runCLI(t, "diff", "one", "two", "-db", db, "-config", cfg2)
	if code != 0 {
		t.Errorf("only ignored fields differ: code %d\n%s%s", code, out, stderr)
	}
	contains(t, "ignored", out, "3 volatile fields ignored in responses", "1 in requests", "-no-ignore")

	out, _, code = runCLI(t, "diff", "one", "two", "-db", db, "-config", cfg2, "--no-ignore")
	if code != 1 || strings.Contains(out, "ignored") {
		t.Errorf("--no-ignore: code %d\n%s", code, out)
	}
	contains(t, "no-ignore", out, "rid changed")

	if _, stderr, code := runCLI(t, "diff", "one", "two", "-db", db, "-config", cfgPath+".missing"); code != 2 || stderr == "" {
		t.Errorf("a config that was asked for but is missing: code %d %s", code, stderr)
	}
}

func TestReplayIgnorePathsAndHideValuesFlags(t *testing.T) {
	cfgPath, db := recordTwo(t, []call{{"POST", chat, `{"rid":"r1","model":"m","messages":[{"role":"user","content":"PRIVATE one"}]}`, false}}, nil)
	raw, _ := os.ReadFile(cfgPath)
	if err := os.WriteFile(cfgPath, append(raw, "match:\n  ignore_request_paths: [rid]\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"-json=false", "-json=true"} {
		addr, stop := runReplay(t, "-config", cfgPath, "-db", db, "-session", "one", "-hide-values", format)
		waitHealthy(t, addr)
		hit := send(t, addr, call{"POST", chat, `{"rid":"r2","model":"m","messages":[{"role":"user","content":"PRIVATE one"}]}`, false})
		if hit.header.Get("X-AFR-Replay") != "hit" {
			t.Errorf("want a hit, got %s", hit.body)
		}
		miss := send(t, addr, call{"POST", chat, `{"rid":"r2","model":"m","messages":[{"role":"user","content":"PRIVATE two"}]}`, false})
		_, stdout, stderr := stop()
		if all := string(miss.body) + stdout + stderr; strings.Contains(all, "PRIVATE") {
			t.Errorf("a value was shown:\n%s", all)
		}
		contains(t, "404 body", string(miss.body), "messages[0].content", "[11 characters, sha256 ")
		contains(t, "stdout", stdout, "messages[0].content")
	}
}

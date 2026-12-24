package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// countingUpstream wraps the mock LLM and counts every request it receives.
func countingUpstream(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	m := mock.New(mock.Options{ChunkDelay: time.Millisecond})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		m.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

type call struct {
	method, path, body string
	auth               bool
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func send(t *testing.T, addr string, c call) reply {
	t.Helper()
	req, err := http.NewRequest(c.method, "http://"+addr+c.path, strings.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	if c.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.auth {
		req.Header.Set("Authorization", "Bearer sk-test-not-a-real-key")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, b}
}

// waitHealthy polls the health endpoint until the server answers.
func waitHealthy(t *testing.T, addr string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + addr + "/_afr/health")
		if err != nil {
			continue
		}
		var h map[string]any
		json.NewDecoder(resp.Body).Decode(&h)
		resp.Body.Close()
		return h
	}
	t.Fatalf("%s never came up", addr)
	return nil
}

// runReplay starts `afr replay` through run() and returns a function that
// stops it (like Ctrl+C) and reports its exit code and output.
func runReplay(t *testing.T, args ...string) (addr string, stop func() (code int, stdout, stderr string)) {
	t.Helper()
	cancel := withStop(t)
	addr = freeAddr(t)
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(append([]string{"replay", "-listen", addr}, args...), &out, &errb)
	}()
	stopped := false
	var code int
	return addr, func() (int, string, string) {
		if !stopped {
			stopped = true
			cancel()
			select {
			case code = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("replay did not shut down")
			}
		}
		return code, out.String(), errb.String()
	}
}

func recordSession(t *testing.T, cfgPath, dbPath, name string, calls []call) []reply {
	t.Helper()
	cancel := withStop(t)
	addr := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- cmdRecord([]string{"-config", cfgPath, "-db", dbPath, "-listen", addr, "-session", name}, quiet())
	}()
	waitHealthy(t, addr)
	var got []reply
	for _, c := range calls {
		got = append(got, send(t, addr, c))
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("record: %v", err)
	}
	return got
}

func unsetAPIKeys(t *testing.T) {
	t.Helper()
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
		t.Setenv(k, "") // restores the original value after the test
		os.Unsetenv(k)
	}
}

// Items 1, 2, 4, 6: record against the mock with `afr record`, then replay
// the session with `afr replay`. Every response is byte-identical, the
// upstream is contacted 0 times during replay, no API key is needed, the
// database file is unchanged, and the exit code is 0.
func TestRecordThenReplayEndToEnd(t *testing.T) {
	up, upstreamCalls := countingUpstream(t)
	dir := t.TempDir()
	cfgPath := writeConfig(t, dir, up.URL)
	dbPath := filepath.Join(dir, "afr.db")

	chat := `{"model":"mock-gpt","messages":[{"role":"user","content":"hello"}]}`
	calls := []call{
		{"POST", "/up/v1/chat/completions", chat, true},
		{"POST", "/up/v1/chat/completions", `{"model":"mock-gpt","stream":true,"messages":[{"role":"user","content":"stream please"}]}`, true},
		{"POST", "/up/v1/messages", `{"model":"mock-claude","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`, true},
		{"POST", "/up/v1/chat/completions", `{"model":"mock-error","messages":[{"role":"user","content":"x"}]}`, true},
		{"GET", "/up/v1/models", "", true},
		{"POST", "/up/v1/chat/completions", chat, true}, // a repeat of the first request
	}
	recorded := recordSession(t, cfgPath, dbPath, "e2e", calls)
	if recorded[3].status != 500 {
		t.Fatalf("mock-error should record a 500, got %d", recorded[3].status)
	}
	afterRecording := upstreamCalls.Load()
	if afterRecording != int64(len(calls)) {
		t.Fatalf("upstream saw %d requests while recording, want %d", afterRecording, len(calls))
	}
	dbBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	unsetAPIKeys(t)
	addr, stop := runReplay(t, "-config", cfgPath, "-db", dbPath, "-session", "e2e")
	health := waitHealthy(t, addr)
	if health["mode"] != "replay" || health["session"] != float64(1) || health["interactions"] != float64(len(calls)) {
		t.Errorf("health = %v", health)
	}
	for i, c := range calls {
		c.auth = false // no API key during replay
		got := send(t, addr, c)
		if got.header.Get("X-AFR-Replay") != "hit" {
			t.Errorf("call %d: X-AFR-Replay = %q (%d %s)", i, got.header.Get("X-AFR-Replay"), got.status, got.body)
		}
		if got.status != recorded[i].status || !bytes.Equal(got.body, recorded[i].body) {
			t.Errorf("call %d: replayed %d %q\nrecorded %d %q", i, got.status, got.body, recorded[i].status, recorded[i].body)
		}
		if ct := got.header.Get("Content-Type"); ct != recorded[i].header.Get("Content-Type") {
			t.Errorf("call %d: Content-Type %q, recorded %q", i, ct, recorded[i].header.Get("Content-Type"))
		}
	}
	code, stdout, stderr := stop()

	if code != 0 {
		t.Errorf("exit code %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if n := upstreamCalls.Load() - afterRecording; n != 0 {
		t.Errorf("replay contacted the upstream %d time(s)", n)
	}
	for _, want := range []string{"requests served: 6", "hits:            6", "misses:          0", "unused:          0 of 6"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "upstreams in the config are ignored") {
		t.Errorf("no startup notice about ignored upstreams:\n%s", stderr)
	}
	if strings.Count(stderr, "upstreams in the config are ignored") != 1 {
		t.Errorf("the ignored-upstreams notice should be logged once:\n%s", stderr)
	}
	dbAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dbBefore, dbAfter) {
		t.Error("replay changed the database file")
	}
}

// Item 6: one miss makes the exit code non-zero, so CI fails on a drift.
func TestReplayExitsNonZeroOnMiss(t *testing.T) {
	up, upstreamCalls := countingUpstream(t)
	dir := t.TempDir()
	cfgPath := writeConfig(t, dir, up.URL)
	dbPath := filepath.Join(dir, "afr.db")
	recordSession(t, cfgPath, dbPath, "drift", []call{{"GET", "/up/v1/models", "", false}})
	before := upstreamCalls.Load()

	addr, stop := runReplay(t, "-config", cfgPath, "-db", dbPath, "-session", "1")
	waitHealthy(t, addr)
	if got := send(t, addr, call{"GET", "/up/v1/models", "", false}); got.header.Get("X-AFR-Replay") != "hit" {
		t.Errorf("expected a hit, got %d %s", got.status, got.body)
	}
	got := send(t, addr, call{"POST", "/up/v1/chat/completions", `{"model":"mock-gpt","messages":[]}`, false})
	if got.status != 404 || got.header.Get("X-AFR-Replay") != "miss" {
		t.Errorf("expected a miss, got %d %s", got.status, got.body)
	}
	code, stdout, stderr := stop()
	if code == 0 {
		t.Errorf("exit code 0 after a miss\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stdout, "misses:          1") || !strings.Contains(stderr, "1 request(s) had no recording") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if n := upstreamCalls.Load() - before; n != 0 {
		t.Errorf("replay contacted the upstream %d time(s), even on a miss", n)
	}
}

// Item 1: -session accepts an ID or a name; bad references fail clearly
// before anything listens.
func TestReplaySessionSelection(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "afr.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	add := func(name string, complete bool) int64 {
		s, _ := st.CreateSession(ctx, name)
		ix := &store.Interaction{Seq: 1, Route: "up", Method: "GET", Path: "/up/x", UpstreamURL: "http://u/x",
			RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}, Status: 200,
			Fingerprint: "fp", Complete: complete, StartedAt: time.Now()}
		if !complete {
			ix.IncompleteReason = "truncated"
		}
		if err := (&store.SessionRecorder{Store: st, SessionID: s.ID}).Record(ctx, ix); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	add("demo", true)         // 1
	add("demo", true)         // 2
	add("solo", true)         // 3
	add("broken", false)      // 4: nothing replayable
	st.CreateSession(ctx, "") // 5: no interactions at all
	add("1", true)            // 6: a name that is also another session's ID
	st.Close()
	cfgPath := writeConfig(t, dir, "http://127.0.0.1:1")

	cases := []struct {
		ref  string
		want []string
	}{
		{"nope", []string{`no session named "nope"`}},
		{"demo", []string{`"demo" matches 2 sessions`, "1", "2", "a session ID"}},
		{"99", []string{"session 99", "not found"}},
		{"broken", []string{"session 4", "no replayable interactions", "incomplete"}},
		{"5", []string{"session 5", "no replayable interactions"}},
		{"", []string{"-session is required"}},
		{"1", []string{"ambiguous", "session ID 1", "session 6"}},
	}
	for _, c := range cases {
		err := cmdReplay([]string{"-config", cfgPath, "-db", dbPath, "-session", c.ref, "-listen", freeAddr(t)}, io.Discard, quiet())
		if err == nil {
			t.Errorf("-session %q: expected an error", c.ref)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("-session %q: error %q lacks %q", c.ref, err, w)
			}
		}
	}

	// A missing database is an error and is not created.
	missing := filepath.Join(dir, "missing.db")
	if err := cmdReplay([]string{"-config", cfgPath, "-db", missing, "-session", "1"}, io.Discard, quiet()); err == nil {
		t.Error("missing database: expected an error")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("replay created the missing database")
	}

	// By name and by ID, the same session is served.
	for _, ref := range []string{"solo", "3"} {
		addr, stop := runReplay(t, "-config", cfgPath, "-db", dbPath, "-session", ref)
		if h := waitHealthy(t, addr); h["session"] != float64(3) {
			t.Errorf("-session %s: health %v", ref, h)
		}
		if code, _, stderr := stop(); code != 0 {
			t.Errorf("-session %s: exit %d\n%s", ref, code, stderr)
		}
	}
}

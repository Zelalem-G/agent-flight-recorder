package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/redact"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// rec describes one recording to seed.
type rec struct {
	method, target, reqBody string // target is path?query as the client sent it
	status                  int
	headers                 http.Header
	respBody                string
	streamed                bool
	complete                bool
	chunks                  []store.Chunk
}

func ok(method, target, reqBody, respBody string) rec {
	return rec{method: method, target: target, reqBody: reqBody, status: 200,
		headers: http.Header{"Content-Type": {"application/json"}}, respBody: respBody, complete: true}
}

// seed records the interactions into a fresh session, computing each
// fingerprint the way the proxy does, and returns the store and session ID.
func seed(t *testing.T, recs ...rec) (*store.Store, int64) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "afr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	s, err := st.CreateSession(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	sr := &store.SessionRecorder{Store: st, SessionID: s.ID}
	for i, r := range recs {
		u, err := url.Parse(r.target)
		if err != nil {
			t.Fatal(err)
		}
		query := match.CanonicalQuery(redact.Default.Query(u.RawQuery))
		ix := &store.Interaction{
			Seq: i + 1, Route: "up", Method: r.method, Path: u.EscapedPath(), Query: query,
			UpstreamURL: "http://upstream.invalid" + u.EscapedPath(), RequestHeaders: http.Header{},
			RequestBody: []byte(r.reqBody), BodyHash: match.BodyHash([]byte(r.reqBody)),
			Fingerprint: match.Fingerprint(r.method, u.EscapedPath(), query, []byte(r.reqBody)),
			Status:      r.status, ResponseHeaders: r.headers, ResponseBody: []byte(r.respBody),
			Streamed: r.streamed, Complete: r.complete, StartedAt: time.Now(),
			TTFBMs: -1, Chunks: r.chunks,
		}
		if !r.complete {
			ix.IncompleteReason = "upstream_disconnected"
		}
		if err := sr.Record(ctx, ix); err != nil {
			t.Fatal(err)
		}
	}
	return st, s.ID
}

func newServer(t *testing.T, st *store.Store, id int64, opts Options) (*httptest.Server, *Handler) {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h, err := New(context.Background(), st, id, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, h
}

type result struct {
	status int
	header http.Header
	body   string
}

func do(t *testing.T, srv *httptest.Server, method, target, body string) result {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return result{resp.StatusCode, resp.Header, string(b)}
}

func assertHit(t *testing.T, r result, body string) {
	t.Helper()
	if r.status == http.StatusNotFound || r.header.Get("X-AFR-Replay") != "hit" || r.body != body {
		t.Errorf("want hit %q, got %d %q X-AFR-Replay=%q", body, r.status, r.body, r.header.Get("X-AFR-Replay"))
	}
}

func assertMiss(t *testing.T, r result) {
	t.Helper()
	if r.status != http.StatusNotFound || r.header.Get("X-AFR-Replay") != "miss" {
		t.Errorf("want miss, got %d X-AFR-Replay=%q body=%q", r.status, r.header.Get("X-AFR-Replay"), r.body)
	}
}

// Item 3: repeated identical requests get the recordings in seq order.
func TestSameFingerprintServedInSeqOrder(t *testing.T) {
	st, id := seed(t,
		ok("POST", "/up/v1/chat", `{"q":1}`, `first`),
		ok("GET", "/up/v1/models", ``, `models`),
		ok("POST", "/up/v1/chat", `{"q":1}`, `second`),
	)
	srv, _ := newServer(t, st, id, Options{})
	assertHit(t, do(t, srv, "POST", "/up/v1/chat", `{"q":1}`), "first")
	// Same JSON, different key order and spacing: same canonical body.
	assertHit(t, do(t, srv, "POST", "/up/v1/chat", `{ "q" : 1 }`), "second")
	// Both occurrences used: the third identical request is a miss, never a reuse.
	assertMiss(t, do(t, srv, "POST", "/up/v1/chat", `{"q":1}`))
	assertHit(t, do(t, srv, "GET", "/up/v1/models", ""), "models")
}

// Item 3: claiming an occurrence is atomic. Run with -race (CI does).
func TestConcurrentIdenticalRequestsGetDistinctRecordings(t *testing.T) {
	const n = 5
	var recs []rec
	for i := 1; i <= n; i++ {
		recs = append(recs, ok("POST", "/up/v1/chat", `{"same":true}`, fmt.Sprintf("reply-%d", i)))
	}
	st, id := seed(t, recs...)

	for iter := 0; iter < 50; iter++ {
		srv, h := newServer(t, st, id, Options{})
		start := make(chan struct{})
		var wg sync.WaitGroup
		got := make([]result, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				got[i] = do(t, srv, "POST", "/up/v1/chat", `{"same":true}`)
			}(i)
		}
		close(start)
		wg.Wait()

		seen := map[string]bool{}
		for _, r := range got {
			if r.header.Get("X-AFR-Replay") != "hit" {
				t.Fatalf("iteration %d: a request missed: %d %q", iter, r.status, r.body)
			}
			if seen[r.body] {
				t.Fatalf("iteration %d: recording %q served twice", iter, r.body)
			}
			seen[r.body] = true
		}
		if s := h.Stats(); s.Hits != n || s.Unused != 0 {
			t.Fatalf("iteration %d: stats %+v", iter, s)
		}
		srv.Close()
	}
}

// Item 3: an incomplete interaction is never served, even as the only match.
func TestIncompleteInteractionNeverServed(t *testing.T) {
	partial := ok("POST", "/up/v1/chat", `{"q":1}`, `partial`)
	partial.complete = false
	st, id := seed(t, partial, ok("GET", "/up/ok", "", "fine"))
	srv, h := newServer(t, st, id, Options{})
	assertMiss(t, do(t, srv, "POST", "/up/v1/chat", `{"q":1}`))
	if h.Interactions() != 1 {
		t.Errorf("replayable interactions = %d, want 1", h.Interactions())
	}
}

// Item 3: requests that differ only by query string do not match.
func TestQueryStringIsPartOfTheMatch(t *testing.T) {
	st, id := seed(t, ok("GET", "/up/items?page=1&size=10", "", "page one"))
	srv, _ := newServer(t, st, id, Options{})
	assertMiss(t, do(t, srv, "GET", "/up/items?page=2&size=10", ""))
	assertMiss(t, do(t, srv, "GET", "/up/items", ""))
	// Parameter order and encoding do not matter (canonical query).
	assertHit(t, do(t, srv, "GET", "/up/items?size=10&page=1", ""), "page one")
}

// Item 3: secret query values are redacted before matching, with the same
// lists as recording, so a rotated key still matches.
func TestSecretQueryValuesIgnoredForMatching(t *testing.T) {
	st, id := seed(t,
		ok("GET", "/up/geo?q=paris&key=old-secret", "", "gemini"),
		ok("GET", "/up/x?sig=aaa", "", "custom"),
	)
	// The custom param "sig" was recorded unredacted (as if the recording's
	// config did not list it), so with "sig" configured here it must miss.
	srv, _ := newServer(t, st, id, Options{SecretQueryParams: []string{"sig"}})
	assertHit(t, do(t, srv, "GET", "/up/geo?key=new-secret&q=paris", ""), "gemini")
	assertMiss(t, do(t, srv, "GET", "/up/x?sig=aaa", ""))
}

// Item 3: a request body over the limit has no fingerprint, so it misses
// even when a recording with that exact body exists.
func TestOversizedRequestBodyIsAMiss(t *testing.T) {
	body := strings.Repeat("x", 11)
	st, id := seed(t, ok("POST", "/up/big", body, "big"), ok("POST", "/up/small", "0123456789", "small"))
	srv, h := newServer(t, st, id, Options{MaxRequestBodyBytes: 10})
	assertMiss(t, do(t, srv, "POST", "/up/big", body))
	assertHit(t, do(t, srv, "POST", "/up/small", "0123456789"), "small") // exactly the limit
	if s := h.Stats(); s.Misses != 1 || s.Hits != 1 {
		t.Errorf("stats %+v", s)
	}
}

// Item 4: hop-by-hop and encoding headers are stripped; the rest is kept.
func TestHitStripsHeadersThatNoLongerApply(t *testing.T) {
	r := ok("GET", "/up/doc", "", `{"readable":"text"}`)
	r.status = 201
	r.headers = http.Header{
		"Content-Type":      {"application/json; charset=utf-8"},
		"Content-Length":    {"9999"},
		"Content-Encoding":  {"gzip"},
		"Transfer-Encoding": {"chunked"},
		"Connection":        {"keep-alive, X-Hop"},
		"X-Hop":             {"named in Connection"},
		"Keep-Alive":        {"timeout=5"},
		"Proxy-Connection":  {"keep-alive"},
		"Upgrade":           {"h2c"},
		"Trailer":           {"X-Checksum"},
		"Te":                {"trailers"},
		"X-Request-Id":      {"req-123"},
		"Openai-Model":      {"gpt-x"},
	}
	st, id := seed(t, r)
	srv, _ := newServer(t, st, id, Options{})

	// Ask without transparent decompression, so the raw response is seen.
	req, _ := http.NewRequest("GET", srv.URL+"/up/doc", nil)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 201 || string(body) != `{"readable":"text"}` {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	for _, k := range []string{"Content-Encoding", "X-Hop", "Keep-Alive", "Proxy-Connection", "Upgrade", "Trailer", "Te"} {
		if v := resp.Header.Get(k); v != "" {
			t.Errorf("%s = %q, want it stripped", k, v)
		}
	}
	if resp.ContentLength != int64(len(body)) && resp.ContentLength != -1 {
		t.Errorf("Content-Length %d does not describe the %d replayed bytes", resp.ContentLength, len(body))
	}
	if resp.Header.Get("X-Request-Id") != "req-123" || resp.Header.Get("Openai-Model") != "gpt-x" {
		t.Errorf("end-to-end headers lost: %v", resp.Header)
	}
	if resp.Header.Get("X-AFR-Replay") != "hit" {
		t.Errorf("X-AFR-Replay = %q", resp.Header.Get("X-AFR-Replay"))
	}
}

// Item 4: an encoding Go's transport does not decode (anything but gzip)
// means the bytes were stored still encoded, so the header must stay.
func TestNonGzipContentEncodingIsKept(t *testing.T) {
	r := ok("GET", "/up/br", "", "\x0b\x02\x80opaque-brotli")
	r.headers = http.Header{"Content-Type": {"text/plain"}, "Content-Encoding": {"br"}}
	st, id := seed(t, r)
	srv, _ := newServer(t, st, id, Options{})
	req, _ := http.NewRequest("GET", srv.URL+"/up/br", nil)
	req.Header.Set("Accept-Encoding", "br")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("Content-Encoding") != "br" || string(body) != "\x0b\x02\x80opaque-brotli" {
		t.Errorf("Content-Encoding=%q body=%q", resp.Header.Get("Content-Encoding"), body)
	}
}

// Item 4: a recorded SSE stream is written as stored and parseable.
func TestStreamedRecordingReplayedAsSSE(t *testing.T) {
	stream := "data: {\"n\":1}\n\ndata: {\"n\":2}\n\ndata: [DONE]\n\n"
	r := ok("POST", "/up/v1/chat", `{"stream":true}`, stream)
	r.streamed = true
	r.headers = http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-cache"}}
	st, id := seed(t, r)
	srv, _ := newServer(t, st, id, Options{})
	got := do(t, srv, "POST", "/up/v1/chat", `{"stream":true}`)
	assertHit(t, got, stream)
	if got.header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("Content-Type = %q", got.header.Get("Content-Type"))
	}
	var events []string
	for _, line := range strings.Split(got.body, "\n") {
		if strings.HasPrefix(line, "data: ") {
			events = append(events, strings.TrimPrefix(line, "data: "))
		}
	}
	if len(events) != 3 || events[2] != "[DONE]" {
		t.Errorf("parsed events %q", events)
	}
}

// Item 5: the miss response and log line.
func TestMissResponseAndLog(t *testing.T) {
	st, id := seed(t, ok("POST", "/up/v1/chat", `{"q":1}`, "x"))
	var logs bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	}), nil))
	srv, h := newServer(t, st, id, Options{Logger: logger})

	got := do(t, srv, "POST", "/up/v1/chat?token=hunter2&q=SECRETQUERY", `{"q":"SECRETBODY"}`)
	assertMiss(t, got)
	if got.header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", got.header.Get("Content-Type"))
	}
	var e struct {
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal([]byte(got.body), &e); err != nil {
		t.Fatalf("body is not JSON: %q", got.body)
	}
	if e.Error.Type != "afr_replay_miss" {
		t.Errorf("type = %q", e.Error.Type)
	}
	for _, want := range []string{"POST", "/up/v1/chat", "q changed"} {
		if !strings.Contains(e.Error.Message, want) {
			t.Errorf("message %q lacks %q", e.Error.Message, want)
		}
	}
	mu.Lock()
	logText := logs.String()
	mu.Unlock()
	// Since C5 the fields that differ are shown, body values included: that is
	// the divergence report. Query values and secrets still never are.
	if !strings.Contains(got.body, "SECRETBODY") || !strings.Contains(logText, "SECRETBODY") {
		t.Error("the changed body value should be in the 404 body and the log")
	}
	for _, secret := range []string{"hunter2", "SECRETQUERY"} {
		if strings.Contains(got.body, secret) || strings.Contains(logText, secret) {
			t.Errorf("%q leaked into the message or the log", secret)
		}
	}
	fp := match.Fingerprint("POST", "/up/v1/chat",
		match.CanonicalQuery(redact.Default.Query("token=hunter2&q=SECRETQUERY")), []byte(`{"q":"SECRETBODY"}`))
	for _, want := range []string{"replay miss", "fingerprint=" + fp, "method=POST", "path=/up/v1/chat"} {
		if !strings.Contains(logText, want) {
			t.Errorf("log lacks %q:\n%s", want, logText)
		}
	}
	if s := h.Stats(); s.Requests != 1 || s.Misses != 1 || s.Hits != 0 || s.Unused != 1 {
		t.Errorf("stats %+v", s)
	}
}

// Item 5: a miss is never a status SDKs retry, whatever the method.
func TestMissIsNeverRetryable(t *testing.T) {
	st, id := seed(t, ok("GET", "/up/a", "", "a"))
	srv, _ := newServer(t, st, id, Options{})
	for _, m := range []string{"GET", "POST", "PUT", "DELETE", "PATCH"} {
		r := do(t, srv, m, "/up/nothing", "{}")
		if r.status >= 500 || r.status == 408 || r.status == 409 || r.status == 429 {
			t.Errorf("%s miss returned retryable status %d", m, r.status)
		}
		assertMiss(t, r)
	}
}

func TestHealth(t *testing.T) {
	partial := ok("GET", "/up/p", "", "p")
	partial.complete = false
	st, id := seed(t, ok("GET", "/up/a", "", "a"), ok("GET", "/up/b", "", "b"), partial)
	srv, h := newServer(t, st, id, Options{})
	got := do(t, srv, "GET", HealthPath, "")
	var body map[string]any
	if err := json.Unmarshal([]byte(got.body), &body); err != nil {
		t.Fatal(err)
	}
	if got.status != 200 || body["status"] != "ok" || body["mode"] != "replay" ||
		body["session"] != float64(id) || body["interactions"] != float64(2) {
		t.Errorf("health = %d %s", got.status, got.body)
	}
	if s := h.Stats(); s.Requests != 0 {
		t.Errorf("health checks must not count as requests: %+v", s)
	}
}

func TestStatsCountUnusedRecordings(t *testing.T) {
	st, id := seed(t, ok("GET", "/up/a", "", "a"), ok("GET", "/up/b", "", "b"), ok("GET", "/up/c", "", "c"))
	srv, h := newServer(t, st, id, Options{})
	do(t, srv, "GET", "/up/a", "")
	do(t, srv, "GET", "/up/zzz", "")
	want := Stats{Requests: 2, Hits: 1, Misses: 1, Unused: 2, Total: 3}
	if s := h.Stats(); s != want {
		t.Errorf("stats %+v, want %+v", s, want)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

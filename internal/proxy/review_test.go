package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

func newProxyWith(t *testing.T, opts Options, routes ...config.Route) *httptest.Server {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = quietLogger()
	}
	p, err := New(routes, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

// assertRecordedOnce waits a little longer and checks no second recording
// of the same request arrives.
func assertRecordedOnce(t *testing.T, rec *memRecorder) *store.Interaction {
	t.Helper()
	ixs := rec.all()
	time.Sleep(150 * time.Millisecond)
	if n := len(rec.all()); n != 1 || len(ixs) != 1 {
		t.Fatalf("recorded %d interactions, want exactly 1", n)
	}
	return ixs[0]
}

// ---- Item 1 + 2: interrupted responses are recorded as incomplete ----

func TestRecordsUpstreamCutMidStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		io.WriteString(w, "data: one\n\n")
		rc.Flush()
		io.WriteString(w, "data: two\n\n")
		rc.Flush()
		panic(http.ErrAbortHandler) // drop the connection mid-stream
	}))
	defer up.Close()

	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/stream")
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr == nil {
		t.Error("client should see a broken stream, not a clean end")
	}

	ix := assertRecordedOnce(t, rec)
	if ix.Complete || ix.IncompleteReason != ReasonUpstreamDisconnected {
		t.Errorf("complete=%t reason=%q, want false/%q", ix.Complete, ix.IncompleteReason, ReasonUpstreamDisconnected)
	}
	if !strings.Contains(string(ix.ResponseBody), "data: one") || !strings.Contains(string(ix.ResponseBody), "data: two") {
		t.Errorf("partial body not kept: %q", ix.ResponseBody)
	}
}

func TestRecordsClientCancelMidStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := 0; ; i++ {
			fmt.Fprintf(w, "data: %d\n\n", i)
			if rc.Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
		}
	}))
	defer up.Close()

	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", px.URL+"/s/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if line != "data: 0\n" {
		t.Fatalf("first line %q", line)
	}
	cancel()
	resp.Body.Close()

	ix := assertRecordedOnce(t, rec)
	if ix.Complete || ix.IncompleteReason != ReasonClientDisconnected {
		t.Errorf("complete=%t reason=%q, want false/%q", ix.Complete, ix.IncompleteReason, ReasonClientDisconnected)
	}
	if !strings.HasPrefix(string(ix.ResponseBody), "data: 0\n\n") {
		t.Errorf("partial body not kept: %q", ix.ResponseBody)
	}
}

func TestCompleteFlag(t *testing.T) {
	up := newMock(t)
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/mock/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if ix := assertRecordedOnce(t, rec); !ix.Complete || ix.IncompleteReason != "" {
		t.Errorf("normal exchange: complete=%t reason=%q", ix.Complete, ix.IncompleteReason)
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	rec2 := &memRecorder{}
	px2 := newProxyWith(t, Options{Recorder: rec2}, config.Route{Name: "dead", Prefix: "/dead", Upstream: deadURL})
	resp, err = http.Get(px2.URL + "/dead/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ix := assertRecordedOnce(t, rec2); ix.Complete || ix.IncompleteReason != ReasonUpstreamError {
		t.Errorf("transport error: complete=%t reason=%q", ix.Complete, ix.IncompleteReason)
	}
}

// ---- Item 7: 1xx informational responses ----

func TestInformationalStatusNotRecordedAsFinal(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, "created")
	}))
	defer up.Close()

	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "u", Prefix: "/u", Upstream: up.URL})

	var got1xx []int
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		got1xx = append(got1xx, code)
		return nil
	}}
	req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), "GET", px.URL+"/u/x", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Errorf("client final status %d", resp.StatusCode)
	}
	if len(got1xx) != 1 || got1xx[0] != http.StatusEarlyHints {
		t.Errorf("client should still receive the 103, got %v", got1xx)
	}
	if ix := assertRecordedOnce(t, rec); ix.Status != http.StatusCreated {
		t.Errorf("recorded status %d, want 201", ix.Status)
	}
}

// ---- Item 8: escaped paths ----

func TestPreservesEscapedPath(t *testing.T) {
	seen := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.RequestURI
	}))
	defer up.Close()

	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "api", Prefix: "/api", Upstream: up.URL + "/base"})

	cases := []struct{ in, upstream string }{
		{"/api/files/x%2Fy", "/base/files/x%2Fy"},
		{"/api/files/a%20b", "/base/files/a%20b"},
		{"/api/files/caf%C3%A9", "/base/files/caf%C3%A9"},
	}
	for _, c := range cases {
		rec.mu.Lock()
		rec.ixs = nil
		rec.mu.Unlock()

		resp, err := http.Get(px.URL + c.in)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := <-seen; got != c.upstream {
			t.Errorf("%s forwarded as %s, want %s", c.in, got, c.upstream)
		}
		ix := rec.all()[0]
		if ix.Path != c.in {
			t.Errorf("stored path %q, want escaped %q", ix.Path, c.in)
		}
		if ix.Fingerprint != match.Fingerprint("GET", c.in, "", nil) {
			t.Errorf("%s: fingerprint not computed from the escaped path", c.in)
		}
	}
}

// ---- Item 9: redaction ----

func TestRedactsAppidAndConfiguredSecrets(t *testing.T) {
	up := newMock(t)
	rec := &memRecorder{}
	px := newProxyWith(t, Options{
		Recorder:          rec,
		SecretHeaders:     []string{"X-Custom-Token"},
		SecretQueryParams: []string{"Sig"},
	}, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	send := func(appid string) *store.Interaction {
		rec.mu.Lock()
		rec.ixs = nil
		rec.mu.Unlock()
		req, _ := http.NewRequest("GET", px.URL+"/mock/v1/models?city=A&appid="+appid+"&sig=SIGSECRET", nil)
		req.Header.Set("X-Custom-Token", "HDRSECRET")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return rec.all()[0]
	}

	a := send("KEY1SECRET")
	for _, s := range []string{a.Query, a.UpstreamURL, a.RequestHeaders.Get("X-Custom-Token")} {
		for _, secret := range []string{"KEY1SECRET", "SIGSECRET", "HDRSECRET"} {
			if strings.Contains(s, secret) {
				t.Errorf("secret %s leaked into %q", secret, s)
			}
		}
	}
	if !strings.Contains(a.Query, "city=A") || !strings.Contains(a.UpstreamURL, "city=A") {
		t.Errorf("non-secret params lost: query %q url %q", a.Query, a.UpstreamURL)
	}

	// Rotating the key must not change the fingerprint: secrets are
	// replaced before hashing.
	b := send("KEY2SECRET")
	if a.Fingerprint == "" || a.Fingerprint != b.Fingerprint {
		t.Errorf("fingerprint changed with the API key: %q vs %q", a.Fingerprint, b.Fingerprint)
	}
	if a.Fingerprint != match.Fingerprint("GET", "/mock/v1/models", a.Query, nil) {
		t.Error("fingerprint should be computed from the redacted, stored query")
	}
}

// ---- Item 10: body size limits ----

func echoDigest(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, _ := io.Copy(h, r.Body)
		fmt.Fprintf(w, "%d %s", n, hex.EncodeToString(h.Sum(nil)))
	}))
	t.Cleanup(up.Close)
	return up
}

func TestOversizedRequestBodyForwardedIntactButTruncatedInRecording(t *testing.T) {
	up := echoDigest(t)
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec, MaxRequestBodyBytes: 1024},
		config.Route{Name: "e", Prefix: "/e", Upstream: up.URL})

	body := bytes.Repeat([]byte("abcdefgh"), 625) // 5000 bytes
	resp, err := http.Post(px.URL+"/e/upload", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sum := sha256.Sum256(body)
	if want := fmt.Sprintf("%d %s", len(body), hex.EncodeToString(sum[:])); string(got) != want {
		t.Fatalf("upstream received %q, want %q: recording altered the request", got, want)
	}

	ix := assertRecordedOnce(t, rec)
	if len(ix.RequestBody) != 1024 || !bytes.Equal(ix.RequestBody, body[:1024]) {
		t.Errorf("stored request body is %d bytes, want the first 1024", len(ix.RequestBody))
	}
	if ix.Complete || ix.IncompleteReason != ReasonTruncated {
		t.Errorf("complete=%t reason=%q", ix.Complete, ix.IncompleteReason)
	}
	if ix.Fingerprint != "" {
		t.Errorf("a truncated request must have an empty fingerprint, got %q", ix.Fingerprint)
	}
}

func TestOversizedResponseBodyDeliveredIntactButTruncatedInRecording(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789"), 500) // 5000 bytes
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(big) }))
	defer up.Close()
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec, MaxResponseBodyBytes: 1024},
		config.Route{Name: "b", Prefix: "/b", Upstream: up.URL})

	resp, err := http.Get(px.URL + "/b/x")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, big) {
		t.Fatalf("client got %d bytes, want %d", len(got), len(big))
	}
	ix := assertRecordedOnce(t, rec)
	if !bytes.Equal(ix.ResponseBody, big[:1024]) || ix.Complete || ix.IncompleteReason != ReasonTruncated {
		t.Errorf("stored %d bytes complete=%t reason=%q", len(ix.ResponseBody), ix.Complete, ix.IncompleteReason)
	}
	if ix.Fingerprint == "" {
		t.Error("only a truncated request empties the fingerprint")
	}
}

func TestBodiesAtExactlyTheLimitAreComplete(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	}))
	defer up.Close()
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec, MaxRequestBodyBytes: 100, MaxResponseBodyBytes: 100},
		config.Route{Name: "e", Prefix: "/e", Upstream: up.URL})
	body := bytes.Repeat([]byte("x"), 100)
	resp, err := http.Post(px.URL+"/e/x", "text/plain", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if ix := assertRecordedOnce(t, rec); !ix.Complete || len(ix.RequestBody) != 100 || len(ix.ResponseBody) != 100 {
		t.Errorf("complete=%t req=%d resp=%d", ix.Complete, len(ix.RequestBody), len(ix.ResponseBody))
	}
}

// Items 11 and 15: a failing database write does not affect the client.
func TestFailedRecordStillServesClient(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "afr.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	breakInserts(t, dbPath)
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sess, _ := st.CreateSession(ctx, "lossy")
	rec := &store.SessionRecorder{Store: st, SessionID: sess.ID}

	up := newMock(t)
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})
	resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"mock-gpt","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "mock response") {
		t.Fatalf("client got %d %s", resp.StatusCode, body)
	}
	// Recording is synchronous: the handler has returned once the body is read.
	for deadline := time.Now().Add(2 * time.Second); rec.Failures() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if rec.Failures() != 1 {
		t.Errorf("Failures() = %d, want 1", rec.Failures())
	}
}

// breakInserts adds a trigger that makes every interaction insert fail,
// like a full disk would, through a separate connection to the database.
func breakInserts(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON interactions
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatal(err)
	}
}

// Item 14: the per-request log line has seq and the recording outcome, and
// never bodies, query strings, headers or credentials.
func TestLogLineHasSeqAndNoSecrets(t *testing.T) {
	up := newMock(t)
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec, Logger: logger},
		config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	req, _ := http.NewRequest("POST", px.URL+"/mock/v1/chat/completions?appid=QUERYSECRET&city=QUERYCITY",
		strings.NewReader(`{"model":"mock-gpt","messages":[{"role":"user","content":"BODYSECRET"}]}`))
	req.Header.Set("Authorization", "Bearer HEADERSECRET")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// The log line is written after the client has its response, and after
	// the recording. Close waits for the handler to return, so the line is
	// there to read. (The t.Cleanup close that follows is a no-op.)
	px.Close()

	out := logs.String()
	if !strings.Contains(out, "seq=1") || !strings.Contains(out, "recorded=true") {
		t.Errorf("log line lacks seq/recorded:\n%s", out)
	}
	for _, s := range []string{"QUERYSECRET", "QUERYCITY", "BODYSECRET", "HEADERSECRET", "mock response"} {
		if strings.Contains(out, s) {
			t.Errorf("log leaks %s:\n%s", s, out)
		}
	}
}

// ReverseProxy's own errors go through the structured logger, not to the
// standard logger's stderr.
func TestReverseProxyErrorsGoThroughSlog(t *testing.T) {
	var std syncBuffer
	oldOut := log.Writer()
	log.SetOutput(&std)
	defer log.SetOutput(oldOut)

	up := httptest.NewServer(sseThenCut([]string{"data: one\n\n"}, true))
	defer up.Close()
	var logs syncBuffer
	px := newProxyWith(t, Options{Recorder: &memRecorder{}, Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		config.Route{Name: "cut", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/stream")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	px.Close() // wait for the handler before reading the logs

	want := `level=ERROR msg="httputil: ReverseProxy read error during body copy: unexpected EOF" route=cut`
	if !strings.Contains(logs.String(), want) {
		t.Errorf("structured log lacks %s:\n%s", want, logs.String())
	}
	if std.String() != "" {
		t.Errorf("written to the standard logger:\n%s", std.String())
	}
}

// syncBuffer is a bytes.Buffer safe for a handler goroutine to log into
// while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Item 15: many simultaneous requests into a real SQLite store: every seq
// is unique and nothing is lost.
func TestConcurrentRequestsAllRecordedWithUniqueSeq(t *testing.T) {
	const n = 50
	st, err := store.Open(filepath.Join(t.TempDir(), "afr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sess, _ := st.CreateSession(ctx, "burst")
	rec := &store.SessionRecorder{Store: st, SessionID: sess.ID}

	up := newMock(t)
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			body := fmt.Sprintf(`{"model":"mock-gpt","messages":[{"role":"user","content":"req %d"}]}`, i)
			resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json", strings.NewReader(body))
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					err = fmt.Errorf("status %d", resp.StatusCode)
				}
			}
			errs <- err
		}(i)
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	var ixs []store.Interaction
	for deadline := time.Now().Add(5 * time.Second); len(ixs) < n && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ixs, err = st.ListInteractions(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(ixs) != n || rec.Failures() != 0 {
		t.Fatalf("stored %d of %d interactions, %d failures", len(ixs), n, rec.Failures())
	}
	seen := map[int]bool{}
	for _, ix := range ixs {
		if seen[ix.Seq] || ix.Seq < 1 || ix.Seq > n {
			t.Errorf("bad or duplicate seq %d", ix.Seq)
		}
		seen[ix.Seq] = true
	}
}

// Item 15: nested and look-alike prefixes.
func TestRouteMatchingNestedPrefixes(t *testing.T) {
	mk := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, name+":"+r.URL.Path)
		}))
		t.Cleanup(s.Close)
		return s
	}
	api, openai, other := mk("api"), mk("openai"), mk("other")
	px := newProxyWith(t, Options{},
		config.Route{Name: "api", Prefix: "/api", Upstream: api.URL},
		config.Route{Name: "openai", Prefix: "/api/openai", Upstream: openai.URL},
		config.Route{Name: "other", Prefix: "/api/openai-something", Upstream: other.URL},
	)
	cases := map[string]string{
		"/api":                         "api:/",
		"/api/x":                       "api:/x",
		"/api/openai":                  "openai:/",
		"/api/openai/v1/models":        "openai:/v1/models",
		"/api/openai-something":        "other:/",
		"/api/openai-something/v1":     "other:/v1",
		"/api/openai-somethingelse/v1": "api:/openai-somethingelse/v1",
		"/api/openaix":                 "api:/openaix",
		"/apix":                        "404",
	}
	for path, want := range cases {
		resp, err := http.Get(px.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := string(body)
		if resp.StatusCode == http.StatusNotFound {
			got = "404"
		}
		if got != want {
			t.Errorf("%s -> %q, want %q", path, got, want)
		}
	}
}

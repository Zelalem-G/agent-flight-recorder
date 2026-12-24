package proxy

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// memRecorder collects interactions in memory.
type memRecorder struct {
	mu  sync.Mutex
	ixs []*store.Interaction
}

func (m *memRecorder) Record(_ context.Context, ix *store.Interaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ixs = append(m.ixs, ix)
	return nil
}

// all waits briefly for recordings to land, then returns them. The proxy
// records after the client already has its response, so a test can race
// ahead of the write.
func (m *memRecorder) all() []*store.Interaction {
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		n := len(m.ixs)
		m.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*store.Interaction(nil), m.ixs...)
}

func newRecordingProxy(t *testing.T, rec Recorder, routes ...config.Route) *httptest.Server {
	t.Helper()
	p, err := New(routes, Options{Logger: quietLogger(), Recorder: rec})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

func newMock(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(mock.New(mock.Options{}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRecordsInteraction(t *testing.T) {
	up := newMock(t)
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	body := `{"model":"mock-gpt","messages":[{"role":"user","content":"hello"}]}`
	req, _ := http.NewRequest("POST", px.URL+"/mock/v1/chat/completions?key=sk-secret&x=1", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-secret")
	req.Header.Set("X-Api-Key", "sk-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	ixs := rec.all()
	if len(ixs) != 1 {
		t.Fatalf("recorded %d interactions, want 1", len(ixs))
	}
	ix := ixs[0]
	if ix.Seq != 1 || ix.Route != "mock" || ix.Method != "POST" || ix.Path != "/mock/v1/chat/completions" {
		t.Errorf("metadata = seq %d route %q %s %s", ix.Seq, ix.Route, ix.Method, ix.Path)
	}
	if string(ix.RequestBody) != body {
		t.Errorf("request body = %s", ix.RequestBody)
	}
	if ix.BodyHash != match.BodyHash([]byte(body)) {
		t.Error("body hash mismatch")
	}
	if ix.Status != 200 || string(ix.ResponseBody) != string(got) {
		t.Errorf("status %d, recorded body differs from what the client got:\n%s\n%s", ix.Status, ix.ResponseBody, got)
	}
	if ix.Streamed {
		t.Error("non-streamed response marked streamed")
	}
	if !strings.HasPrefix(ix.UpstreamURL, up.URL+"/v1/chat/completions?") {
		t.Errorf("upstream url = %s", ix.UpstreamURL)
	}

	// Secrets must never reach the recording.
	for _, s := range []string{ix.Query, ix.UpstreamURL, ix.RequestHeaders.Get("Authorization"), ix.RequestHeaders.Get("X-Api-Key")} {
		if strings.Contains(s, "sk-secret") {
			t.Errorf("secret leaked into recording: %q", s)
		}
	}
	if ix.RequestHeaders.Get("Authorization") != Redacted || !strings.Contains(ix.Query, "x=1") {
		t.Errorf("headers %v query %q", ix.RequestHeaders, ix.Query)
	}
}

func TestRecordsStreamedResponse(t *testing.T) {
	up := newMock(t)
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	resp, err := http.Post(px.URL+"/mock/v1/messages", "application/json",
		strings.NewReader(`{"model":"mock-claude","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	ix := rec.all()[0]
	if !ix.Streamed {
		t.Error("SSE response not marked streamed")
	}
	if string(ix.ResponseBody) != string(got) || !strings.Contains(string(got), "message_stop") {
		t.Errorf("recorded stream differs from client stream")
	}
}

func TestRecordsUpstreamFailure(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "dead", Prefix: "/dead", Upstream: deadURL})
	resp, err := http.Get(px.URL + "/dead/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	ix := rec.all()[0]
	if ix.Status != http.StatusBadGateway || ix.Error == "" {
		t.Errorf("status %d error %q", ix.Status, ix.Error)
	}
}

// firstSavedLast holds back the recording with seq 1 until the others are
// saved, as can happen by chance: the proxy records after the client has its
// response, so a later request can overtake.
type firstSavedLast struct {
	others sync.WaitGroup
	saved  chan *store.Interaction
}

func (f *firstSavedLast) Record(_ context.Context, ix *store.Interaction) error {
	if ix.Seq == 1 {
		f.others.Wait()
		f.saved <- ix
		return nil
	}
	f.saved <- ix
	f.others.Done()
	return nil
}

func TestSequenceNumbersFollowArrivalOrder(t *testing.T) {
	const n = 3
	up := newMock(t)
	rec := &firstSavedLast{saved: make(chan *store.Interaction, n)}
	rec.others.Add(n - 1)
	px := newRecordingProxy(t, rec, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})
	// One connection per request: on a shared one, the next request would wait
	// for the recording that is held back.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	for i := 1; i <= n; i++ {
		resp, err := client.Get(fmt.Sprintf("%s/mock/v1/models?request=%d", px.URL, i))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for range n {
		select {
		case ix := <-rec.saved:
			if want := fmt.Sprintf("request=%d", ix.Seq); ix.Query != want {
				t.Errorf("seq %d was given to %q, want %q", ix.Seq, ix.Query, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a recording is missing")
		}
	}
}

// TestRecordsDecompressedBody checks that when the agent asks for gzip, the
// recording still stores readable text.
func TestRecordsDecompressedBody(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			io.WriteString(gz, `{"ok":true}`)
			gz.Close()
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "gz", Prefix: "/gz", Upstream: up.URL})
	req, _ := http.NewRequest("GET", px.URL+"/gz/x", nil)
	req.Header.Set("Accept-Encoding", "gzip") // set explicitly: Go won't auto-decode
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if string(got) != `{"ok":true}` {
		t.Errorf("client got %q", got)
	}
	if string(rec.all()[0].ResponseBody) != `{"ok":true}` {
		t.Errorf("recorded %q", rec.all()[0].ResponseBody)
	}
}

// TestRecordingKeepsStreaming checks that capturing the response does not
// make the proxy buffer it.
func TestRecordingKeepsStreaming(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{ChunkDelay: 300 * time.Millisecond}))
	defer up.Close()
	px := newRecordingProxy(t, &memRecorder{}, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	start := time.Now()
	resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"a b c d e"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first line = %q", line)
	}
	// The full reply takes ~3s; the first chunk must arrive well before that.
	if d := time.Since(start); d > time.Second {
		t.Errorf("first chunk took %s: response was buffered", d)
	}
}

// TestRecordsIntoSQLite runs the proxy against a real store.
func TestRecordsIntoSQLite(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "it")
	if err != nil {
		t.Fatal(err)
	}

	up := newMock(t)
	px := newRecordingProxy(t, &store.SessionRecorder{Store: st, SessionID: sess.ID},
		config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})
	resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"mock-gpt","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	var ixs []store.Interaction
	for deadline := time.Now().Add(2 * time.Second); len(ixs) == 0 && time.Now().Before(deadline); {
		if ixs, err = st.ListInteractions(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(ixs) != 1 || ixs[0].Status != 200 || !strings.Contains(string(ixs[0].ResponseBody), "mock response") {
		t.Fatalf("got %+v", ixs)
	}
}

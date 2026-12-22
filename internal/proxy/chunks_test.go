package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// assertChunksTileBody checks the chunk invariants: idx order is the slice
// order, times never go back, and the byte ranges concatenate back to
// exactly the recorded body.
func assertChunksTileBody(t *testing.T, ix *store.Interaction) {
	t.Helper()
	var joined strings.Builder
	var last int64
	for i, c := range ix.Chunks {
		if c.OffsetMs < last {
			t.Errorf("chunk %d at %d ms is before chunk %d at %d ms", i, c.OffsetMs, i-1, last)
		}
		last = c.OffsetMs
		joined.Write(ix.ResponseBody[c.ByteOffset : c.ByteOffset+c.ByteLen])
	}
	if joined.String() != string(ix.ResponseBody) {
		t.Errorf("chunks do not concatenate to the body:\n%q\n%q", joined.String(), ix.ResponseBody)
	}
	if err := store.ValidateChunks(ix.Chunks, len(ix.ResponseBody)); err != nil {
		t.Error(err)
	}
}

func TestRecordsStreamChunksWithTiming(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{ChunkDelay: 100 * time.Millisecond}))
	defer up.Close()
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})

	resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"mock-gpt","stream":true,"messages":[{"role":"user","content":"tell me a story"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	ix := rec.all()[0]
	if !ix.Streamed || !ix.Complete || string(ix.ResponseBody) != string(got) {
		t.Fatalf("streamed=%t complete=%t, body matches client: %t", ix.Streamed, ix.Complete, string(ix.ResponseBody) == string(got))
	}
	if len(ix.Chunks) < 3 {
		t.Fatalf("got %d chunks, want at least 3", len(ix.Chunks))
	}
	assertChunksTileBody(t, ix)
	if ix.Chunks[0].OffsetMs != 0 {
		t.Errorf("first chunk at %d ms; offsets count from the first byte", ix.Chunks[0].OffsetMs)
	}
	// The mock pauses 100 ms between pieces, so the span shows it.
	if span := ix.Chunks[len(ix.Chunks)-1].OffsetMs; span < 200 {
		t.Errorf("stream span %d ms, want >= 200 with 100 ms delays", span)
	}
	// The mock writes its first byte at once, so locally the time to first
	// byte is often under 1 ms (stored as 0). It is measured, not -1.
	if ix.TTFBMs < 0 || ix.TTFBMs > ix.Duration.Milliseconds() {
		t.Errorf("ttfb = %d ms, duration %v", ix.TTFBMs, ix.Duration)
	}
}

func TestTTFBMeasuresTheWaitForTheFirstByte(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		http.NewResponseController(w).Flush() // headers now, body later
		time.Sleep(120 * time.Millisecond)
		io.WriteString(w, "data: late\n\n")
	}))
	defer up.Close()
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/x")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	ix := rec.all()[0]
	if ix.TTFBMs < 100 {
		t.Errorf("ttfb = %d ms, want >= 100", ix.TTFBMs)
	}
	if len(ix.Chunks) != 1 || ix.Chunks[0].OffsetMs != 0 {
		t.Errorf("chunks = %+v", ix.Chunks)
	}
}

func TestNonStreamedResponsesHaveNoChunks(t *testing.T) {
	up := newMock(t)
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "mock", Prefix: "/mock", Upstream: up.URL})
	resp, err := http.Post(px.URL+"/mock/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"mock-gpt","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	ix := rec.all()[0]
	if ix.Streamed || len(ix.Chunks) != 0 {
		t.Errorf("streamed=%t chunks=%d; want a plain response with no chunks", ix.Streamed, len(ix.Chunks))
	}
	if ix.TTFBMs < 0 {
		t.Errorf("ttfb = %d for a response with a body", ix.TTFBMs)
	}
}

func TestTTFBIsMinusOneWithoutABody(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	rec := &memRecorder{}
	px := newRecordingProxy(t, rec, config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ix := rec.all()[0]; ix.TTFBMs != -1 || len(ix.Chunks) != 0 {
		t.Errorf("ttfb = %d, chunks = %d; want -1 and none", ix.TTFBMs, len(ix.Chunks))
	}
}

// sseThenCut writes parts as separate flushed writes, pausing between them,
// then optionally drops the connection.
func sseThenCut(parts []string, cut bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for _, p := range parts {
			io.WriteString(w, p)
			rc.Flush()
			time.Sleep(30 * time.Millisecond)
		}
		if cut {
			panic(http.ErrAbortHandler)
		}
	})
}

func TestInterruptedStreamKeepsChunksCapturedBeforeTheCut(t *testing.T) {
	up := httptest.NewServer(sseThenCut([]string{"data: one\n\n", "data: two\n\n", "data: three\n\n"}, true))
	defer up.Close()
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec}, config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/stream")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	ix := assertRecordedOnce(t, rec)
	if ix.Complete {
		t.Error("interrupted stream recorded as complete")
	}
	if len(ix.Chunks) != 3 || !strings.HasSuffix(string(ix.ResponseBody), "data: three\n\n") {
		t.Errorf("chunks = %+v, body %q", ix.Chunks, ix.ResponseBody)
	}
	assertChunksTileBody(t, ix)
}

func TestChunksStopAtTheSizeLimit(t *testing.T) {
	up := httptest.NewServer(sseThenCut([]string{"0123456789", "abcdefghij", "ABCDEFGHIJ"}, false))
	defer up.Close()
	rec := &memRecorder{}
	px := newProxyWith(t, Options{Recorder: rec, MaxResponseBodyBytes: 15},
		config.Route{Name: "s", Prefix: "/s", Upstream: up.URL})
	resp, err := http.Get(px.URL + "/s/stream")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if len(got) != 30 {
		t.Fatalf("client got %d bytes, want all 30", len(got))
	}

	ix := assertRecordedOnce(t, rec)
	if ix.Complete || ix.IncompleteReason != ReasonTruncated {
		t.Errorf("complete=%t reason=%q", ix.Complete, ix.IncompleteReason)
	}
	// The captured 15 bytes: the first write whole, the part of the second
	// that fit, and nothing after.
	if len(ix.Chunks) != 2 || ix.Chunks[1].ByteLen != 5 {
		t.Errorf("chunks = %+v", ix.Chunks)
	}
	assertChunksTileBody(t, ix)
}

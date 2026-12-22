package replay

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// pacedStream is four SSE events written gap apart.
func pacedStream(gap time.Duration) rec {
	parts := []string{"data: {\"n\":1}\n\n", "data: {\"n\":2}\n\n", "data: {\"n\":3}\n\n", "data: [DONE]\n\n"}
	r := ok("POST", "/up/v1/chat", `{"stream":true}`, strings.Join(parts, ""))
	r.streamed = true
	r.headers = http.Header{"Content-Type": {"text/event-stream"}}
	var off int64
	for i, p := range parts {
		r.chunks = append(r.chunks, store.Chunk{
			OffsetMs: int64(i) * gap.Milliseconds(), ByteOffset: off, ByteLen: int64(len(p)),
		})
		off += int64(len(p))
	}
	return r
}

func timed(t *testing.T, f func() result) (result, time.Duration) {
	t.Helper()
	start := time.Now()
	r := f()
	return r, time.Since(start)
}

func TestTimingOriginalReplaysTheRecordedPacing(t *testing.T) {
	r := pacedStream(100 * time.Millisecond) // span 300 ms
	st, id := seed(t, r)
	srv, _ := newServer(t, st, id, Options{Timing: TimingOriginal})

	// Note when each event arrives.
	req, _ := http.NewRequest("POST", srv.URL+"/up/v1/chat", strings.NewReader(`{"stream":true}`))
	start := time.Now()
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got bytes.Buffer
	var arrivals []time.Duration
	buf := make([]byte, 1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			got.Write(buf[:n])
			arrivals = append(arrivals, time.Since(start))
		}
		if err != nil {
			break
		}
	}
	total := time.Since(start)

	if got.String() != r.respBody || resp.Header.Get(HeaderReplay) != "hit" {
		t.Fatalf("bytes differ or not a hit: %q", got.String())
	}
	if total < 280*time.Millisecond || total > 800*time.Millisecond {
		t.Errorf("replay took %v, want close to the recorded 300 ms span", total)
	}
	if len(arrivals) < 3 {
		t.Errorf("body arrived in %d reads, want it paced over several: %v", len(arrivals), arrivals)
	}
}

func TestTimingFastSendsTheWholeBodyAtOnce(t *testing.T) {
	r := pacedStream(100 * time.Millisecond)
	st, id := seed(t, r)
	for _, opts := range []Options{{}, {Timing: TimingFast}} {
		srv, _ := newServer(t, st, id, opts)
		got, took := timed(t, func() result { return do(t, srv, "POST", "/up/v1/chat", `{"stream":true}`) })
		assertHit(t, got, r.respBody)
		if took > 150*time.Millisecond {
			t.Errorf("timing %q took %v; fast must not wait for the 300 ms span", opts.Timing, took)
		}
	}
}

func TestTimingOriginalStopsWhenTheClientLeaves(t *testing.T) {
	r := pacedStream(time.Second) // span 3 s
	st, id := seed(t, r)
	srv, h := newServer(t, st, id, Options{Timing: TimingOriginal})

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/up/v1/chat", strings.NewReader(`{"stream":true}`))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 64)
	if n, err := resp.Body.Read(first); n == 0 {
		t.Fatalf("no first chunk: %v", err)
	}
	cancel()
	resp.Body.Close()

	left := time.Now()
	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wcancel()
	if err := h.Wait(wctx); err != nil {
		t.Fatal("handler still running 2 s after the client left")
	}
	if took := time.Since(left); took > 300*time.Millisecond {
		t.Errorf("handler stopped %v after the client left; it slept through chunks", took)
	}
}

func TestTimingDoesNotAffectNonStreamedRecordings(t *testing.T) {
	// Chunks on a non-streamed recording (which the recorder never makes)
	// are ignored: only streams are paced.
	r := ok("POST", "/up/v1/chat", `{}`, `{"ok":true}`)
	r.chunks = []store.Chunk{{OffsetMs: 0, ByteOffset: 0, ByteLen: 5}, {OffsetMs: 500, ByteOffset: 5, ByteLen: 6}}
	st, id := seed(t, r, ok("GET", "/up/v1/models", "", `{"data":[]}`))
	srv, _ := newServer(t, st, id, Options{Timing: TimingOriginal})
	got, took := timed(t, func() result { return do(t, srv, "POST", "/up/v1/chat", `{}`) })
	assertHit(t, got, `{"ok":true}`)
	if took > 150*time.Millisecond {
		t.Errorf("non-streamed replay took %v under original", took)
	}
	assertHit(t, do(t, srv, "GET", "/up/v1/models", ""), `{"data":[]}`)
}

func TestStreamWithoutChunksIsOneChunkAndLoggedOnce(t *testing.T) {
	r := pacedStream(100 * time.Millisecond)
	r.chunks = nil // recorded before schema v3
	st, id := seed(t, r, r)
	var logs syncBuf
	srv, _ := newServer(t, st, id, Options{Timing: TimingOriginal, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	for i := 0; i < 2; i++ {
		got, took := timed(t, func() result { return do(t, srv, "POST", "/up/v1/chat", `{"stream":true}`) })
		assertHit(t, got, r.respBody)
		if took > 150*time.Millisecond {
			t.Errorf("chunkless stream took %v", took)
		}
	}
	if n := strings.Count(logs.String(), "no chunk timing"); n != 1 {
		t.Errorf("logged the missing timing %d times, want once:\n%s", n, logs.String())
	}
}

func TestIncompleteStreamNeverServedUnderEitherTiming(t *testing.T) {
	r := pacedStream(10 * time.Millisecond)
	r.complete = false
	st, id := seed(t, r)
	for _, tm := range []Timing{TimingFast, TimingOriginal} {
		srv, _ := newServer(t, st, id, Options{Timing: tm})
		assertMiss(t, do(t, srv, "POST", "/up/v1/chat", `{"stream":true}`))
	}
}

func TestUnknownTimingRejected(t *testing.T) {
	st, id := seed(t, ok("GET", "/up/x", "", "{}"))
	if _, err := New(context.Background(), st, id, Options{Timing: "slow"}); err == nil ||
		!strings.Contains(err.Error(), "fast") || !strings.Contains(err.Error(), "original") {
		t.Errorf("New with timing \"slow\": %v", err)
	}
	for in, want := range map[string]Timing{"fast": TimingFast, "original": TimingOriginal} {
		if got, err := ParseTiming(in); err != nil || got != want {
			t.Errorf("ParseTiming(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "Fast", "realtime"} {
		if _, err := ParseTiming(in); err == nil {
			t.Errorf("ParseTiming(%q) accepted", in)
		}
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var _ io.Writer = (*syncBuf)(nil)

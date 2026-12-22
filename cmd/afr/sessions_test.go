package main

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

func seedDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "afr.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "demo")
	rec := &store.SessionRecorder{Store: st, SessionID: s.ID}
	err = rec.Record(ctx, &store.Interaction{
		Seq: 1, Route: "mock", Method: "POST", Path: "/mock/v1/chat/completions",
		UpstreamURL:     "http://127.0.0.1:9090/v1/chat/completions",
		RequestHeaders:  http.Header{"Authorization": {"[REDACTED]"}},
		RequestBody:     []byte(`{"model":"mock-gpt"}`),
		BodyHash:        "h",
		Status:          200,
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:    []byte(`{"reply":"hi"}`),
		StartedAt:       time.Now(),
		Duration:        5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func runCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return out.String(), errb.String(), code
}

func TestSessionsCommands(t *testing.T) {
	db := seedDB(t)

	out, stderr, code := runCLI(t, "sessions", "-db", db)
	if code != 0 || !strings.Contains(out, "demo") || !strings.Contains(out, "REQUESTS") {
		t.Fatalf("list: code %d\n%s%s", code, out, stderr)
	}

	// Flags after positional arguments must work too.
	out, stderr, code = runCLI(t, "sessions", "show", "1", "-db", db)
	if code != 0 || !strings.Contains(out, "/mock/v1/chat/completions") {
		t.Fatalf("show: code %d\n%s%s", code, out, stderr)
	}

	out, stderr, code = runCLI(t, "sessions", "show", "1", "1", "-db", db)
	if code != 0 || !strings.Contains(out, `"model": "mock-gpt"`) || !strings.Contains(out, "Authorization: [REDACTED]") {
		t.Fatalf("show seq: code %d\n%s%s", code, out, stderr)
	}

	if _, stderr, code = runCLI(t, "sessions", "show", "7", "-db", db); code == 0 || !strings.Contains(stderr, "not found") {
		t.Errorf("missing session: code %d %s", code, stderr)
	}
}

func TestSessionsMissingDB(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "none.db")
	_, stderr, code := runCLI(t, "sessions", "-db", missing)
	if code == 0 || !strings.Contains(stderr, "does not exist") {
		t.Errorf("code %d stderr %s", code, stderr)
	}
}

// Item 2: incomplete interactions are visible in both detail views.
func TestSessionsShowCompleteness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "afr.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "partial")
	rec := &store.SessionRecorder{Store: st, SessionID: s.ID}
	for i, reason := range []string{"", "client_disconnected"} {
		err := rec.Record(ctx, &store.Interaction{
			Seq: i + 1, Route: "mock", Method: "POST", Path: "/mock/v1/messages",
			RequestHeaders: http.Header{}, ResponseHeaders: http.Header{},
			Status: 200, Complete: reason == "", IncompleteReason: reason,
			StartedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	out, stderr, code := runCLI(t, "sessions", "show", "1", "-db", path)
	if code != 0 || !strings.Contains(out, "COMPLETE") || !strings.Contains(out, "no (client_disconnected)") {
		t.Fatalf("show: code %d\n%s%s", code, out, stderr)
	}
	out, stderr, code = runCLI(t, "sessions", "show", "1", "2", "-db", path)
	if code != 0 || !strings.Contains(out, "complete: false (client_disconnected)") {
		t.Fatalf("show seq: code %d\n%s%s", code, out, stderr)
	}
	out, _, _ = runCLI(t, "sessions", "show", "1", "1", "-db", path)
	if !strings.Contains(out, "complete: true") {
		t.Fatalf("show seq for a complete interaction:\n%s", out)
	}
}

func TestSessionsShowStreamTiming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "afr.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s, _ := st.CreateSession(ctx, "s")
	sr := &store.SessionRecorder{Store: st, SessionID: s.ID}
	base := func(seq int, streamed bool, body string) *store.Interaction {
		return &store.Interaction{Seq: seq, Route: "mock", Method: "POST", Path: "/mock/x",
			RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}, Status: 200,
			ResponseBody: []byte(body), Streamed: streamed, Complete: true, StartedAt: time.Now(), TTFBMs: -1}
	}
	paced := base(1, true, "aaabbbbc")
	paced.TTFBMs = 7
	paced.Chunks = []store.Chunk{{OffsetMs: 0, ByteOffset: 0, ByteLen: 3}, {OffsetMs: 100, ByteOffset: 3, ByteLen: 4}, {OffsetMs: 250, ByteOffset: 7, ByteLen: 1}}
	old := base(2, true, "data: x\n\n") // recorded before v3: no chunks
	plain := base(3, false, `{"ok":true}`)
	plain.TTFBMs = 2
	for _, ix := range []*store.Interaction{paced, old, plain} {
		if err := sr.Record(ctx, ix); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	out, stderr, code := runCLI(t, "sessions", "show", "1", "1", "-db", path)
	if code != 0 || !strings.Contains(out, "stream: 3 chunks, time to first byte 7ms, span 250ms") {
		t.Errorf("show 1 1: code %d\n%s%s", code, out, stderr)
	}
	out, _, _ = runCLI(t, "sessions", "show", "1", "2", "-db", path)
	if !strings.Contains(out, "stream: no chunk timing (recorded before schema v3)") {
		t.Errorf("show 1 2:\n%s", out)
	}
	out, _, _ = runCLI(t, "sessions", "show", "1", "3", "-db", path)
	if strings.Contains(out, "stream:") {
		t.Errorf("non-streamed interaction shows stream timing:\n%s", out)
	}
	out, _, _ = runCLI(t, "sessions", "show", "1", "-db", path)
	if strings.Contains(out, "chunk") || strings.Contains(out, "first byte") {
		t.Errorf("session listing gained stream timing:\n%s", out)
	}
}

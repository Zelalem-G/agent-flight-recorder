package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/proxy"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// TestRecordShutdownClosesSession runs `afr record` in-process, sends one
// request, then triggers the same shutdown path Ctrl+C does.
func TestRecordShutdownClosesSession(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{}))
	defer up.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "afr.yaml")
	dbPath := filepath.Join(dir, "afr.db")
	cfg := fmt.Sprintf("routes:\n  - name: mock\n    prefix: /mock\n    upstream: %s\n", up.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	orig := stopContext
	stopContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { stopContext = orig }()

	addr := freeAddr(t)
	done := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		done <- cmdRecord([]string{"-config", cfgPath, "-db", dbPath, "-listen", addr, "-session", "shutdown-test"}, logger)
	}()

	// Wait for the proxy to come up.
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err = http.Post("http://"+addr+"/mock/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"mock-gpt","messages":[{"role":"user","content":"hi"}]}`))
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("record returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("record did not shut down")
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sessions, err := st.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions", len(sessions))
	}
	s := sessions[0]
	if s.Name != "shutdown-test" || s.EndedAt == nil || s.Requests != 1 {
		t.Errorf("session = %+v (EndedAt nil: %t)", s, s.EndedAt == nil)
	}
}

func writeConfig(t *testing.T, dir, upstream string) string {
	t.Helper()
	p := filepath.Join(dir, "afr.yaml")
	cfg := fmt.Sprintf("routes:\n  - name: up\n    prefix: /up\n    upstream: %s\n", upstream)
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func withStop(t *testing.T) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	orig := stopContext
	stopContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	t.Cleanup(func() { stopContext = orig; cancel() })
	return cancel
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func sessionsIn(t *testing.T, dbPath string) []store.Session {
	t.Helper()
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ss, err := st.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

// Item 5: a port conflict must not leave an empty session behind.
func TestRecordPortConflictCreatesNoSession(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "afr.db")
	err = cmdRecord([]string{"-config", writeConfig(t, dir, "http://127.0.0.1:1"), "-db", dbPath,
		"-listen", busy.Addr().String()}, quiet())
	if err == nil {
		t.Fatal("expected a listen error")
	}
	if ss := sessionsIn(t, dbPath); len(ss) != 0 {
		t.Errorf("port conflict left %d session(s) behind: %+v", len(ss), ss)
	}
}

// Item 5: once created, the session is ended even if a later step fails.
func TestRecordEndsSessionWhenSetupFails(t *testing.T) {
	orig := newProxy
	newProxy = func([]config.Route, proxy.Options) (*proxy.Proxy, error) { return nil, errors.New("boom") }
	defer func() { newProxy = orig }()
	// If cmdRecord does not fail fast, stop it so the test fails instead of hanging.
	time.AfterFunc(2*time.Second, withStop(t))

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "afr.db")
	err := cmdRecord([]string{"-config", writeConfig(t, dir, "http://127.0.0.1:1"), "-db", dbPath,
		"-listen", freeAddr(t)}, quiet())
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("got %v", err)
	}
	ss := sessionsIn(t, dbPath)
	if len(ss) != 1 || ss[0].EndedAt == nil {
		t.Fatalf("session should exist and be ended: %+v", ss)
	}
}

// Item 6: a stream still running when shutdown's grace period ends is cut
// off, and its partial exchange is recorded (as incomplete) before the
// session is ended and the store closed.
func TestRecordShutdownRecordsCutOffStreams(t *testing.T) {
	quit := make(chan struct{})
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
			case <-quit:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer up.Close()
	defer close(quit) // runs first: lets up.Close return even if a handler outlived shutdown

	origGrace, origDrain := gracefulTimeout, drainTimeout
	gracefulTimeout, drainTimeout = 200*time.Millisecond, 5*time.Second
	defer func() { gracefulTimeout, drainTimeout = origGrace, origDrain }()
	cancel := withStop(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "afr.db")
	addr := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- cmdRecord([]string{"-config", writeConfig(t, dir, up.URL), "-db", dbPath, "-listen", addr}, quiet())
	}()

	var resp *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err = http.Get("http://" + addr + "/up/stream"); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	defer resp.Body.Close()
	go io.Copy(io.Discard, resp.Body) // keep reading, like a live agent

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("record returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("record did not shut down")
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ss, _ := st.ListSessions(context.Background())
	if len(ss) != 1 || ss[0].EndedAt == nil {
		t.Fatalf("session = %+v", ss)
	}
	ixs, _ := st.ListInteractions(context.Background(), ss[0].ID)
	if len(ixs) != 1 {
		t.Fatalf("got %d interactions, want the cut-off stream", len(ixs))
	}
	if ixs[0].Complete || ixs[0].IncompleteReason != proxy.ReasonShutdown || !strings.HasPrefix(string(ixs[0].ResponseBody), "data: 0") {
		t.Errorf("complete=%t reason=%q body=%q", ixs[0].Complete, ixs[0].IncompleteReason, ixs[0].ResponseBody)
	}
}

// Item 11: unsaved interactions produce a shutdown warning and show in
// `afr sessions`.
func TestRecordWarnsAboutUnsavedInteractions(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{}))
	defer up.Close()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "afr.db")

	// A database whose interaction inserts always fail.
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON interactions
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	cancel := withStop(t)
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	addr := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- cmdRecord([]string{"-config", writeConfig(t, dir, up.URL), "-db", dbPath, "-listen", addr}, logger)
	}()
	var resp *http.Response
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err = http.Get("http://" + addr + "/up/v1/models"); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("client got %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Item 14: each proxied line carries the session ID and the outcome.
	if !strings.Contains(logs.String(), "msg=proxied") || !regexp.MustCompile(`msg=proxied .*session_id=1 .*recorded=false`).MatchString(logs.String()) {
		t.Errorf("proxied log line lacks session_id/recorded:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "could not be saved") {
		t.Errorf("no shutdown warning in logs:\n%s", logs.String())
	}
	out, _, code := runCLI(t, "sessions", "-db", dbPath)
	if code != 0 || !strings.Contains(out, "UNSAVED") {
		t.Fatalf("sessions output:\n%s", out)
	}
	ss := sessionsIn(t, dbPath)
	if len(ss) != 1 || ss[0].RecordFailures != 1 {
		t.Errorf("sessions = %+v", ss)
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent log writes.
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

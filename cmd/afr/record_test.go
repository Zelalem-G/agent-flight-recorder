package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-flight-recorder/afr/internal/mock"
	"github.com/agent-flight-recorder/afr/internal/store"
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

package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-flight-recorder/afr/internal/match"
)

// buildV1 creates a database at schema v1 holding a few rows, the way a C2
// build of afr would have left it.
func buildV1(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrateTo(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO sessions (name, started_at, ended_at) VALUES ('old', '2026-12-01T10:00:00.000000000Z', '2026-12-01T10:05:00.000000000Z')`,
		`INSERT INTO interactions (session_id, seq, route, method, path, query, upstream_url, request_headers, request_body, body_hash, status, response_headers, response_body, streamed, error, started_at, duration_ms)
		 VALUES (1, 1, 'mock', 'POST', '/mock/v1/chat/completions', '', 'http://127.0.0.1:9090/v1/chat/completions', '{}', '{"model":"m"}', 'h1', 200, '{}', '{"ok":true}', 0, '', '2026-12-01T10:00:01.000000000Z', 5)`,
		`INSERT INTO interactions (session_id, seq, route, method, path, query, upstream_url, request_headers, request_body, body_hash, status, response_headers, response_body, streamed, error, started_at, duration_ms)
		 VALUES (1, 2, 'weather', 'GET', '/weather/data', 'appid=SECRET123&city=B', 'http://api.example.com/data?appid=SECRET123&city=B', '{}', NULL, 'h2', 200, '{}', '{"t":3}', 0, '', '2026-12-01T10:00:02.000000000Z', 7)`,
		`INSERT INTO interactions (session_id, seq, route, method, path, query, upstream_url, request_headers, request_body, body_hash, status, response_headers, response_body, streamed, error, started_at, duration_ms)
		 VALUES (1, 3, 'mock', 'GET', '/mock/v1/models', '', 'http://127.0.0.1:9090/v1/models', '{}', NULL, 'h3', 502, '{}', '{}', 0, 'dial tcp: connection refused', '2026-12-01T10:00:03.000000000Z', 1)`,
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
}

func TestMigrateV1ToV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	buildV1(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	var v int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 2 {
		t.Fatalf("version = %d, %v; want 2", v, err)
	}

	sess, err := st.GetSession(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Name != "old" || sess.Requests != 3 || sess.RecordFailures != 0 || sess.EndedAt == nil {
		t.Errorf("session after migration: %+v", sess)
	}

	ixs, err := st.ListInteractions(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ixs) != 3 {
		t.Fatalf("got %d interactions, want 3", len(ixs))
	}
	for _, ix := range ixs {
		want := match.Fingerprint(ix.Method, ix.Path, ix.Query, ix.RequestBody)
		if ix.Fingerprint == "" || ix.Fingerprint != want {
			t.Errorf("#%d fingerprint %q, want %q", ix.Seq, ix.Fingerprint, want)
		}
	}
	if string(ixs[0].RequestBody) != `{"model":"m"}` || string(ixs[0].ResponseBody) != `{"ok":true}` {
		t.Errorf("bodies did not survive: %+v", ixs[0])
	}
	if !ixs[0].Complete || !ixs[1].Complete {
		t.Error("rows without an error should be complete")
	}
	if ixs[2].Complete || ixs[2].IncompleteReason == "" {
		t.Errorf("row with a transport error should be incomplete: %+v", ixs[2])
	}

	// The v2 default secret list adds appid: old rows are re-redacted.
	for _, s := range []string{ixs[1].Query, ixs[1].UpstreamURL} {
		if strings.Contains(s, "SECRET123") || !strings.Contains(s, "city=B") {
			t.Errorf("appid not redacted by migration: %q", s)
		}
	}

	// The lookup index is keyed on the fingerprint; the old one is gone.
	var idx string
	if err := st.db.QueryRowContext(ctx,
		`SELECT group_concat(name) FROM sqlite_master WHERE type='index' AND tbl_name='interactions' AND name NOT LIKE 'sqlite_%'`).Scan(&idx); err != nil {
		t.Fatal(err)
	}
	if idx != "interactions_fingerprint" {
		t.Errorf("indexes = %q", idx)
	}
}

func TestMigrateFreshDatabaseReachesCurrentVersion(t *testing.T) {
	st, _ := openTemp(t)
	var v int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SchemaVersion {
		t.Fatalf("version = %d, %v", v, err)
	}
	if SchemaVersion != 2 {
		t.Fatalf("SchemaVersion = %d, want 2", SchemaVersion)
	}
}

package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// buildV2 creates a database at schema v2 holding a session with a plain and
// a streamed interaction, the way a C3 build of afr would have left it.
func buildV2(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrateTo(ctx, db, 2); err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO sessions (name, started_at, ended_at, record_failures) VALUES ('c3', '2026-12-10T10:00:00.000000000Z', '2026-12-10T10:05:00.000000000Z', 1)`,
		`INSERT INTO interactions (session_id, seq, route, method, path, query, upstream_url, request_headers, request_body, body_hash, fingerprint, status, response_headers, response_body, streamed, error, complete, incomplete_reason, started_at, duration_ms)
		 VALUES (1, 1, 'mock', 'POST', '/mock/v1/chat/completions', '', 'http://127.0.0.1:9090/v1/chat/completions', '{}', '{"model":"m"}', 'h1', 'fp1', 200, '{}', '{"ok":true}', 0, '', 1, '', '2026-12-10T10:00:01.000000000Z', 5)`,
		`INSERT INTO interactions (session_id, seq, route, method, path, query, upstream_url, request_headers, request_body, body_hash, fingerprint, status, response_headers, response_body, streamed, error, complete, incomplete_reason, started_at, duration_ms)
		 VALUES (1, 2, 'mock', 'POST', '/mock/v1/chat/completions', '', 'http://127.0.0.1:9090/v1/chat/completions', '{}', '{"stream":true}', 'h2', 'fp2', 200, '{"Content-Type":["text/event-stream"]}', 'data: a

data: [DONE]

', 1, '', 0, 'client_disconnected', '2026-12-10T10:00:02.000000000Z', 300)`,
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
}

func TestMigrateV2ToV3KeepsEveryRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	buildV2(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	var v int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 3 {
		t.Fatalf("version = %d, %v; want 3", v, err)
	}
	sess, err := st.GetSession(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Name != "c3" || sess.Requests != 2 || sess.RecordFailures != 1 || sess.EndedAt == nil {
		t.Errorf("session after migration: %+v", sess)
	}
	ixs, err := st.ListInteractions(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ixs) != 2 {
		t.Fatalf("got %d interactions, want 2", len(ixs))
	}
	if ixs[0].Fingerprint != "fp1" || string(ixs[0].ResponseBody) != `{"ok":true}` || !ixs[0].Complete {
		t.Errorf("#1 changed: %+v", ixs[0])
	}
	if ixs[1].Fingerprint != "fp2" || !ixs[1].Streamed || ixs[1].Complete || ixs[1].IncompleteReason != "client_disconnected" ||
		!strings.HasPrefix(string(ixs[1].ResponseBody), "data: a") {
		t.Errorf("#2 changed: %+v", ixs[1])
	}
	for _, ix := range ixs {
		if ix.TTFBMs != -1 {
			t.Errorf("#%d ttfb_ms = %d; nothing is backfilled, want -1", ix.Seq, ix.TTFBMs)
		}
	}
	// Nothing is backfilled: the old streamed recording has no chunks.
	got, err := st.GetInteraction(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Chunks) != 0 {
		t.Errorf("old recording got %d chunks", len(got.Chunks))
	}
}

func TestMigrateFreshDatabaseIsV3(t *testing.T) {
	if SchemaVersion != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", SchemaVersion)
	}
}

func streamed(seq int, body string, chunks ...Chunk) *Interaction {
	ix := sample(seq, 200)
	ix.Streamed = true
	ix.ResponseBody = []byte(body)
	ix.TTFBMs = 12
	ix.Chunks = chunks
	return ix
}

func TestChunksRoundTrip(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	sess, _ := st.CreateSession(ctx, "s")
	ix := streamed(1, "aaabbbbc",
		Chunk{OffsetMs: 0, ByteOffset: 0, ByteLen: 3},
		Chunk{OffsetMs: 100, ByteOffset: 3, ByteLen: 4},
		Chunk{OffsetMs: 205, ByteOffset: 7, ByteLen: 1})
	ix.SessionID = sess.ID
	if err := st.RecordInteraction(ctx, ix); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetInteraction(ctx, sess.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.TTFBMs != 12 {
		t.Errorf("ttfb = %d", got.TTFBMs)
	}
	if len(got.Chunks) != 3 || got.Chunks[1] != ix.Chunks[1] || got.Chunks[2].OffsetMs != 205 {
		t.Errorf("chunks = %+v", got.Chunks)
	}
	byID, err := st.Chunks(ctx, got.ID)
	if err != nil || len(byID) != 3 {
		t.Errorf("Chunks(id) = %+v, %v", byID, err)
	}
	// Deleting the interaction deletes its chunks.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM interactions WHERE id = ?`, got.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stream_chunks`).Scan(&n)
	if n != 0 {
		t.Errorf("%d chunks outlived their interaction", n)
	}
}

func TestChunksMustTileTheBody(t *testing.T) {
	cases := map[string][]Chunk{
		"gap":            {{0, 0, 2}, {10, 3, 5}},
		"overlap":        {{0, 0, 4}, {10, 3, 5}},
		"short":          {{0, 0, 3}, {10, 3, 4}},
		"past end":       {{0, 0, 3}, {10, 3, 6}},
		"empty chunk":    {{0, 0, 0}, {0, 0, 8}},
		"time goes back": {{50, 0, 3}, {10, 3, 5}},
	}
	for name, chunks := range cases {
		if err := ValidateChunks(chunks, 8); err == nil {
			t.Errorf("%s: accepted %+v", name, chunks)
		}
	}
	if err := ValidateChunks([]Chunk{{0, 0, 3}, {0, 3, 5}}, 8); err != nil {
		t.Errorf("valid chunks rejected: %v", err)
	}
	if err := ValidateChunks(nil, 8); err != nil {
		t.Errorf("no chunks rejected: %v", err)
	}
}

// An interaction never exists with only some of its chunks.
func TestInteractionAndChunksAreOneTransaction(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	sess, _ := st.CreateSession(ctx, "s")
	if _, err := st.db.ExecContext(ctx, `
		CREATE TRIGGER fail_second_chunk BEFORE INSERT ON stream_chunks WHEN NEW.idx = 1
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	ix := streamed(1, "aaabbbbc", Chunk{0, 0, 3}, Chunk{100, 3, 5})
	ix.SessionID = sess.ID
	if err := st.RecordInteraction(ctx, ix); err == nil {
		t.Fatal("record succeeded despite a failing chunk insert")
	}
	var nIx, nCh int
	st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM interactions`).Scan(&nIx)
	st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stream_chunks`).Scan(&nCh)
	if nIx != 0 || nCh != 0 {
		t.Errorf("after a failed record: %d interactions, %d chunks; want none", nIx, nCh)
	}

	// Invalid chunks are rejected before anything is written.
	bad := streamed(2, "aaabbbbc", Chunk{0, 0, 3})
	bad.SessionID = sess.ID
	if err := st.RecordInteraction(ctx, bad); err == nil {
		t.Error("chunks that do not cover the body were accepted")
	}
}

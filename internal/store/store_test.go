package store

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "afr.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func sample(seq, status int) *Interaction {
	return &Interaction{
		Seq: seq, Route: "mock", Method: "POST", Path: "/mock/v1/chat/completions",
		UpstreamURL:     "http://127.0.0.1:9090/v1/chat/completions",
		RequestHeaders:  http.Header{"Content-Type": {"application/json"}},
		RequestBody:     []byte(`{"a":1}`),
		BodyHash:        "abc",
		Status:          status,
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:    []byte(`{"ok":true}`),
		StartedAt:       time.Now(),
		Duration:        42 * time.Millisecond,
	}
}

func TestSessionLifecycle(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()

	s, err := st.CreateSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name == "" {
		t.Error("expected a default name")
	}
	rec := &SessionRecorder{Store: st, SessionID: s.ID}
	for i, status := range []int{200, 200, 500} {
		if err := rec.Record(ctx, sample(i+1, status)); err != nil {
			t.Fatal(err)
		}
	}
	errIx := sample(4, 502)
	errIx.Error = "connection refused"
	if err := rec.Record(ctx, errIx); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Requests != 4 || got.Errors != 2 || got.EndedAt != nil {
		t.Errorf("before end: %+v", got)
	}
	if err := st.EndSession(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetSession(ctx, s.ID)
	if got.EndedAt == nil {
		t.Error("EndedAt not set")
	}
}

func TestLastActivityUsesLatestInteraction(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "la")
	rec := &SessionRecorder{Store: st, SessionID: s.ID}

	// Whole second vs. fractional second: the case RFC3339Nano text mis-sorts.
	base := time.Date(2030, 1, 1, 0, 0, 5, 0, time.UTC)
	early, late := sample(1, 200), sample(2, 200)
	early.StartedAt = base
	late.StartedAt = base.Add(100 * time.Millisecond)
	for _, ix := range []*Interaction{late, early} {
		if err := rec.Record(ctx, ix); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := st.GetSession(ctx, s.ID)
	if !got.LastActivity.Equal(late.StartedAt) {
		t.Errorf("LastActivity = %s, want %s", got.LastActivity, late.StartedAt)
	}
}

func TestInteractionRoundTrip(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "rt")

	in := sample(1, 200)
	in.SessionID = s.ID
	in.Streamed = true
	in.Query = "x=1"
	if err := st.RecordInteraction(ctx, in); err != nil {
		t.Fatal(err)
	}
	out, err := st.GetInteraction(ctx, s.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.Method != in.Method || out.Path != in.Path || out.Query != "x=1" || !out.Streamed ||
		string(out.RequestBody) != string(in.RequestBody) || string(out.ResponseBody) != string(in.ResponseBody) ||
		out.RequestHeaders.Get("Content-Type") != "application/json" || out.Duration != in.Duration ||
		!out.StartedAt.Equal(in.StartedAt) {
		t.Errorf("round trip mismatch:\n in  %+v\n out %+v", in, out)
	}
}

func TestDuplicateSeqRejected(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "dup")
	rec := &SessionRecorder{Store: st, SessionID: s.ID}
	if err := rec.Record(ctx, sample(1, 200)); err != nil {
		t.Fatal(err)
	}
	if err := rec.Record(ctx, sample(1, 200)); err == nil {
		t.Error("duplicate (session, seq) should fail")
	}
}

func TestNotFound(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	if _, err := st.GetSession(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetSession: %v", err)
	}
	if _, err := st.GetInteraction(ctx, 99, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetInteraction: %v", err)
	}
}

func TestListSessionsNewestFirst(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	for _, n := range []string{"a", "b", "c"} {
		if _, err := st.CreateSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	all, err := st.ListSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Name != "c" || all[2].Name != "a" {
		t.Errorf("got %+v", all)
	}
}

func TestReopenKeepsDataAndSchema(t *testing.T) {
	st, path := openTemp(t)
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "persist")
	st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.GetSession(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	st, path := openTemp(t)
	if _, err := st.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(path); err == nil {
		t.Error("opening a newer schema should fail")
	}
}

// breakInserts makes every interaction insert fail, like a full disk would.
func breakInserts(t *testing.T, st *Store) {
	t.Helper()
	if _, err := st.db.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON interactions
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatal(err)
	}
}

// Item 11: failed writes are counted and the count is kept on the session.
func TestSessionRecorderCountsFailures(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	s, _ := st.CreateSession(ctx, "lossy")
	rec := &SessionRecorder{Store: st, SessionID: s.ID}
	breakInserts(t, st)

	for i := 1; i <= 2; i++ {
		if err := rec.Record(ctx, sample(i, 200)); err == nil {
			t.Fatal("expected the insert to fail")
		}
	}
	if rec.Failures() != 2 {
		t.Errorf("Failures() = %d, want 2", rec.Failures())
	}
	// Persisted right away, so a killed process still shows the loss.
	got, _ := st.GetSession(ctx, s.ID)
	if got.RecordFailures != 2 {
		t.Errorf("RecordFailures before End = %d", got.RecordFailures)
	}
	if err := rec.End(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetSession(ctx, s.ID)
	if got.RecordFailures != 2 || got.EndedAt == nil {
		t.Errorf("after End: %+v", got)
	}
}

// FULL waits for the disk on every recording, which costs milliseconds each.
// NORMAL needs WAL: without it, a power cut could damage the file.
func TestRecordingDoesNotWaitForTheDisk(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "afr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var journal string
	var synchronous int
	if err := st.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" || synchronous != 1 {
		t.Errorf("journal_mode %s, synchronous %d; want wal and 1 (NORMAL)", journal, synchronous)
	}
}

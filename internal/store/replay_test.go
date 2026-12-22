package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedReplay creates a database with one session holding the given
// interactions, closes it, and returns its path and the session ID.
func seedReplay(t *testing.T, name string, ixs ...*Interaction) (string, int64) {
	t.Helper()
	st, path := openTemp(t)
	ctx := context.Background()
	s, err := st.CreateSession(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	rec := &SessionRecorder{Store: st, SessionID: s.ID}
	for _, ix := range ixs {
		if err := rec.Record(ctx, ix); err != nil {
			t.Fatal(err)
		}
	}
	if err := rec.End(ctx); err != nil {
		t.Fatal(err)
	}
	st.Close()
	return path, s.ID
}

func withFP(ix *Interaction, fp string, complete bool) *Interaction {
	ix.Fingerprint = fp
	ix.Complete = complete
	if !complete {
		ix.IncompleteReason = "truncated"
	}
	return ix
}

func TestOpenReadOnlyNeverWrites(t *testing.T) {
	path, _ := seedReplay(t, "ro", withFP(sample(1, 200), "fp", true))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	st, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, "nope"); err == nil {
		t.Error("CreateSession succeeded on a read-only store")
	}
	if _, err := st.ListSessions(ctx); err != nil {
		t.Errorf("reads must work: %v", err)
	}
	st.Close()

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the database file changed after a read-only open")
	}
}

func TestOpenReadOnlyDoesNotCreateOrMigrate(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, err := OpenReadOnly(missing); err == nil {
		t.Error("opening a missing database read-only should fail")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("read-only open created %s", missing)
	}

	// A v1 database must be rejected rather than migrated.
	old := filepath.Join(t.TempDir(), "old.db")
	db, err := openDB(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateTo(context.Background(), db, 1); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = OpenReadOnly(old)
	if err == nil || !strings.Contains(err.Error(), "schema v1") {
		t.Fatalf("got %v, want a schema version error", err)
	}
}

func TestReplayIndexSkipsIncompleteAndEmptyFingerprints(t *testing.T) {
	path, id := seedReplay(t, "idx",
		withFP(sample(1, 200), "B", true),
		withFP(sample(2, 200), "A", true),
		withFP(sample(3, 200), "A", false), // incomplete: never a candidate
		withFP(sample(4, 200), "", true),   // empty fingerprint: never a candidate
		withFP(sample(5, 200), "A", true),
		withFP(sample(6, 200), "C", false), // the only "C", and incomplete
	)
	st, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	idx, err := st.ReplayIndex(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := idx[""]; ok {
		t.Error("index has an entry for the empty fingerprint")
	}
	if _, ok := idx["C"]; ok {
		t.Error("index has an entry for an incomplete-only fingerprint")
	}
	seqs := func(fp string) []int {
		var out []int
		for _, ixID := range idx[fp] {
			ix, err := st.InteractionByID(ctx, ixID)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, ix.Seq)
		}
		return out
	}
	if got := seqs("A"); len(got) != 2 || got[0] != 2 || got[1] != 5 {
		t.Errorf("A -> seqs %v, want [2 5]", got)
	}
	if got := seqs("B"); len(got) != 1 || got[0] != 1 {
		t.Errorf("B -> seqs %v, want [1]", got)
	}
	if len(idx) != 2 {
		t.Errorf("index = %v", idx)
	}
}

func TestInteractionByIDNotFound(t *testing.T) {
	st, _ := openTemp(t)
	if _, err := st.InteractionByID(context.Background(), 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestFindSessions(t *testing.T) {
	st, _ := openTemp(t)
	ctx := context.Background()
	a, _ := st.CreateSession(ctx, "demo")
	b, _ := st.CreateSession(ctx, "demo")
	c, _ := st.CreateSession(ctx, "other")
	// A session whose name looks like another session's ID.
	d, _ := st.CreateSession(ctx, "1")

	got, err := st.SessionsByName(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != b.ID || got[1].ID != a.ID {
		t.Errorf("demo -> %+v", got)
	}
	got, _ = st.SessionsByName(ctx, "other")
	if len(got) != 1 || got[0].ID != c.ID {
		t.Errorf("other -> %+v", got)
	}
	got, _ = st.SessionsByName(ctx, "1")
	if len(got) != 1 || got[0].ID != d.ID {
		t.Errorf("1 -> %+v", got)
	}
	got, _ = st.SessionsByName(ctx, "missing")
	if len(got) != 0 {
		t.Errorf("missing -> %+v", got)
	}
}

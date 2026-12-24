package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Zelalem-G/agent-flight-recorder/internal/diff"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// missOf sends one request that must miss, and returns the message and
// divergence in the 404 body, and everything logged.
func missOf(t *testing.T, st *store.Store, id int64, method, target, body string) (string, Divergence, string, *Handler) {
	t.Helper()
	var logs syncBuf
	srv, h := newServer(t, st, id, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	r := do(t, srv, method, target, body)
	assertMiss(t, r)
	var e struct {
		Error struct {
			Type, Message string
			Divergence    Divergence
		}
	}
	if err := json.Unmarshal([]byte(r.body), &e); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	if e.Error.Type != "afr_replay_miss" {
		t.Errorf("type = %q", e.Error.Type)
	}
	return e.Error.Message, e.Error.Divergence, logs.String(), h
}

func wantAll(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, got)
		}
	}
}

const chatPath = "/up/v1/chat"

func TestMissNamesTheChangedField(t *testing.T) {
	st, id := seed(t,
		ok("POST", chatPath, `{"model":"m","messages":[{"role":"user","content":"say hello"}]}`, "RECORDED-ANSWER"),
		ok("GET", "/up/v1/models", "", "models"))
	msg, d, logs, h := missOf(t, st, id, "POST", chatPath, `{"model":"m","messages":[{"role":"user","content":"say goodbye"}]}`)

	if d.Reason != ReasonRequestChanged || d.NearestSeq != 1 || d.Candidates != 1 || d.Compared != 1 || d.DifferenceCount != 1 {
		t.Errorf("divergence %+v", d)
	}
	want := diff.Difference{Part: diff.PartBody, Path: "messages[0].content", Kind: diff.Changed, Old: `"say hello"`, New: `"say goodbye"`}
	if len(d.Differences) != 1 || d.Differences[0] != want {
		t.Errorf("differences %+v", d.Differences)
	}
	wantAll(t, "message", msg, "seq 1", `messages[0].content changed: recorded "say hello", received "say goodbye"`)
	wantAll(t, "log", logs, "nearest_seq=1", "candidates=1", "messages[0].content", "say hello", "say goodbye")
	misses := h.Misses()
	if len(misses) != 1 {
		t.Fatalf("misses: %+v", misses)
	}
	wantAll(t, "summary", misses[0].Summary(), "POST "+chatPath, "messages[0].content changed", "seq 1")

	// The nearest recording is an explanation, never an answer.
	if strings.Contains(msg+logs, "RECORDED-ANSWER") {
		t.Error("the nearest recording's response leaked")
	}
	if s := h.Stats(); s.Hits != 0 || s.Unused != 2 {
		t.Errorf("the nearest recording was consumed: %+v", s)
	}
}

func TestMissWithoutCandidateIsNotAFieldChange(t *testing.T) {
	incomplete := ok("POST", "/up/only-incomplete", `{"q":1}`, "x")
	incomplete.complete = false
	st, id := seed(t, ok("POST", chatPath, `{"q":1}`, "x"), incomplete)
	for _, c := range []struct{ method, target string }{
		{"POST", "/up/v1/other"}, {"PUT", chatPath}, {"POST", "/up/only-incomplete"},
	} {
		msg, d, logs, h := missOf(t, st, id, c.method, c.target, `{"q":1}`)
		if d.Reason != ReasonNoCandidate || d.NearestSeq != 0 || d.Candidates != 0 || len(d.Differences) != 0 {
			t.Errorf("%s %s: %+v", c.method, c.target, d)
		}
		headline := "No recording for " + c.method + " " + c.target
		wantAll(t, "message", msg, headline)
		wantAll(t, "log", logs, headline)
		wantAll(t, "summary", h.Misses()[0].Summary(), c.method+" "+c.target+": no recording")
		if strings.Contains(msg+logs, "changed") {
			t.Errorf("reported as a change:\n%s\n%s", msg, logs)
		}
	}
	msg, _, _, _ := missOf(t, st, id, "POST", "/up/only-incomplete", `{}`)
	wantAll(t, "message", msg, "1 incomplete recording")
}

func TestNearestIsFewestDifferencesThenLowestSeq(t *testing.T) {
	st, id := seed(t,
		ok("POST", chatPath, `{"a":0,"b":0,"c":1}`, "x"), // 2 differences
		ok("POST", chatPath, `{"a":1,"b":0,"c":1}`, "x"), // 1
		ok("POST", chatPath, `{"a":0,"b":1,"c":1}`, "x"), // 1
	)
	_, d, _, _ := missOf(t, st, id, "POST", chatPath, `{"a":1,"b":1,"c":1}`)
	if d.NearestSeq != 2 || d.DifferenceCount != 1 || d.Candidates != 3 || d.Differences[0].Path != "b" {
		t.Errorf("%+v", d)
	}
}

// Every extra array item counts, so a changed later turn is compared with
// the recording of that turn, not with a shorter, earlier one.
func TestNearestInAGrowingConversation(t *testing.T) {
	st, id := seed(t,
		ok("POST", chatPath, `{"m":["hi"]}`, "x"),
		ok("POST", chatPath, `{"m":["hi","hello","weather?"]}`, "x"),
	)
	_, d, _, _ := missOf(t, st, id, "POST", chatPath, `{"m":["hi","hello","news?"]}`)
	if d.NearestSeq != 2 || d.Differences[0].Path != "m[2]" {
		t.Errorf("%+v", d)
	}
}

func TestMissOnNonJSONBody(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, "plain text", "x"))
	msg, d, _, h := missOf(t, st, id, "POST", chatPath, "other text!")
	if len(d.Differences) != 1 || d.Differences[0].Kind != diff.BodyDiffers {
		t.Errorf("%+v", d)
	}
	wantAll(t, "message", msg, "body differs", "recorded 10 bytes", "received 11 bytes")
	wantAll(t, "summary", h.Misses()[0].Summary(), "body differs")
}

// "The whole body differs" is one entry in the list but says nothing, so a
// recording that can be compared by field is nearer.
func TestIncomparableBodyIsNeverNearerThanJSON(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, "plain", "x"), ok("POST", chatPath, `{"a":1,"b":1}`, "x"))
	_, d, _, _ := missOf(t, st, id, "POST", chatPath, `{"a":2,"b":2}`)
	if d.NearestSeq != 2 || d.DifferenceCount != 2 {
		t.Errorf("%+v", d)
	}
}

func TestIncompleteRecordingIsNeverNearest(t *testing.T) {
	cut := ok("POST", chatPath, `{"a":1,"b":1}`, "x")
	cut.complete = false
	st, id := seed(t, cut, ok("POST", chatPath, `{"a":9,"b":9}`, "x"))
	_, d, _, _ := missOf(t, st, id, "POST", chatPath, `{"a":1,"b":2}`)
	if d.NearestSeq != 2 || d.Candidates != 1 {
		t.Errorf("%+v", d)
	}
}

func TestQueryDifferenceIsNamedWithoutValues(t *testing.T) {
	st, id := seed(t, ok("GET", "/up/search?q=OLDVALUE&key=k1", "", "x"))
	msg, d, logs, _ := missOf(t, st, id, "GET", "/up/search?q=NEWVALUE&key=k2", "")
	if d.DifferenceCount != 1 || d.Differences[0].Part != diff.PartQuery || d.Differences[0].Path != "q" {
		t.Errorf("%+v", d)
	}
	wantAll(t, "message", msg, "query parameter q changed")
	for _, v := range []string{"OLDVALUE", "NEWVALUE", "k1", "k2"} {
		if strings.Contains(msg+logs+fmt.Sprint(d), v) {
			t.Errorf("query value %q leaked", v)
		}
	}
}

func TestUsedUpRecordingIsNotAFieldChange(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, `{"q":1}`, "x"))
	var logs syncBuf
	srv, h := newServer(t, st, id, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	assertHit(t, do(t, srv, "POST", chatPath, `{"q":1}`), "x")
	r := do(t, srv, "POST", chatPath, `{"q":1}`)
	assertMiss(t, r)
	wantAll(t, "body", r.body, ReasonUsedUp, "already served")
	wantAll(t, "summary", h.Misses()[0].Summary(), "already served")
	if strings.Contains(r.body, "changed") {
		t.Errorf("reported as a change: %s", r.body)
	}
}

func TestCandidatesAreCappedByBodyLength(t *testing.T) {
	var recs []rec
	for i := range 60 { // body length grows with seq
		recs = append(recs, ok("POST", chatPath, fmt.Sprintf(`{"q":"%s"}`, strings.Repeat("x", 10*i)), "x"))
	}
	st, id := seed(t, recs...)
	msg, d, logs, _ := missOf(t, st, id, "POST", chatPath, fmt.Sprintf(`{"q":"%s"}`, strings.Repeat("y", 590)))
	if d.Candidates != 60 || d.Compared != 50 || d.NearestSeq != 11 {
		t.Errorf("candidates %d, compared %d, nearest %d; want 60, 50, 11", d.Candidates, d.Compared, d.NearestSeq)
	}
	for _, s := range []string{msg, logs} {
		wantAll(t, "report", s, "50 of 60", "closest in body length")
	}
}

func TestReplyIsCompactAndLogIsFull(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, `{"a":1,"b":1,"c":1,"d":1,"e":1}`, "x"))
	msg, d, logs, h := missOf(t, st, id, "POST", chatPath, `{"a":2,"b":2,"c":2,"d":2,"e":2}`)
	if d.DifferenceCount != 5 || len(d.Differences) != 3 {
		t.Errorf("404 body: count %d, listed %d; want 5 and 3", d.DifferenceCount, len(d.Differences))
	}
	wantAll(t, "message", msg, "5 differences", "2 more")
	if n := strings.Count(logs, `msg="replay difference"`); n != 5 {
		t.Errorf("log has %d difference lines, want 5:\n%s", n, logs)
	}
	if n := len(h.Misses()[0].Divergence.Differences); n != 5 {
		t.Errorf("Misses keeps %d differences, want 5", n)
	}
}

// An SDK that retries, or an agent that loops, must not flood the summary.
func TestRepeatedMissIsOneSummaryLine(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, `{"q":1}`, "x"))
	srv, h := newServer(t, st, id, Options{})
	for _, b := range []string{`{"q":2}`, `{"q":2}`, `{"q":3}`, `{"q":2}`} {
		do(t, srv, "POST", chatPath, b)
	}
	m := h.Misses()
	if len(m) != 2 || m[0].Count != 3 || m[1].Count != 1 {
		t.Fatalf("%+v", m)
	}
	wantAll(t, "summary", m[0].Summary(), "(3 times)")
}

// A report that cannot be built must not change the answer.
func TestMissSurvivesAFailedComparison(t *testing.T) {
	st, id := seed(t, ok("POST", chatPath, `{"q":1}`, "x"))
	srv, _ := newServer(t, st, id, Options{})
	st.Close()
	r := do(t, srv, "POST", chatPath, `{"q":2}`)
	assertMiss(t, r)
	wantAll(t, "body", r.body, ReasonNotCompared)
}

func TestStoreCandidates(t *testing.T) {
	st, id := seed(t, ok("POST", "/p", "1234567", ""), ok("POST", "/p", "123", ""), ok("POST", "/p", "12345", ""), ok("GET", "/p", "1", ""))
	c, err := st.FindCandidates(context.Background(), id, "POST", "/p", 4, 2)
	if err != nil {
		t.Fatal(err)
	}
	if c.Total != 3 || len(c.IDs) != 2 || c.IDs[0] != 2 || c.IDs[1] != 3 {
		t.Errorf("%+v", c)
	}
}

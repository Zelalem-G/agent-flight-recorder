package replay

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
)

func paths(t *testing.T, list ...string) match.Paths {
	t.Helper()
	p, err := match.ParsePaths(list)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The main use: a request ID in the body makes every replay miss; the report
// names it; ignoring it fixes the replay of the same, unchanged recording.
func TestIgnoredRequestPathHitsWithoutReRecording(t *testing.T) {
	req := func(id, q string) string { return fmt.Sprintf(`{"metadata":{"request_id":%q},"q":%q}`, id, q) }
	st, id := seed(t, ok("POST", chatPath, req("r1", "a"), "first"), ok("POST", chatPath, req("r2", "a"), "second"), ok("POST", chatPath, req("r3", "b"), "b"))

	_, d, _, _ := missOf(t, st, id, "POST", chatPath, req("new", "b"))
	if d.NearestSeq != 3 || d.Differences[0].Path != "metadata.request_id" {
		t.Fatalf("the report should name the volatile field: %+v", d)
	}

	srv, h := newServer(t, st, id, Options{IgnoreRequestPaths: paths(t, "metadata.request_id")})
	// Requests that are now the same are served in seq order.
	assertHit(t, do(t, srv, "POST", chatPath, req("x", "a")), "first")
	assertHit(t, do(t, srv, "POST", chatPath, req("y", "a")), "second")
	assertHit(t, do(t, srv, "POST", chatPath, `{"metadata":{},"q":"b"}`), "b") // absent is fine too
	assertMiss(t, do(t, srv, "POST", chatPath, req("z", "a")))                 // each recording is still used once
	assertMiss(t, do(t, srv, "POST", chatPath, req("z", "c")))                 // everything else still counts
	m := h.Misses()
	if len(m) != 2 || m[0].Divergence.Reason != ReasonUsedUp {
		t.Fatalf("%+v", m)
	}
	if d := m[1].Divergence; d.DifferenceCount != 1 || d.Differences[0].Path != "q" || d.Ignored != 1 {
		t.Errorf("ignored fields should be counted, not listed: %+v", d)
	}
}

func TestIgnoreListKeepsTheOtherRules(t *testing.T) {
	cut := ok("POST", chatPath, `{"id":1}`, "cut")
	cut.complete = false
	st, id := seed(t, cut, ok("POST", chatPath+"?v=1", `{"id":1}`, "v1"), ok("POST", chatPath, "id=1", "text"))
	srv, h := newServer(t, st, id, Options{IgnoreRequestPaths: paths(t, "id")})
	if h.Interactions() != 2 {
		t.Errorf("replayable = %d, want 2: incomplete recordings stay out", h.Interactions())
	}
	assertMiss(t, do(t, srv, "POST", chatPath, `{"id":2}`))
	assertHit(t, do(t, srv, "POST", chatPath+"?v=1", `{"id":2}`), "v1")
	assertMiss(t, do(t, srv, "POST", chatPath, "id=2")) // not JSON: byte for byte
	assertHit(t, do(t, srv, "POST", chatPath, "id=1"), "text")
}

// With HideValues, nothing of the request or the recording appears in the
// log, the 404 body or the summary, whatever kind of difference it is.
func TestHideValues(t *testing.T) {
	st, id := seed(t,
		ok("POST", chatPath, `{"m":["TOPSECRET one","TOPSECRET two"],"gone":"TOPSECRET","t":1,"n":424242}`, "TOPSECRET answer"),
		ok("POST", "/up/text", "TOPSECRET plain", "x"))
	var logs syncBuf
	srv, h := newServer(t, st, id, Options{HideValues: true, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	all := ""
	for _, r := range []result{
		do(t, srv, "POST", chatPath+"?q=TOPSECRET", `{"m":["TOPSECRET three"],"added":{"x":"TOPSECRET"},"t":"TOPSECRET","n":434343}`),
		do(t, srv, "POST", "/up/text", "TOPSECRET other"),
		do(t, srv, "POST", "/up/unknown", "TOPSECRET"),
	} {
		assertMiss(t, r)
		all += r.body
	}
	for _, m := range h.Misses() {
		all += fmt.Sprintf("%s %+v", m.Summary(), m)
	}
	all += logs.String()
	for _, v := range []string{"TOPSECRET", "424242", "434343", "three"} {
		if strings.Contains(all, v) {
			t.Errorf("%q leaked:\n%s", v, all)
		}
	}
	wantAll(t, "report", all, "where=m[0] kind=changed", "[13 characters, sha256 ", "added", "gone removed", "where=t kind=type_changed", "[1 character, sha256 ")
}

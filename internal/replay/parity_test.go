package replay

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/proxy"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// Item 3: replay computes the fingerprint exactly as recording does. Tricky
// requests are recorded through the real proxy, then replayed spelled
// differently but equivalently; every one must hit. The fake upstream must
// see the recordings only, never the replay.
func TestReplayFingerprintMatchesRecording(t *testing.T) {
	var upstreamHits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "reply for "+r.Method+" "+r.URL.EscapedPath())
	}))
	defer up.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "afr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sess, _ := st.CreateSession(ctx, "parity")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	extraParams := []string{"sig"}
	p, err := proxy.New([]config.Route{{Name: "up", Prefix: "/up", Upstream: up.URL}}, proxy.Options{
		Logger: quiet, Recorder: &store.SessionRecorder{Store: st, SessionID: sess.ID},
		SecretQueryParams: extraParams,
	})
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(p)
	defer rs.Close()

	type pair struct{ method, recorded, replayed, recBody, repBody string }
	cases := []pair{
		{"GET", "/up/files/a%2Fb", "/up/files/a%2Fb", "", ""},
		{"GET", "/up/q?b=2&a=x+y&key=sk-old", "/up/q?key=sk-new&a=x%20y&b=2", "", ""},
		{"GET", "/up/custom?sig=one&z=1", "/up/custom?z=1&sig=two", "", ""},
		{"POST", "/up/v1/chat", "/up/v1/chat", `{"b":1,"a":[1,2]}`, "{\n  \"a\": [1, 2],\n  \"b\": 1\n}"},
		{"DELETE", "/up/thing/1", "/up/thing/1", "", ""},
	}
	want := map[int]string{}
	for i, c := range cases {
		req, _ := http.NewRequest(c.method, rs.URL+c.recorded, strings.NewReader(c.recBody))
		req.Header.Set("Authorization", "Bearer sk-live")
		resp, err := rs.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want[i] = string(b)
	}
	rs.Close() // the handler returns only after recording
	recorded := upstreamHits.Load()

	srv, h := newServer(t, st, sess.ID, Options{SecretQueryParams: extraParams})
	for i, c := range cases {
		assertHit(t, do(t, srv, c.method, c.replayed, c.repBody), want[i])
	}
	if s := h.Stats(); s.Misses != 0 || s.Unused != 0 {
		t.Errorf("stats %+v", s)
	}
	if n := upstreamHits.Load() - recorded; n != 0 {
		t.Errorf("replay contacted the upstream %d time(s)", n)
	}
}

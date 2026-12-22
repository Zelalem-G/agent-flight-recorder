package main

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// timedSend sends c and returns the body and how long the whole body took.
func timedSend(t *testing.T, addr string, c call) (reply, time.Duration) {
	t.Helper()
	start := time.Now()
	r := send(t, addr, c)
	return r, time.Since(start)
}

// C4: record a stream with 100 ms between chunks, then replay it with
// -timing original (paced like the recording) and -timing fast (at once).
// The bytes are identical every time.
func TestReplayTimingOriginalAndFast(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{ChunkDelay: 100 * time.Millisecond}))
	defer up.Close()
	dir := t.TempDir()
	cfgPath := writeConfig(t, dir, up.URL)
	dbPath := filepath.Join(dir, "afr.db")

	stream := call{"POST", "/up/v1/chat/completions",
		`{"model":"mock-gpt","stream":true,"messages":[{"role":"user","content":"pace me"}]}`, false}
	plain := call{"POST", "/up/v1/chat/completions",
		`{"model":"mock-gpt","messages":[{"role":"user","content":"plain"}]}`, false}
	recorded := recordSession(t, cfgPath, dbPath, "paced", []call{stream, plain, stream, plain})

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := st.GetInteraction(t.Context(), 1, 1)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(ix.Chunks) < 3 {
		t.Fatalf("recorded %d chunks, want at least 3", len(ix.Chunks))
	}
	span := time.Duration(ix.Chunks[len(ix.Chunks)-1].OffsetMs) * time.Millisecond
	if span < 200*time.Millisecond {
		t.Fatalf("recorded span %v is too short to compare", span)
	}

	durations := map[string]time.Duration{}
	for _, timing := range []string{"original", "fast"} {
		addr, stop := runReplay(t, "-config", cfgPath, "-db", dbPath, "-session", "paced", "-timing", timing)
		waitHealthy(t, addr)
		got, took := timedSend(t, addr, stream)
		if !bytes.Equal(got.body, recorded[0].body) {
			t.Errorf("%s: replayed stream differs from the recording", timing)
		}
		durations[timing] = took
		gotPlain, tookPlain := timedSend(t, addr, plain)
		if !bytes.Equal(gotPlain.body, recorded[1].body) || tookPlain > 150*time.Millisecond {
			t.Errorf("%s: non-streamed replay took %v, bytes equal %t", timing, tookPlain, bytes.Equal(gotPlain.body, recorded[1].body))
		}
		// Two recordings left unused is not a miss: exit 0.
		if code, _, stderr := stop(); code != 0 {
			t.Errorf("%s: exit %d\n%s", timing, code, stderr)
		}
	}
	if o := durations["original"]; o < span-20*time.Millisecond || o > span+500*time.Millisecond {
		t.Errorf("original took %v, recorded span %v", o, span)
	}
	if f := durations["fast"]; f > span/2 {
		t.Errorf("fast took %v, want far quicker than the %v span", f, span)
	}
}

func TestReplayRejectsUnknownTiming(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"replay", "-session", "x", "-db", filepath.Join(t.TempDir(), "none.db"), "-timing", "slow"}, &out, &errb)
	if code == 0 || !strings.Contains(errb.String(), `invalid timing "slow": use fast or original`) {
		t.Errorf("exit %d, stderr:\n%s", code, errb.String())
	}
}

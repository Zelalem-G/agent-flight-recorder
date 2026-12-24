package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
)

const agentScript = "../../examples/agent-python/agent.py"

// findPython looks for a Python with the openai package, once: importing it
// takes seconds on some machines.
var findPython = sync.OnceValue(func() string {
	for _, name := range []string{os.Getenv("AFR_PYTHON"), "python3", "python"} {
		if name != "" && exec.Command(name, "-c", "import openai").Run() == nil {
			return name
		}
	}
	return ""
})

// agentPython returns a Python that can run the demo agent, or skips the
// test. AFR_PYTHON names one, for example in a virtual environment. CI sets
// AFR_REQUIRE_PYTHON, so that there a missing Python fails instead.
func agentPython(t *testing.T) string {
	t.Helper()
	python := findPython()
	if python == "" {
		const msg = "no Python with the openai package (pip install -r examples/agent-python/requirements.txt, or set AFR_PYTHON)"
		if os.Getenv("AFR_REQUIRE_PYTHON") != "" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
	return python
}

// runAgent runs the demo agent against AFR at addr. The Groq key is removed
// from its environment unless withKey is set.
func runAgent(t *testing.T, python, addr string, withKey bool, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, append([]string{agentScript}, args...)...)
	for _, kv := range os.Environ() {
		if withKey || !strings.HasPrefix(strings.ToUpper(kv), "GROQ_API_KEY=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "AFR_URL=http://"+addr, "NO_PROXY=127.0.0.1")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func writeAgentConfig(t *testing.T, dir, groq, geocoding, weather string) string {
	t.Helper()
	p := filepath.Join(dir, "agent.yaml")
	cfg := fmt.Sprintf(`routes:
  - {name: groq, prefix: /groq, upstream: %q}
  - {name: geocoding, prefix: /geocoding, upstream: %q}
  - {name: weather, prefix: /weather, upstream: %q}
`, groq, geocoding, weather)
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// recordAgent runs the agent once against `afr record`.
func recordAgent(t *testing.T, python, cfgPath, db, session string, withKey bool, args ...string) string {
	t.Helper()
	cancel := withStop(t)
	addr := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- cmdRecord([]string{"-config", cfgPath, "-db", db, "-listen", addr, "-session", session}, quiet())
	}()
	waitHealthy(t, addr)
	stdout, stderr, err := runAgent(t, python, addr, withKey, args...)
	cancel()
	if recErr := <-done; recErr != nil {
		t.Fatalf("record: %v", recErr)
	}
	if err != nil {
		t.Fatalf("agent: %v\n%s%s", err, stdout, stderr)
	}
	return stdout
}

// The demo, end to end, with no key and no internet: record the Python agent
// against the mock LLM and a fake weather API, then replay it with both of
// them switched off.
func TestPythonAgentRecordThenReplay(t *testing.T) {
	python := agentPython(t)
	var contacts atomic.Int64
	llm := mock.New(mock.Options{})
	count := func(h http.HandlerFunc) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			contacts.Add(1)
			h(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	groq := count(llm.ServeHTTP)
	weather := count(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/search":
			fmt.Fprintf(w, `{"results":[{"name":%q,"latitude":11.59,"longitude":37.39}]}`, r.URL.Query().Get("name"))
		case "/v1/forecast":
			fmt.Fprint(w, `{"current":{"temperature_2m":26.9,"relative_humidity_2m":31,"wind_speed_10m":16.9}}`)
		default:
			http.NotFound(w, r)
		}
	})
	dir := t.TempDir()
	cfgPath, db := writeAgentConfig(t, dir, groq.URL, weather.URL, weather.URL), filepath.Join(dir, "afr.db")

	recorded := recordAgent(t, python, cfgPath, db, "agent", false)
	contains(t, "recorded run", recorded, "tool: get_weather(", "answer: ", `"temperature_c": 26.9`)
	if n := contacts.Load(); n != 4 {
		t.Fatalf("upstreams saw %d requests while recording, want 4 (model, geocoding, weather, model)", n)
	}
	groq.Close()
	weather.Close()

	addr, stop := runReplay(t, "-config", cfgPath, "-db", db, "-session", "agent")
	waitHealthy(t, addr)
	replayed, stderr, err := runAgent(t, python, addr, false)
	if err != nil {
		t.Fatalf("agent on replay: %v\n%s", err, stderr)
	}
	code, stdout, _ := stop()
	if replayed != recorded {
		t.Errorf("the replayed run differs:\n%s\nrecorded:\n%s", replayed, recorded)
	}
	if n := contacts.Load(); n != 4 {
		t.Errorf("replay contacted an upstream %d time(s)", n-4)
	}
	contains(t, "summary", stdout, "hits:            4", "misses:          0")
	if code != 0 {
		t.Errorf("replay exit code %d", code)
	}

	// A changed system prompt is reported inside the agent's own error.
	addr, stop = runReplay(t, "-config", cfgPath, "-db", db, "-session", "agent")
	waitHealthy(t, addr)
	_, stderr, err = runAgent(t, python, addr, false, "--system", "Answer like a pirate.")
	if err == nil {
		t.Error("the agent should fail on a miss")
	}
	contains(t, "agent error", stderr, "messages[0].content changed", "Answer like a pirate.")
	_, stdout, _ = stop()
	contains(t, "summary", stdout, "messages[0].content changed (compared with seq 1)")
}

func TestPythonAgentSaysWhenAFRIsNotRunning(t *testing.T) {
	python := agentPython(t)
	_, stderr, err := runAgent(t, python, freeAddr(t), false)
	if err == nil {
		t.Error("expected a failure")
	}
	contains(t, "error", stderr, "Cannot reach AFR at http://127.0.0.1", "afr record")
	if strings.Contains(stderr, "Traceback") {
		t.Errorf("a traceback is not a clear message:\n%s", stderr)
	}
}

// The same story against the real APIs, with two model calls. Opt-in, because
// it spends quota and needs the network: AFR_LIVE=1 and GROQ_API_KEY. It never
// runs in CI.
func TestLiveGroqAgent(t *testing.T) {
	if os.Getenv("AFR_LIVE") != "1" || os.Getenv("GROQ_API_KEY") == "" || os.Getenv("CI") != "" {
		t.Skip("calls real APIs: runs only with AFR_LIVE=1 and GROQ_API_KEY set, and never in CI")
	}
	python := agentPython(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "afr.db")
	cfgPath := writeAgentConfig(t, dir, "https://api.groq.com/openai", "https://geocoding-api.open-meteo.com", "https://api.open-meteo.com")
	recorded := recordAgent(t, python, cfgPath, db, "live", true)
	contains(t, "live run", recorded, "tool: get_weather(", "answer: ")

	addr, stop := runReplay(t, "-config", cfgPath, "-db", db, "-session", "live")
	waitHealthy(t, addr)
	replayed, stderr, err := runAgent(t, python, addr, false)
	if err != nil || replayed != recorded {
		t.Errorf("replay: %v\n%s%s\nrecorded:\n%s", err, replayed, stderr, recorded)
	}
	if code, stdout, _ := stop(); code != 0 || !strings.Contains(stdout, "misses:          0") {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
	raw, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), os.Getenv("GROQ_API_KEY")) {
		t.Error("the API key was written to the database")
	}
}

package proxy

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newProxy(t *testing.T, routes ...config.Route) *httptest.Server {
	t.Helper()
	p, err := New(routes, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

func TestForwardsAndStripsPrefix(t *testing.T) {
	type seen struct {
		Method, Path, Query, Host, Auth, Body string
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Get("Authorization"), string(b)})
	}))
	defer upstream.Close()

	px := newProxy(t, config.Route{Name: "api", Prefix: "/api", Upstream: upstream.URL + "/base"})

	req, _ := http.NewRequest("POST", px.URL+"/api/v1/chat?x=1", strings.NewReader(`{"a":1}`))
	req.Header.Set("Authorization", "Bearer test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Upstream") != "yes" {
		t.Error("upstream response header not passed through")
	}
	var got seen
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := seen{"POST", "/base/v1/chat", "x=1", strings.TrimPrefix(upstream.URL, "http://"), "Bearer test", `{"a":1}`}
	if got != want {
		t.Errorf("upstream saw %+v\nwant %+v", got, want)
	}
}

func TestLongestPrefixAndBoundary(t *testing.T) {
	mk := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, name+":"+r.URL.Path)
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, ab := mk("a"), mk("ab")
	px := newProxy(t,
		config.Route{Name: "a", Prefix: "/a", Upstream: a.URL},
		config.Route{Name: "ab", Prefix: "/a/b", Upstream: ab.URL},
	)

	cases := map[string]string{
		"/a":      "a:/",
		"/a/x":    "a:/x",
		"/a/b":    "ab:/",
		"/a/b/c":  "ab:/c",
		"/a/bc":   "a:/bc",
		"/ax":     "404",
		"/other":  "404",
		"/_afr/x": "404",
	}
	for path, want := range cases {
		resp, err := http.Get(px.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := string(body)
		if resp.StatusCode == http.StatusNotFound {
			got = "404"
		}
		if got != want {
			t.Errorf("%s -> %q, want %q", path, got, want)
		}
	}
}

func TestHealth(t *testing.T) {
	px := newProxy(t, config.Route{Name: "x", Prefix: "/x", Upstream: "http://127.0.0.1:1"})
	resp, err := http.Get(px.URL + HealthPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestUpstreamDownReturns502(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	px := newProxy(t, config.Route{Name: "dead", Prefix: "/dead", Upstream: deadURL})
	resp, err := http.Get(px.URL + "/dead/v1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "afr_upstream_error") {
		t.Errorf("body = %s", body)
	}
}

// TestStreamingIsNotBuffered checks that each SSE chunk reaches the client
// before the upstream sends the next one.
func TestStreamingIsNotBuffered(t *testing.T) {
	next := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := 0; i < 3; i++ {
			io.WriteString(w, "data: chunk\n\n")
			rc.Flush()
			select {
			case <-next:
			case <-time.After(5 * time.Second):
				return // client never saw the chunk: it was buffered
			}
		}
	}))
	defer upstream.Close()

	px := newProxy(t, config.Route{Name: "s", Prefix: "/s", Upstream: upstream.URL})
	resp, err := http.Get(px.URL + "/s/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	br := bufio.NewReader(resp.Body)
	for i := 0; i < 3; i++ {
		done := make(chan string, 1)
		go func() {
			line, _ := br.ReadString('\n')
			br.ReadString('\n') // blank separator line
			done <- line
		}()
		select {
		case line := <-done:
			if line != "data: chunk\n" {
				t.Fatalf("chunk %d = %q", i, line)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("chunk %d was not delivered promptly (buffered?)", i)
		}
		next <- struct{}{}
	}
}

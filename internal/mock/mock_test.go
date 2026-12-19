package mock

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestChatCompletionDeterministic(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()

	body := `{"model":"mock-gpt","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello there"}]}`
	var first, second []byte
	for i, dst := range []*[]byte{&first, &second} {
		resp := post(t, srv.URL+"/v1/chat/completions", body)
		if resp.StatusCode != 200 {
			t.Fatalf("call %d: status %d", i, resp.StatusCode)
		}
		*dst, _ = io.ReadAll(resp.Body)
	}
	if string(first) != string(second) {
		t.Errorf("responses differ:\n%s\n%s", first, second)
	}

	var out struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(first, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.Choices[0].Message.Content; got != "This is a mock response to: hello there" {
		t.Errorf("content = %q", got)
	}
}

func TestChatCompletionStream(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()

	resp := post(t, srv.URL+"/v1/chat/completions",
		`{"model":"mock-gpt","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"stream me"}]}]}`)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}

	var text strings.Builder
	sawDone := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if line == "[DONE]" {
			sawDone = true
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", line, err)
		}
		text.WriteString(c.Choices[0].Delta.Content)
	}
	if !sawDone {
		t.Error("missing [DONE]")
	}
	if text.String() != "This is a mock response to: stream me" {
		t.Errorf("assembled = %q", text.String())
	}
}

func TestMessagesStream(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()

	resp := post(t, srv.URL+"/v1/messages",
		`{"model":"mock-claude","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	var events []string
	var text strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if ev, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			events = append(events, ev)
		}
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var d struct {
				Delta struct{ Text string } `json:"delta"`
			}
			_ = json.Unmarshal([]byte(data), &d)
			text.WriteString(d.Delta.Text)
		}
	}
	if events[0] != "message_start" || events[len(events)-1] != "message_stop" {
		t.Errorf("events = %v", events)
	}
	if text.String() != "This is a mock response to: hi" {
		t.Errorf("assembled = %q", text.String())
	}
}

func TestMessagesNonStream(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()

	resp := post(t, srv.URL+"/v1/messages",
		`{"model":"mock-claude","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	var out struct {
		Type    string
		Content []struct{ Text string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Type != "message" || out.Content[0].Text != "This is a mock response to: hi" {
		t.Errorf("got %+v", out)
	}
}

func TestErrors(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()

	cases := []struct {
		path, body string
		want       int
	}{
		{"/v1/chat/completions", `{"model":"mock-error","messages":[{"role":"user","content":"x"}]}`, 500},
		{"/v1/chat/completions", `not json`, 400},
		{"/v1/chat/completions", `{"model":"m"}`, 400},
		{"/v1/messages", `{"model":"m","messages":[{"role":"user","content":"x"}]}`, 400}, // no max_tokens
		{"/v1/messages", `{"model":"mock-error","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, 500},
	}
	for _, c := range cases {
		if got := post(t, srv.URL+c.path, c.body).StatusCode; got != c.want {
			t.Errorf("%s %s: status %d, want %d", c.path, c.body, got, c.want)
		}
	}
}

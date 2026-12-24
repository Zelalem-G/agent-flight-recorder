package mock

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const weatherTool = `{"type":"function","function":{"name":"get_weather","parameters":{"type":"object",
	"properties":{"city":{"type":"string"},"days":{"type":"integer","minimum":2},"unit":{"enum":["c","f"]},"note":{"type":"string"}},
	"required":["city","days","unit"]}}}`

const userTurn = `{"role":"user","content":"weather in Bahir Dar?"}`

func toolRequest(stream bool, messages ...string) string {
	s := ""
	if stream {
		s = `"stream":true,`
	}
	return `{"model":"mock-gpt",` + s + `"tools":[` + weatherTool + `,{"type":"function","function":{"name":"other"}}],"messages":[` + strings.Join(messages, ",") + `]}`
}

type toolCall struct {
	Index    int
	ID, Type string
	Function struct{ Name, Arguments string }
}

type turn struct {
	Role, Content string
	Calls         []toolCall
	Finish        string
}

// ask sends a request and returns the assistant's turn, put together from
// the chunks if it was streamed.
func ask(t *testing.T, body string) turn {
	t.Helper()
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", body)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	type message struct {
		Role      string
		Content   *string
		ToolCalls []toolCall `json:"tool_calls"`
	}
	var doc struct {
		Choices []struct {
			Message, Delta message
			FinishReason   string `json:"finish_reason"`
		}
	}
	var out turn
	if !strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
		if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		c := doc.Choices[0]
		out = turn{Role: c.Message.Role, Calls: c.Message.ToolCalls, Finish: c.FinishReason}
		if c.Message.Content != nil {
			out.Content = *c.Message.Content
		}
		return out
	}
	done := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		doc.Choices = nil
		if err := json.Unmarshal([]byte(data), &doc); err != nil {
			t.Fatal(err)
		}
		c := doc.Choices[0]
		if c.Delta.Role != "" {
			out.Role = c.Delta.Role
		}
		if c.Delta.Content != nil {
			out.Content += *c.Delta.Content
		}
		for _, tc := range c.Delta.ToolCalls {
			if tc.ID != "" {
				out.Calls = append(out.Calls, tc)
			} else {
				out.Calls[tc.Index].Function.Arguments += tc.Function.Arguments
			}
		}
		if c.FinishReason != "" {
			out.Finish = c.FinishReason
		}
	}
	if !done {
		t.Error("stream has no [DONE]")
	}
	return out
}

func TestUserTurnWithToolsCallsTheFirstTool(t *testing.T) {
	for _, stream := range []bool{false, true} {
		got := ask(t, toolRequest(stream, userTurn))
		if got.Finish != "tool_calls" || got.Role != "assistant" || got.Content != "" || len(got.Calls) != 1 {
			t.Fatalf("stream=%t: %+v", stream, got)
		}
		c := got.Calls[0]
		if c.Type != "function" || c.Function.Name != "get_weather" || c.ID == "" {
			t.Errorf("stream=%t: %+v", stream, c)
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(c.Function.Arguments), &args); err != nil {
			t.Fatalf("stream=%t: arguments are not JSON: %q", stream, c.Function.Arguments)
		}
		want := map[string]any{"city": "mock city", "days": 2.0, "unit": "c"} // required ones only
		if !reflect.DeepEqual(args, want) {
			t.Errorf("stream=%t: arguments %v, want %v", stream, args, want)
		}
		if again := ask(t, toolRequest(stream, userTurn)); !reflect.DeepEqual(again, got) {
			t.Errorf("stream=%t: not deterministic", stream)
		}
	}
}

func TestToolResultTurnAnswersWithTheResult(t *testing.T) {
	assistant := `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`
	result := `{"role":"tool","tool_call_id":"c1","content":"{\"temperature_c\": 26.9}"}`
	for _, stream := range []bool{false, true} {
		got := ask(t, toolRequest(stream, userTurn, assistant, result))
		if got.Finish != "stop" || len(got.Calls) != 0 || !strings.Contains(got.Content, `{"temperature_c": 26.9}`) {
			t.Errorf("stream=%t: %+v", stream, got)
		}
	}
}

func TestToolChoiceNoneIsRespected(t *testing.T) {
	body := strings.Replace(toolRequest(false, userTurn), `{"model"`, `{"tool_choice":"none","model"`, 1)
	if got := ask(t, body); len(got.Calls) != 0 || got.Finish != "stop" {
		t.Errorf("%+v", got)
	}
}

func TestArgumentsSatisfySchema(t *testing.T) {
	cases := map[string]string{
		`{"type":"object","properties":{"a":{"type":"string"}}}`:                                                                  `{}`,
		`{"type":"object","properties":{"a":{"type":"boolean"},"b":{"type":"number"}},"required":["a","b"]}`:                      `{"a":true,"b":1}`,
		`{"type":"object","properties":{"a":{"type":["null","string"]},"b":{"const":7}},"required":["a","b"]}`:                    `{"a":null,"b":7}`,
		`{"properties":{"l":{"type":"array","minItems":1,"items":{"type":"integer"}},"e":{"type":"array"}},"required":["l","e"]}`: `{"e":[],"l":[1]}`,
		`{"properties":{"o":{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}},"required":["o"]}`:           `{"o":{"x":"mock x"}}`,
		`{"required":["undeclared"]}`: `{"undeclared":"mock undeclared"}`,
		`null`:                        `{}`,
	}
	for schema, want := range cases {
		if got := argumentsFor(json.RawMessage(schema)); got != want {
			t.Errorf("%s\n got %s\nwant %s", schema, got, want)
		}
	}
}

func TestSplitWordsLosesNothing(t *testing.T) {
	for _, s := range []string{"", "a", "a b", " a  b\n c ", `{"x": "a  b"}`} {
		if got := strings.Join(splitWords(s), ""); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
	if got := splitWords("one two"); len(got) != 2 || got[1] != " two" {
		t.Errorf("%q", got)
	}
}

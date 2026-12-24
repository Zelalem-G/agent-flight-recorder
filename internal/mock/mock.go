// Package mock implements a deterministic mock LLM server for developing and
// testing AFR without calling a paid API.
//
// It speaks two common wire formats:
//
//	POST /v1/chat/completions   OpenAI-style chat completions
//	POST /v1/messages           Anthropic-style messages
//	GET  /v1/models             model list
//	GET  /health                liveness check
//
// Both POST endpoints support "stream": true (server-sent events). Responses
// are deterministic: the same request body always yields the same reply and
// IDs, which makes recordings easy to compare. Using the model name
// "mock-error" makes the server return a 500, to exercise error paths.
//
// A chat request with tools runs the whole agent loop: a user message gets a
// call to the first tool, and a tool result gets an answer that quotes it.
package mock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrorModel is a model name that always produces a 500 response.
const ErrorModel = "mock-error"

// fixedCreated is used for "created" timestamps so responses stay deterministic.
const fixedCreated = 1700000000

// Options configures the mock server.
type Options struct {
	// ChunkDelay is the pause between streamed chunks.
	ChunkDelay time.Duration
}

// Server is the mock LLM HTTP handler.
type Server struct {
	opts Options
	mux  *http.ServeMux
}

// New returns a mock LLM server.
func New(opts Options) *Server {
	s := &Server{opts: opts, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	s.mux.HandleFunc("GET /v1/models", s.models)
	s.mux.HandleFunc("POST /v1/chat/completions", s.chatCompletions)
	s.mux.HandleFunc("POST /v1/messages", s.messages)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{"id": "mock-gpt", "object": "model", "created": fixedCreated, "owned_by": "afr"},
			{"id": "mock-claude", "object": "model", "created": fixedCreated, "owned_by": "afr"},
			{"id": ErrorModel, "object": "model", "created": fixedCreated, "owned_by": "afr"},
		},
	})
}

// ---- OpenAI-style /v1/chat/completions ----

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`

	Tools      []tool          `json:"tools"`
	ToolChoice json.RawMessage `json:"tool_choice"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, req, ok := decode[chatRequest](w, r)
	if !ok {
		return
	}
	if req.Model == "" || len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, openAIError("invalid_request_error", "model and messages are required"))
		return
	}
	if req.Model == ErrorModel {
		writeJSON(w, http.StatusInternalServerError, openAIError("server_error", "mock-error model always fails"))
		return
	}

	var prompt string
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			prompt = contentText(req.Messages[i].Content)
			break
		}
	}
	reply := replyFor(prompt)
	if last := req.Messages[len(req.Messages)-1]; last.Role == "tool" {
		prompt = contentText(last.Content)
		reply = "This is a mock answer based on the tool result: " + prompt
	}
	id := "chatcmpl-" + shortHash(body)

	// The turn is either a text reply or one call to the first tool.
	message := map[string]any{"role": "assistant", "content": reply}
	finish := "stop"
	var call map[string]any
	if req.wantsToolCall() {
		reply = argumentsFor(req.Tools[0].Function.Parameters)
		call = map[string]any{"id": "call_" + shortHash(body), "type": "function",
			"function": map[string]string{"name": req.Tools[0].Function.Name, "arguments": reply}}
		message = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}}
		finish = "tool_calls"
	}
	usage := map[string]int{
		"prompt_tokens":     countTokens(prompt),
		"completion_tokens": countTokens(reply),
		"total_tokens":      countTokens(prompt) + countTokens(reply),
	}

	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": fixedCreated,
			"model":   req.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       message,
				"finish_reason": finish,
			}},
			"usage": usage,
		})
		return
	}

	sse, ok := s.startSSE(w)
	if !ok {
		return
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": fixedCreated, "model": req.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	// A tool call streams its ID and name first, then its arguments in pieces.
	first := map[string]any{"role": "assistant", "content": ""}
	delta := func(piece string) map[string]any { return map[string]any{"content": piece} }
	if call != nil {
		first = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"index": 0, "id": call["id"], "type": "function",
			"function": map[string]string{"name": req.Tools[0].Function.Name, "arguments": ""}}}}
		delta = func(piece string) map[string]any {
			return map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]string{"arguments": piece}}}}
		}
	}
	sse.data(chunk(first, nil))
	for _, piece := range splitWords(reply) {
		if !sse.pause(r) {
			return
		}
		sse.data(chunk(delta(piece), nil))
	}
	sse.data(chunk(map[string]any{}, finish))
	sse.raw("data: [DONE]\n\n")
}

// ---- Anthropic-style /v1/messages ----

type messagesRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	Messages  []chatMessage `json:"messages"`
	Stream    bool          `json:"stream"`
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	body, req, ok := decode[messagesRequest](w, r)
	if !ok {
		return
	}
	if req.Model == "" || len(req.Messages) == 0 || req.MaxTokens <= 0 {
		writeJSON(w, http.StatusBadRequest, anthropicError("invalid_request_error", "model, messages and max_tokens are required"))
		return
	}
	if req.Model == ErrorModel {
		writeJSON(w, http.StatusInternalServerError, anthropicError("api_error", "mock-error model always fails"))
		return
	}

	var prompt string
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			prompt = contentText(req.Messages[i].Content)
			break
		}
	}
	reply := replyFor(prompt)
	id := "msg_" + shortHash(body)
	inTok, outTok := countTokens(prompt), countTokens(reply)

	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"model":         req.Model,
			"content":       []map[string]string{{"type": "text", "text": reply}},
			"stop_reason":   "end_turn",
			"stop_sequence": nil,
			"usage":         map[string]int{"input_tokens": inTok, "output_tokens": outTok},
		})
		return
	}

	sse, ok := s.startSSE(w)
	if !ok {
		return
	}
	sse.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": inTok, "output_tokens": 0},
		},
	})
	sse.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]string{"type": "text", "text": ""},
	})
	for _, piece := range splitWords(reply) {
		if !sse.pause(r) {
			return
		}
		sse.event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]string{"type": "text_delta", "text": piece},
		})
	}
	sse.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	sse.event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": outTok},
	})
	sse.event("message_stop", map[string]any{"type": "message_stop"})
}

// ---- helpers ----

// replyFor builds the deterministic assistant reply for a prompt.
func replyFor(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "This is a mock response."
	}
	return fmt.Sprintf("This is a mock response to: %s", prompt)
}

// contentText extracts text from a message content that is either a plain
// string or an array of content blocks ({"type":"text","text":"..."}).
func contentText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// splitWords splits s into chunks that concatenate back to s exactly
// (each word keeps the space before it).
func splitWords(s string) []string {
	var out []string
	start := 0
	for i := 1; i < len(s); i++ {
		if s[i] == ' ' && s[i-1] != ' ' {
			out = append(out, s[start:i])
			start = i
		}
	}
	return append(out, s[start:])
}

func countTokens(s string) int { return len(strings.Fields(s)) }

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:24]
}

const maxBody = 10 << 20

func decode[T any](w http.ResponseWriter, r *http.Request) ([]byte, T, bool) {
	var v T
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError("invalid_request_error", "could not read body: "+err.Error()))
		return nil, v, false
	}
	if err := json.Unmarshal(body, &v); err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError("invalid_request_error", "invalid JSON: "+err.Error()))
		return nil, v, false
	}
	return body, v, true
}

func openAIError(typ, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"type": typ, "message": msg}}
}

func anthropicError(typ, msg string) map[string]any {
	return map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// sseWriter writes server-sent events and flushes after each one.
type sseWriter struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	delay time.Duration
}

func (s *Server) startSSE(w http.ResponseWriter) (*sseWriter, bool) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	sw := &sseWriter{w: w, rc: http.NewResponseController(w), delay: s.opts.ChunkDelay}
	if err := sw.rc.Flush(); err != nil {
		return nil, false
	}
	return sw, true
}

func (s *sseWriter) raw(text string) {
	_, _ = io.WriteString(s.w, text)
	_ = s.rc.Flush()
}

func (s *sseWriter) data(v any) {
	b, _ := json.Marshal(v)
	s.raw("data: " + string(b) + "\n\n")
}

func (s *sseWriter) event(name string, v any) {
	b, _ := json.Marshal(v)
	s.raw("event: " + name + "\ndata: " + string(b) + "\n\n")
}

// pause waits ChunkDelay; it returns false if the client went away.
func (s *sseWriter) pause(r *http.Request) bool {
	if s.delay <= 0 {
		return r.Context().Err() == nil
	}
	t := time.NewTimer(s.delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

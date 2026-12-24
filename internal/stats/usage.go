package stats

import (
	"bytes"
	"encoding/json"

	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// Usage is the token usage one response reported.
type Usage struct{ Input, Output, Total int64 }

// usageFields holds both provider shapes. A nil field was not reported.
type usageFields struct {
	PromptTokens     *int64 `json:"prompt_tokens"` // OpenAI
	CompletionTokens *int64 `json:"completion_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
	InputTokens      *int64 `json:"input_tokens"` // Anthropic
	OutputTokens     *int64 `json:"output_tokens"`
}

func (f usageFields) usage() (Usage, bool) {
	in, out := f.PromptTokens, f.CompletionTokens
	if in == nil || out == nil {
		in, out = f.InputTokens, f.OutputTokens
	}
	if in == nil || out == nil || *in < 0 || *out < 0 {
		return Usage{}, false
	}
	u := Usage{Input: *in, Output: *out, Total: *in + *out} // Anthropic reports no total
	if f.TotalTokens != nil {
		u.Total = *f.TotalTokens
	}
	return u, true
}

// UsageOf reads the token usage out of a recorded response. ok is false when
// the response does not report both input and output tokens; nothing is ever
// estimated.
func UsageOf(ix *store.Interaction) (u Usage, ok bool) {
	if ix.Streamed {
		return streamUsage(ix.ResponseBody)
	}
	var body struct {
		Usage usageFields `json:"usage"`
	}
	if json.Unmarshal(ix.ResponseBody, &body) != nil {
		return Usage{}, false
	}
	return body.Usage.usage()
}

// streamUsage reads the usage from the events of a stream.
//
// OpenAI sends one complete usage object near the end, if the request asked
// for it. Anthropic sends the input tokens in message_start and the running
// output count in message_delta; the output count in message_start is only a
// placeholder, so a stream cut off before message_delta is unknown.
func streamUsage(body []byte) (Usage, bool) {
	var found usageFields
	for line := range bytes.Lines(body) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok || !bytes.Contains(data, []byte(`"usage"`)) {
			continue
		}
		var ev struct {
			Usage   usageFields `json:"usage"`
			Message struct {
				Usage usageFields `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		keep := func(dst **int64, v *int64) {
			if v != nil {
				*dst = v
			}
		}
		keep(&found.InputTokens, ev.Message.Usage.InputTokens)
		keep(&found.InputTokens, ev.Usage.InputTokens)
		keep(&found.OutputTokens, ev.Usage.OutputTokens)
		keep(&found.PromptTokens, ev.Usage.PromptTokens)
		keep(&found.CompletionTokens, ev.Usage.CompletionTokens)
		keep(&found.TotalTokens, ev.Usage.TotalTokens)
	}
	return found.usage()
}

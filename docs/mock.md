# Mock LLM: try AFR without an API key

`afr mock` is a small fake LLM API on `127.0.0.1:9090`. Start it in its own terminal; `afr.example.yaml`
has a route to it at `/mock`:

```sh
afr mock
```

## Walkthrough: one changed word

The commands are for a POSIX shell such as Git Bash. In PowerShell, use the ones in the
[demo script](demo-script.md).

**1. Record a session.** The agent asks about Paris:

```sh
afr record -session demo
curl http://127.0.0.1:8080/mock/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"mock-gpt","messages":[{"role":"user","content":"What is the weather in Paris?"}]}'
```

**2. Replay it, with one word of the prompt changed** (`Paris` is now `Tokyo`):

```sh
afr replay -session demo
curl http://127.0.0.1:8080/mock/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"mock-gpt","messages":[{"role":"user","content":"What is the weather in Tokyo?"}]}'
```

**3. AFR says what changed.** When you stop the replay, the summary names the field, and the exit
code is 1, so CI fails:

```text
Replay summary (session 1 "demo"):
  requests served: 1
  hits:            0
  misses:          1
  unused:          1 of 1 recordings
Distinct misses:
  POST /mock/v1/chat/completions: messages[0].content changed (compared with seq 1)
```

Your agent already got the details, inside its own error (a 404, formatted here for reading):

```json
{
  "error": {
    "type": "afr_replay_miss",
    "message": "No recording in session 1 matches POST /mock/v1/chat/completions; the nearest of 1 candidate is seq 1, with 1 difference: messages[0].content changed: recorded \"What is the weather in Paris?\", received \"What is the weather in Tokyo?\"",
    "divergence": {
      "reason": "request_changed",
      "candidates": 1,
      "compared": 1,
      "nearest_seq": 1,
      "difference_count": 1,
      "differences": [
        {
          "part": "body",
          "path": "messages[0].content",
          "kind": "changed",
          "old": "\"What is the weather in Paris?\"",
          "new": "\"What is the weather in Tokyo?\""
        }
      ]
    }
  }
}
```

## What it supports

The same request always gets the same response, which keeps recordings stable.
Both endpoints support `"stream": true` (server-sent events).
Use the model `mock-error` to get a 500 response.
`/v1/chat/completions` also supports tool calling, so a whole agent loop runs without a key: a user message
with `tools` gets a call to the first tool with made-up arguments, and a tool result gets an answer that
quotes it.

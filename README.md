# Agent Flight Recorder (AFR)

Record the traffic between an AI agent and its LLM API, replay it offline, and when the agent's
behaviour changes, **see exactly which JSON field changed**.

## The divergence report

A replay test that only says "request not found" leaves you guessing. AFR compares the request with
the nearest recording and names the difference.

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

The 404 lists the first 3 differences; the log of `afr replay` lists all of them.

- The nearest recording has the same method and path and the fewest differences (then the lowest
  seq). It only explains the miss: **it is never served**.
- If nothing was recorded for that method and path, the report says `No recording for POST ...`
  instead of inventing a field change. A request that matches but was made more often than recorded
  is reported as already served.
- Long values are cut to 120 characters around the change, so one word changed deep in a long prompt
  stays visible.
- The report shows request body values, in the log too. Query parameters are named without values.
- Array items are compared by position, so an item inserted at the front shows up as many changes.

To compare two recorded runs in the same way, use [`afr diff`](#afr-diff-where-two-sessions-diverge).

## Quick start

Install with `go install github.com/Zelalem-G/agent-flight-recorder/cmd/afr@latest` (Go 1.26+), or build from a clone:

```sh
go build -o bin/afr ./cmd/afr
cp afr.example.yaml afr.yaml

# terminal 1: mock LLM (no API key needed)
./bin/afr mock

# terminal 2: the proxy, recording into afr.db
./bin/afr record -config afr.yaml -session first-run

# terminal 3: call the mock through the proxy
curl http://127.0.0.1:8080/mock/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock-gpt","messages":[{"role":"user","content":"hello"}]}'
```

Then stop the proxy with Ctrl+C and look at what was recorded:

```sh
./bin/afr sessions              # list sessions
./bin/afr sessions show 1       # one session's requests
./bin/afr sessions show 1 1     # one request and response in full
```

Point an agent at the proxy by setting its base URL, for example
`OPENAI_BASE_URL=http://127.0.0.1:8080/openai/v1`.

## Record, then replay

Replay serves a recorded session back on the same address, without calling any API: no network,
no API key, no cost, and the same answers every time. That makes agent tests deterministic.

```sh
# 1. record (mock in terminal 1, as above)
./bin/afr record -config afr.yaml -session demo
#    ... run your agent or the curl above, then Ctrl+C

# 2. replay: stop the mock if you like, nothing is forwarded
./bin/afr replay -config afr.yaml -session demo
#    ... run the same agent again against http://127.0.0.1:8080, then Ctrl+C
```

Each replayed response carries `X-AFR-Replay: hit`. A request that was not recorded gets a
`404` with `X-AFR-Replay: miss` and the [divergence report](#the-divergence-report); afr never guesses and
never returns a status that SDKs retry (5xx, 408, 409, 429). On Ctrl+C, replay prints how many
requests were served, hit, missed (and why), and how many recordings were never used, and **exits with code 1
if there was any miss**, so a CI job fails when the agent's requests drift from the recording.

Matching is strict: method, path, query string (order-insensitive, secret values ignored) and body
(JSON compared after sorting keys and removing whitespace). Headers are not compared, so a different
or missing API key still matches. When the same request was recorded several times, the 1st replayed
request gets the 1st recording, the 2nd gets the 2nd, and so on. Incomplete recordings are never served.

### Streaming pace: `-timing`

When afr records a streamed (`text/event-stream`) response, it also notes when each piece arrived.
`afr replay -timing` chooses how a stream is sent back:

- `-timing fast` (default): the whole stream at once. Use it for tests and CI, where you want speed.
- `-timing original`: each piece at the moment it arrived when recorded (counted from the first
  byte), so the agent sees the same token pacing it saw live. Use it to debug or demo behaviour that
  depends on timing: progress output, timeouts, cancelling mid-stream.

Non-streamed responses are always sent at once. Streams recorded before afr C4 have no timing and
are sent at once either way. `afr sessions show ID SEQ` shows a stream's chunk count, time to first
byte and span.

## Commands

| Command      | What it does                                                        |
|--------------|---------------------------------------------------------------------|
| `afr record` | Runs the proxy, forwarding requests upstream and recording them. Flags: `-config`, `-db` (default `afr.db`), `-session NAME`, `-listen`, `-no-record` |
| `afr sessions` | Lists sessions; `show ID` lists a session's requests; `show ID SEQ` prints one in full |
| `afr replay` | Serves a recorded session; never calls an upstream. Flags: `-session ID or NAME` (required), `-db`, `-config`, `-listen`, `-timing fast\|original`, `-json`. Exits 1 if any request missed |
| `afr stats`  | One session's counts, latency, sizes and token usage. Flags: `-db`, `-json`, `-price-per-1m-input`, `-price-per-1m-output` |
| `afr diff`   | Where two sessions diverge. Flags: `-db`, `-json`. Exits 0 if identical, 1 if different, 2 on an error |
| `afr mock`   | Runs a deterministic mock LLM: `/v1/chat/completions`, `/v1/messages`, `/v1/models` |
| `afr version`| Prints the version                                                  |

Flags can be written with one dash or two, before or after the session names.

### `afr stats`: one session in numbers

```text
$ afr stats demo --price-per-1m-input 3 --price-per-1m-output 15
Session 1 "demo"

requests            1 (0 streamed, 1 not streamed)
status              2xx 1, 4xx 0, 5xx 0
incomplete          0
record failures     0
latency             3ms (fewer than 5 values, so no percentiles)
time to first byte  none
bytes               91B in (requests), 327B out (responses)
tokens              6 in, 12 out, 18 total
estimated cost      0.000198 (based on the prices you supplied: 3 per 1M input, 15 per 1M output)
```

- With 5 or more values, latency is shown as p50, p95 and max (nearest rank, so always a measured
  value). Time to first byte covers streamed responses only.
- Tokens are read from the recorded responses (OpenAI and Anthropic formats), never estimated. A
  response without usage counts as unknown. That includes OpenAI streams, unless the request set
  `stream_options.include_usage`.
- AFR has no price list. The cost uses only your two prices; it knows nothing of cache discounts.

### `afr diff`: where two sessions diverge

```text
$ afr diff demo changed
A:  session 1 "demo"     1 requests
B:  session 2 "changed"  1 requests

First different request: seq 1 (requests differ at 1 of 1 shared positions)
  messages[0].content changed: A "What is the weather in Paris?", B "What is the weather in Tokyo?"

               A    B    B - A
requests       1    1    +0
total latency  3ms  1ms  -2ms
input tokens   6    6    +0
output tokens  12   12   +0
total tokens   18   18   +0
Tokens cover the 1 of 1 shared positions where both responses report usage.
```

Requests are paired by seq. Where a pair of requests matches but the responses do not (same prompt,
different answer), the first 3 such pairs are shown field by field. Latency and headers never make
sessions different. Two limits: real APIs put a new `id` and timestamp in every response, so two live
recordings differ at least there; and streamed responses are not JSON, so only their sizes are shown.

### `--json` output

`afr replay`, `afr stats` and `afr diff` take `--json`. These shapes are stable: fields may be added,
but not renamed or removed. Durations are in ms.

A **difference** is the same everywhere:

| Field | Meaning |
|-------|---------|
| `part` | `body`, `query`, `method`, `path`, `status` or `completeness` |
| `path` | Where in that part, like `messages[0].content`; `""` is the root |
| `kind` | `changed`, `type_changed`, `added`, `removed`, `array_longer`, `array_shorter`, or `body_differs` (not comparable as JSON; `old` and `new` are sizes) |
| `old`, `new` | The values as JSON text, cut for display; absent if there is no value on that side, or for query values in a divergence report |

`afr replay --json` prints the summary when it stops:

| Field | Meaning |
|-------|---------|
| `session` | `{id, name}` |
| `requests`, `hits`, `misses`, `unused`, `recordings` | Counts |
| `distinct_misses[]` | `{method, path, count, divergence}`, one per distinct request |
| `divergence` | As in the 404 above, with every difference (`old` is recorded, `new` is received). `nearest_seq` is absent if nothing was compared; `compared` is lower than `candidates` when only the 50 closest in length were compared. `reason` is `request_changed`, `no_recording`, `already_served`, `body_over_limit`, `unreadable_body` or `comparison_error` |

`afr stats --json`:

| Field | Meaning |
|-------|---------|
| `session` | `{id, name}` |
| `requests`, `streamed`, `non_streamed`, `record_failures`, `request_bytes`, `response_bytes` | Counts |
| `status` | `{2xx, 3xx, 4xx, 5xx, other}` |
| `incomplete` | `{total, by_reason: {reason: count}}` |
| `latency_ms`, `ttfb_ms` | `{count, p50, p95, max, values}`: with fewer than 5 values, `values` is the sorted list and the others are null; otherwise `values` is null |
| `tokens` | `{known, unknown, input, output, total}`: `known` and `unknown` count requests; the sums are null if none is known |
| `estimated_cost` | `{amount, price_per_1m_input, price_per_1m_output, based_on}`; absent unless you gave both prices |

`afr diff --json` (`old` is A, `new` is B, deltas are B minus A):

| Field | Meaning |
|-------|---------|
| `a`, `b` | `{id, name, requests, last_seq, latency_ms}` |
| `identical` | true or false |
| `stopped_early` | `{session: "a" or "b", after_seq, other_last_seq}`, or null |
| `missing_in_a`, `missing_in_b` | Seqs that only the other session has, before both end |
| `positions` | How many seqs both sessions have |
| `request_differences` | `{count, first}`; `first` is `{seq, note, differences}` or null, `note` only if a body was cut |
| `response_differences` | `{count, first}`; `first` is a list of at most 3 `{seq, differences}` |
| `deltas` | `{requests, latency_ms, tokens}`; `tokens` is `{positions, input, output, total}`, each sum `{a, b, delta}`, or null if usage is never known on both sides |

## Config

Each route maps a path prefix on the proxy to an upstream. The prefix is stripped before the request is forwarded:

```yaml
listen: 127.0.0.1:8080
routes:
  - name: openai
    prefix: /openai
    upstream: https://api.openai.com
```

`/openai/v1/chat/completions` → `https://api.openai.com/v1/chat/completions`.
In replay mode only `listen`, `redact` and `limits` are used; the routes are ignored. Use the same
`redact` and `limits` settings as when recording, or requests may not match.
The longest matching prefix wins. `GET /_afr/health` is answered by the proxy itself.
Upstream URLs must not contain a username or password, and the file must hold a single YAML document.

Optional settings (all shown with example values):

```yaml
# Extra secrets to replace with [REDACTED], on top of the built-in lists.
redact:
  headers: [X-Custom-Token]   # header names, case-insensitive
  query_params: [sig]         # query parameter names, case-insensitive

# How much of each body to record. Default 33554432 (32 MiB) each.
# Larger bodies are still forwarded in full; the recording keeps the first
# bytes and is marked incomplete ("truncated").
limits:
  max_request_body_bytes: 33554432
  max_response_body_bytes: 33554432
```

## Recordings

Each `afr record` run is a session in a SQLite file (`afr.db` by default). Every request is stored with its response,
status, headers, timing and a fingerprint used for replay matching (method, path, query and body), including the full
event stream for streamed responses. You can query the file with any SQLite tool.

An exchange that was cut short is still stored, marked incomplete with a reason: the upstream or the agent disconnected,
afr was shutting down, the upstream could not be reached, or a body was larger than the recording limit.
`afr sessions show ID` lists that in the COMPLETE column. Replay will never serve an incomplete recording.

If the database cannot be written, the agent still gets its response; the lost recordings are counted, a warning is
printed when afr stops, and `afr sessions` shows the count in the UNSAVED column.

API keys are never written to disk: `Authorization`, `X-Api-Key`, `Api-Key`, `X-Goog-Api-Key` and cookie headers,
the `key`/`api_key`/`apikey`/`access_token`/`token`/`appid` query parameters, and anything listed under `redact`,
are replaced with `[REDACTED]`.

## Mock LLM

The same request always gets the same response, which keeps recordings stable.
Both endpoints support `"stream": true` (server-sent events).
Use the model `mock-error` to get a 500 response.

## Development

```sh
gofmt -l .      # must print nothing
go vet ./...
go test ./...   # CI also runs go test -race ./...
```

## Roadmap

- [x] C0/C1: skeleton, pass-through proxy, mock LLM
- [x] C2: record sessions to SQLite, list sessions
- [x] C3: strict replay mode (MVP)
- [x] C4: streaming record/replay with chunk timing
- [x] C5: divergence report, stats and session diff
- [ ] C6/C7: Python demo agent, docs

## License

MIT. See [LICENSE](LICENSE).

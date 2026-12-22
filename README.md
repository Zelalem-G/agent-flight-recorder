# Agent Flight Recorder (AFR)

A Go HTTP proxy that records and replays the traffic between AI agents and the APIs they call.

> **Status:** MVP. Milestones C0–C4 are done: a proxy that records traffic to SQLite, strict offline
> replay (with the original streaming pace if you want it), and a mock LLM server. Stats and
> `afr diff` (C5) are next.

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
`404` with `X-AFR-Replay: miss` and a JSON error of type `afr_replay_miss`; afr never guesses and
never returns a status that SDKs retry (5xx, 408, 409, 429). On Ctrl+C, replay prints how many
requests were served, hit, missed, and how many recordings were never used, and **exits with code 1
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
| `afr replay` | Serves a recorded session; never calls an upstream. Flags: `-session ID or NAME` (required), `-db`, `-config`, `-listen`, `-timing fast\|original`. Exits 1 if any request missed |
| `afr mock`   | Runs a deterministic mock LLM: `/v1/chat/completions`, `/v1/messages`, `/v1/models` |
| `afr version`| Prints the version                                                  |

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
- [ ] C5: stats and diff reports
- [ ] C6/C7: Python demo agent, docs

## License

MIT. See [LICENSE](LICENSE).

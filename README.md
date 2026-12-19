# Agent Flight Recorder (AFR)

A Go HTTP proxy that records and replays the traffic between AI agents and the APIs they call.

> **Status:** early development. Milestones C0–C2 are done: a proxy that records traffic to SQLite,
> and a mock LLM server. Replay (C3) is next.

## Quick start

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

## Commands

| Command      | What it does                                                        |
|--------------|---------------------------------------------------------------------|
| `afr record` | Runs the proxy, forwarding requests upstream and recording them. Flags: `-config`, `-db` (default `afr.db`), `-session NAME`, `-listen`, `-no-record` |
| `afr sessions` | Lists sessions; `show ID` lists a session's requests; `show ID SEQ` prints one in full |
| `afr replay` | Serves recorded responses (C3)                                      |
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
The longest matching prefix wins. `GET /_afr/health` is answered by the proxy itself.

## Recordings

Each `afr record` run is a session in a SQLite file (`afr.db` by default). Every request is stored with its response,
status, headers, timing and a hash of the body, including the full event stream for streamed responses.
You can query the file with any SQLite tool.

API keys are never written to disk: `Authorization`, `X-Api-Key`, `Api-Key`, `X-Goog-Api-Key` and cookie headers,
and `key`/`api_key`/`token`-style query parameters, are replaced with `[REDACTED]`.

## Mock LLM

The same request always gets the same response, which keeps recordings stable.
Both endpoints support `"stream": true` (server-sent events).
Use the model `mock-error` to get a 500 response.

## Development

```sh
go test ./...
go vet ./...
```

## Roadmap

- [x] C0/C1: skeleton, pass-through proxy, mock LLM
- [x] C2: record sessions to SQLite, list sessions
- [ ] C3: strict replay mode (MVP)
- [ ] C4: streaming record/replay
- [ ] C5: stats and diff reports
- [ ] C6/C7: Python demo agent, docs

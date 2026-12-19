# Agent Flight Recorder (AFR)

A Go HTTP proxy that records the traffic between AI agents and the APIs they call, and replays it.

- **Record mode:** agent requests flow through the proxy to the real API and are saved to SQLite.
- **Replay mode:** saved responses are returned instead of calling the real API.

Final deliverable: a public GitHub repo.

## Plan and status

We build one milestone at a time, each on its own branch (`feat/cN-<topic>`), merged to `main` when done.

| Week | Milestone | Scope | Status |
|------|-----------|-------|--------|
| 1 | C0, C1 | Skeleton, CLI, YAML config, pass-through proxy, mock LLM | ✅ Done (on `main`) |
| 2 | C2 | Record sessions to SQLite, `afr sessions` to list and inspect them | ✅ Done (`feat/c2-recording`) |
| 3 | C3 | Strict replay mode: match on method + path + body hash. MVP complete | ⏳ Next |
| 4 | C4 | Streaming record/replay with chunk timing | Planned |
| 5 | C5 | Stats, postmortem diff report on replay mismatches | Planned |
| 6 | C6, C7 | Python demo agent, README, docs | Planned |
| Later | | Read-only REST API | Planned |

## Commands

```sh
go build -o bin/afr ./cmd/afr      # build (bin/ is gitignored)
go test ./...                      # all tests
go vet ./...
gofmt -l .                         # must print nothing
```

Run locally: `afr mock` (port 9090), then `afr record -config afr.yaml` (port 8080), then send requests to `http://127.0.0.1:8080/mock/...`. Inspect with `afr sessions`, `afr sessions show ID`, `afr sessions show ID SEQ`.

## Layout

- `cmd/afr/`: CLI (`record`, `sessions`, `replay` stub, `mock`, `version`). Uses only the stdlib `flag` package, no CLI framework.
- `internal/config/`: YAML config loading and validation.
- `internal/proxy/`: reverse proxy, recording capture, secret redaction.
- `internal/store/`: SQLite schema and queries (sessions, interactions).
- `internal/match/`: request identity (`BodyHash`), shared by recording and replay.
- `internal/mock/`: deterministic mock LLM (OpenAI- and Anthropic-style, with SSE streaming).

## Decisions

- **Routing:** each route has a path prefix and an upstream; the longest prefix wins, matched on segment boundaries, and the prefix is stripped before forwarding. Uses `httputil.ReverseProxy` with `Rewrite` (not `Director`), so the Host header becomes the upstream host and client `X-Forwarded-*` headers are dropped. `/_afr/health` is answered by the proxy itself.
- **Streaming:** `FlushInterval: -1`. The response-capturing writer passes `Flush` through and implements `Unwrap`. Tests guard against buffering, both with and without recording.
- **SQLite driver:** `modernc.org/sqlite` (pure Go, no cgo), so it builds on Windows and 32-bit toolchains with no C compiler. One connection (`SetMaxOpenConns(1)`), WAL mode, `busy_timeout`. Schema version is kept in `PRAGMA user_version`; add migrations in `store.migrate`.
- **Sessions:** one `afr record` run is one session. Integer IDs. `ended_at` is set on graceful shutdown (Ctrl+C / SIGTERM). A session left without it shows as `open`: still running, or the process was killed.
- **Interactions:** `seq` is the arrival order within a session (an atomic counter in the proxy), unique per session. `path` is stored as the proxy received it, prefix included. The full request and response are stored, including the whole SSE stream for streamed responses.
- **Recording happens after the client has its response**, so recording never slows the agent. Tests that check recordings must wait for the write.
- **Body hash:** SHA-256 of canonical JSON (keys sorted, whitespace removed, numbers kept exactly as written); bytes as-is for non-JSON or invalid JSON. Query strings are not part of the match.
- **Secrets are redacted before storage:** `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, `Api-Key`, `X-Goog-Api-Key` headers, and the `key`/`api_key`/`apikey`/`access_token`/`token` query params. Recordings must be safe to commit or share.
- **gzip:** while recording, the proxy drops the client's `Accept-Encoding` so Go's transport decodes gzip and recorded bodies are plain text.
- **Timestamps:** stored as fixed-width RFC 3339 UTC text (`2006-01-02T15:04:05.000000000Z`) so they sort correctly as strings in SQL.
- **Mock LLM:** deterministic (the same body gives the same reply and IDs; `created` is fixed). The model `mock-error` returns a 500.

## Notes

- The module path `github.com/agent-flight-recorder/afr` is a placeholder. Change it with `go mod edit -module ...` and update the imports before publishing.
- The dev machine is Windows with a `windows/386` Go toolchain. `-race` needs cgo and is unavailable there.
- Git Bash `kill` force-terminates Windows processes instead of sending Ctrl+C, so it skips graceful shutdown. Use the in-process test in `cmd/afr/record_test.go` to exercise shutdown.
- `.gitattributes` forces LF line endings (gofmt expects LF).
- Commit messages: start with the milestone (`C2: ...`), then a short bullet summary.

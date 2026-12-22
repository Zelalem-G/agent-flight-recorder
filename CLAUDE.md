# Agent Flight Recorder (AFR)

Go proxy: records agent <-> API traffic to SQLite (`afr record`), serves it back offline (`afr replay`). Deliverable: public GitHub repo.

## Status

One milestone per branch (`feat/cN-<topic>`), merged to `main` when done.

| Milestone | Scope | Status |
|---|---|---|
| C0-C2 | Proxy, mock LLM, SQLite recording, `afr sessions` | Done (`main`) |
| pre-C3 | Completeness, fingerprint, schema v2, shutdown (`fix/pre-c3`) | In review |
| C3 | Strict replay, MVP (`feat/c3-replay`) | Done |
| C4 | Streaming replay with chunk timing | Next |
| C5 | Stats, divergence report (which JSON field), `afr diff A B` | Planned |
| C6-C7 | Python demo agent, docs | Planned |
| Later | Read-only REST API; JSON paths to ignore in matching | Planned |

## Commands

```sh
go build -o bin/afr ./cmd/afr
go test ./... && go vet ./... && gofmt -l .   # gofmt must print nothing; CI adds -race
```

Local run: `afr mock` (:9090), `afr record -session NAME` (:8080, send to `/mock/...`), then `afr replay -session NAME`.

## Layout

`cmd/afr/` is the CLI (stdlib `flag` only; `serve()` is the shared serve/shutdown path). `internal/`: `config`, `redact` (secret lists), `match` (fingerprint), `proxy` (record), `replay`, `store` (SQLite), `mock` (mock LLM).

## Binding decisions

- **Routing:** longest prefix wins, on segment boundaries; prefix stripped; escaped path preserved (`x%2Fy` stays). `httputil.ReverseProxy` with `Rewrite`. `/_afr/health` answered locally.
- **Streaming:** `FlushInterval: -1`; capturing writer passes `Flush` through, has `Unwrap`. Tests guard against buffering.
- **SQLite:** `modernc.org/sqlite` (no cgo). One connection, WAL, `busy_timeout`. Version in `PRAGMA user_version`; `migrations[i]` upgrades v*i* to v*i+1* in its own transaction. Never edit a released step. Schema: v2.
- **Sessions:** one `afr record` run = one session (integer ID). Bind the port before creating the session; end it in a `defer`. No `ended_at` shows as `open`.
- **Shutdown:** stop accepting; wait 5 s; `MarkShutdown` + `Server.Close` (cut exchanges recorded incomplete, reason `shutdown`); `Wait` up to 10 s; end session; close store last.
- **Interactions:** `seq` = arrival order (atomic), unique per session. `path` = escaped path as received, prefix included. Full bodies stored up to the limits, including whole SSE streams.
- **Recording is synchronous** (deferred, before the handler returns): shutdown draining and exactly-once depend on it.
- **Interrupted exchanges:** on `http.ErrAbortHandler` the deferred recorder recovers, records once as incomplete, re-panics.
- **Completeness:** `complete` + `incomplete_reason` (`proxy.Reason*`, comma-joined).
- **Fingerprint:** SHA-256 of length-prefixed, versioned parts: method, escaped path with prefix, canonical query (sorted by key, repeated values in order, `a+b` = `a%20b`), canonical body. Secret query values redacted first. No headers. Truncated request -> empty fingerprint, which never matches. Prefixes tie recordings to local route names (unsolved for shared cassettes).
- **Body hash:** canonical JSON (sorted keys, no whitespace, numbers as written); raw bytes for non-JSON, invalid JSON, or duplicate keys.
- **Size limits:** 32 MiB per body by default. Over the limit: forwarded intact, capture stops, `complete = false` (`truncated`). Oversized request bodies are streamed, never fully buffered.
- **Failed DB writes:** client still served; counted in `sessions.record_failures`, warned at shutdown.
- **Logging:** one line per request; never bodies, query strings, headers or credentials.
- **Redaction** of secret headers and query params (defaults in `internal/redact`, plus config lists) before storage and hashing. Recordings must be shareable.
- **Config:** one YAML document, unknown keys rejected. Upstreams: no userinfo, never echoed in errors.
- **gzip:** when recording, the client's `Accept-Encoding` is dropped so Go's transport decodes gzip. Only gzip is decoded.
- **Timestamps:** fixed-width RFC 3339 UTC text. **Mock:** deterministic; model `mock-error` returns 500.

## Replay (C3)

- `afr replay -session ID|NAME [-db] [-config] [-listen]`. The config supplies `listen`, `redact` and `limits` only; upstreams are ignored (logged once). Name lookup: unknown = error; shared name, or a numeric name that is also another session's ID = error listing candidates. No replayable interactions = startup error.
- **No network by construction:** `replay.Handler` has no client, transport, reverse proxy or URL. `construction_test.go` enforces it; e2e tests prove a fake upstream gets 0 calls and no API key is needed.
- DB opened read-only (`mode=ro`, `query_only`), never migrated (older schema: error, run `afr sessions` once).
- Fingerprint computed exactly as recording does (`parity_test.go`). Candidates: `complete = 1 AND fingerprint <> ''`. Startup loads fingerprint -> IDs (seq order); bodies fetched by ID per hit.
- Nth request with a fingerprint gets the Nth recording; claimed under a mutex; never reused.
- Hit: recorded status, headers, body; `X-AFR-Replay: hit`. Strip hop-by-hop headers (incl. those named in `Connection`) and `Content-Length`; strip `Content-Encoding` only if `gzip` (stored decoded; other encodings were stored encoded). SSE written whole, then flushed.
- Miss: 404, `{"error":{"type":"afr_replay_miss","message":...}}`, `X-AFR-Replay: miss`. Never 5xx/408/409/429; never a guess. Unreadable recording: 404 `afr_replay_error`, `X-AFR-Replay: error`. Unreadable request body: 400. Both count as misses.
- Shutdown prints requests, hits, misses, unused; exit 1 if any miss.

## Notes

- Module path is a placeholder; change with `go mod edit -module` before publishing.
- Dev machine: Windows, `windows/386` Go, no `-race` locally. Git Bash `kill` skips graceful shutdown; use the in-process tests.
- `.gitattributes` forces LF. Commit messages: `C3: ...` then a short bullet summary.

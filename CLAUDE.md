# Agent Flight Recorder (AFR)

Go proxy: records agent <-> API traffic to SQLite (`afr record`), serves it back offline (`afr replay`). Deliverable: public GitHub repo.

## Status

One milestone per branch (`feat/cN-<topic>`), merged to `main` when done. Commit whenever the tree is coherent and tests pass; never push.

| Milestone | Scope | Status |
|---|---|---|
| C0-C4 | Proxy, mock, recording, `afr sessions`, strict replay, chunk timing | Done (`main`) |
| C5 | Stats, divergence report (which JSON field), `afr diff A B` | Next |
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
- **SQLite:** `modernc.org/sqlite` (no cgo). One connection, WAL, `busy_timeout`. Version in `PRAGMA user_version`; `migrations[i]` upgrades v*i* to v*i+1* in its own transaction. Never edit a released step. Schema: v3.
- **Sessions:** one `afr record` run = one session. Bind the port before creating it; end it in a `defer`.
- **Shutdown:** stop accepting; wait 5 s; `MarkShutdown` + `Server.Close` (cut exchanges recorded incomplete, reason `shutdown`); `Wait` up to 10 s; end session; close store last.
- **Interactions:** `seq` = arrival order (atomic), unique per session. `path` = escaped path as received, prefix included. Full bodies stored up to the limits, including whole SSE streams.
- **Recording is synchronous** (deferred, before the handler returns). On `http.ErrAbortHandler` it recovers, records once as incomplete, re-panics.
- **Completeness:** `complete` + `incomplete_reason` (`proxy.Reason*`, comma-joined).
- **Fingerprint:** SHA-256 of length-prefixed, versioned parts: method, escaped path with prefix, canonical query (sorted by key, repeated values in order, `a+b` = `a%20b`), canonical body. Secret query values redacted first. No headers. Truncated request -> empty fingerprint, which never matches. Prefixes tie recordings to local route names (unsolved for shared cassettes).
- **Body hash:** canonical JSON (sorted keys, numbers as written); raw bytes if not JSON or duplicate keys.
- **Size limits:** 32 MiB per body by default. Over the limit: forwarded intact, capture stops, `complete = false` (`truncated`). Oversized request bodies are streamed, never fully buffered.
- **Failed DB writes:** client still served; counted in `sessions.record_failures`, warned at shutdown.
- **Logging:** one line per request; never bodies, query strings, headers or credentials. `ReverseProxy.ErrorLog` goes to slog.
- **Redaction** of secret headers and query params (defaults in `internal/redact`, plus config lists) before storage and hashing. Recordings must be shareable.
- **Config:** one YAML document, unknown keys rejected. Upstreams: no userinfo, never echoed in errors.
- **gzip:** when recording, the client's `Accept-Encoding` is dropped so Go's transport decodes gzip. Only gzip is decoded.
- **Timestamps:** fixed-width RFC 3339 UTC text. **Mock:** deterministic; model `mock-error` returns 500.
- **Chunks (v3):** `stream_chunks` = byte ranges into `response_body` (no copies), one per `statusWriter.Write`, `offset_ms` from the first byte. `text/event-stream` only; no SSE parsing. Same transaction as the interaction; must tile the body exactly (`store.ValidateChunks`); stop at the size limit. `ttfb_ms` -1 = no body or pre-v3. No backfill.

## Replay (C3-C4)

- `afr replay -session ID|NAME`. Config: `listen`, `redact`, `limits` only. Unknown or ambiguous session, or nothing replayable = startup error.
- **No network by construction:** `replay.Handler` has no client, transport or URL (`construction_test.go`).
- DB opened read-only (`mode=ro`, `query_only`), never migrated (older schema: error, run `afr sessions` once).
- Fingerprint computed exactly as recording does (`parity_test.go`). Candidates: `complete = 1 AND fingerprint <> ''`. Startup loads fingerprint -> IDs (seq order); bodies fetched by ID per hit.
- Nth request with a fingerprint gets the Nth recording; claimed under a mutex; never reused.
- Hit: recorded status, headers, body; `X-AFR-Replay: hit`. Strip hop-by-hop headers (incl. those named in `Connection`) and `Content-Length`; strip `Content-Encoding` only if `gzip` (stored decoded; other encodings were stored encoded). fast: SSE written whole, then flushed.
- Miss: 404, `{"error":{"type":"afr_replay_miss","message":...}}`, `X-AFR-Replay: miss`. Never 5xx/408/409/429; never a guess. Unreadable recording: 404 `afr_replay_error`, `X-AFR-Replay: error`. Unreadable request body: 400. Both count as misses.
- Shutdown prints requests, hits, misses, unused; exit 1 if any miss.
- `-timing fast|original` (default fast; anything else is a startup error). original writes each chunk at `offset_ms`, flushing, and stops when the request context ends; TTFB is not replayed. Streams without chunks: one chunk, logged once. Non-streamed: unaffected.

## Notes

- Module: `github.com/Zelalem-G/agent-flight-recorder`; remote `origin` on GitHub (user pushes).
- Dev machine: Windows, `windows/386` Go, no `-race` locally. Git Bash `kill` skips graceful shutdown; use the in-process tests.
- `.gitattributes` forces LF. Commit messages: `CN: ...` then a short bullet summary. No attribution trailer (no `Co-Authored-By`); see `.claude/settings.json`.

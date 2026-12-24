# Agent Flight Recorder (AFR)

Go proxy: records agent <-> API traffic to SQLite (`afr record`), serves it back offline (`afr replay`). Deliverable: public GitHub repo.

## Status

One milestone per branch (`feat/cN-<topic>`), merged to `main` when done. Commit whenever the tree is coherent and tests pass; never push.

| Milestone | Scope | Status |
|---|---|---|
| C0-C4 | Proxy, mock, recording, `afr sessions`, strict replay, chunk timing | Done (`main`) |
| C5 | Divergence report, `afr stats`, `afr diff` | Done (`feat/c5-insight`) |
| C6-C7 | Python demo agent, docs | Next |
| Later | Read-only REST API; JSON paths to ignore in matching | Planned |

## Commands

```sh
go build -o bin/afr ./cmd/afr
go test ./... && go vet ./... && gofmt -l .   # gofmt must print nothing; CI adds -race
```

Local run: `afr mock` (:9090), `afr record -session NAME` (:8080, send to `/mock/...`), then `afr replay -session NAME`.

## Layout

`cmd/afr/` is the CLI (stdlib `flag` only; `serve()` is the shared serve/shutdown path). `internal/`: `config`, `redact` (secret lists), `match` (fingerprint), `proxy` (record), `replay`, `store` (SQLite), `mock` (mock LLM), `diff` (the only diff engine), `stats`, `compare` (two sessions).

## Binding decisions

- **Routing:** longest prefix wins, on segment boundaries; prefix stripped; escaped path preserved (`x%2Fy` stays).
- **Streaming:** `FlushInterval: -1`; capturing writer passes `Flush` through, has `Unwrap`.
- **SQLite:** `modernc.org/sqlite` (no cgo). One connection, WAL, `busy_timeout`. Version in `PRAGMA user_version`; `migrations[i]` upgrades v*i* to v*i+1* in its own transaction. Never edit a released step. Schema: v3.
- **Sessions:** one `afr record` run = one session. Bind the port first.
- **Shutdown:** wait 5 s; `MarkShutdown` + `Server.Close` (cut exchanges: reason `shutdown`); `Wait` up to 10 s; end session; close store last.
- **Interactions:** `seq` = arrival order (atomic), unique per session. `path` = escaped path as received, prefix included.
- **Recording is synchronous** (deferred, before the handler returns). `http.ErrAbortHandler`: recover, record as incomplete, re-panic.
- **Completeness:** `complete` + `incomplete_reason` (`proxy.Reason*`, comma-joined).
- **Fingerprint:** SHA-256 of length-prefixed, versioned parts: method, escaped path with prefix, canonical query (sorted by key, repeated values in order, `a+b` = `a%20b`), canonical body. Secret query values redacted first. No headers. Truncated request -> empty fingerprint, which never matches.
- **Body hash:** canonical JSON (sorted keys, numbers as written); raw bytes if not JSON or duplicate keys.
- **Size limits:** 32 MiB per body by default. Over it: forwarded intact, `complete = false` (`truncated`).
- **Failed DB writes:** client still served; counted in `sessions.record_failures`.
- **Logging:** one line per request; never query strings, headers or credentials. Bodies: only the differing fields of a replay miss.
- **Redaction** of secret headers and query params (`internal/redact` plus config) before storage and hashing.
- **Config:** one YAML document, unknown keys rejected. No userinfo in upstreams.
- **gzip:** when recording, the client's `Accept-Encoding` is dropped so Go's transport decodes gzip. Only gzip is decoded.
- **Timestamps:** fixed-width RFC 3339 UTC text. **Mock:** deterministic; model `mock-error` returns 500.
- **Chunks (v3):** `stream_chunks` = byte ranges into `response_body`, one per `statusWriter.Write`, `offset_ms` from the first byte. `text/event-stream` only. Must tile the body exactly (`store.ValidateChunks`). `ttfb_ms` -1 = no body or pre-v3.

## Replay (C3-C4)

- `afr replay -session ID|NAME`. Config: `listen`, `redact`, `limits` only. Unknown/ambiguous session or nothing replayable = startup error.
- **No network by construction:** `replay.Handler` has no client, transport or URL (`construction_test.go`).
- DB opened read-only (`mode=ro`, `query_only`), never migrated (older schema: error).
- Fingerprint computed exactly as recording does (`parity_test.go`). Candidates: `complete = 1 AND fingerprint <> ''`.
- Nth request with a fingerprint gets the Nth recording; claimed under a mutex; never reused.
- Hit: recorded status, headers, body; `X-AFR-Replay: hit`. Strip hop-by-hop headers and `Content-Length`; `Content-Encoding` only if `gzip` (stored decoded).
- Miss: 404, `{"error":{"type":"afr_replay_miss","message","divergence"}}`, `X-AFR-Replay: miss`. Never 5xx/408/409/429; never a guess. Unreadable recording: 404 `afr_replay_error`; unreadable request body: 400; both count as misses.
- Exit 1 if any miss.
- `-timing fast|original` (default fast). original writes each chunk at `offset_ms`, flushing, and stops when the request context ends; TTFB is not replayed. Streams without chunks: sent whole.

## Insight (C5)

- **Diff:** parses with `match.DecodeJSON`, so no differences = same body hash. Arrays by position, one entry per extra item. Not JSON: `body_differs` with sizes. Values cut to 120 characters around the change.
- **Divergence:** nearest = complete, same method and path; fewest differences, then lowest seq; whole-body differences rank last; at most 50, closest in length. Never served. Query values hidden. Full in the log, 3 in the 404, one line per distinct request in the summary.
- **Stats:** usage read from stored bodies at stats time (no schema change), never estimated. Nearest rank; raw values under 5. No price list.
- **`afr diff`:** pairs by seq; exit 0 same, 1 different, 2 error. Ignores latency and headers.
- `--json` shapes are a contract: README, pinned by `cmd/afr/insight_test.go`.

## Notes

- Module: `github.com/Zelalem-G/agent-flight-recorder`; remote `origin` on GitHub (user pushes).
- Dev machine: Windows, `windows/386` Go, no `-race` locally. Git Bash `kill` skips graceful shutdown.
- `.gitattributes` forces LF. Commit messages: `CN: ...` then a short bullet summary. No attribution trailer (no `Co-Authored-By`).

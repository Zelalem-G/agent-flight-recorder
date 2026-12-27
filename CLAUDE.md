# Agent Flight Recorder (AFR)

Go proxy: records agent <-> API traffic to SQLite (`afr record`), serves it back offline (`afr replay`).

## Status

One milestone per branch (`feat/cN-<topic>`), merged to `main` when done. Commit whenever the tree is coherent and tests pass; never push.

| Milestone | Scope | Status |
|---|---|---|
| C0-C4 | Proxy, mock, recording, `afr sessions`, strict replay, chunk timing | Done |
| C5 | Divergence report, `afr stats`, `afr diff` | Done |
| C6 | Python demo agent, ignore paths, `-hide-values`, mock tools | Done |
| C7 | Launch: benchmarks, releases, Docker, docs, Compose demo | Done |
| Later | Read-only REST API | Planned |

## Commands

```sh
go build -o bin/afr ./cmd/afr
go test ./... && go vet ./... && gofmt -l .   # gofmt must print nothing; CI adds -race
```

## Layout

`cmd/afr/` is the CLI (stdlib `flag`; `serve()` is shared). `internal/`: `config`, `redact` (secret lists), `match` (fingerprint), `proxy` (record), `replay`, `store` (SQLite), `mock` (mock LLM), `diff` (the only diff engine), `stats`, `compare` (two sessions). `tools/loadtest`: benchmarks. `docs/`: the reference; the README is a landing page.

## Binding decisions

- **Routing:** longest prefix wins, on segment boundaries; prefix stripped; escaped path preserved (`x%2Fy` stays).
- **SQLite:** `modernc.org/sqlite` (no cgo). One connection, WAL, `busy_timeout`. Version in `PRAGMA user_version`; `migrations[i]` upgrades v*i* to v*i+1* in its own transaction. Never edit a released step. Schema: v3. `synchronous=NORMAL`: a power cut can lose the last ones.
- **Sessions:** one `afr record` run = one session. Bind the port first.
- **Shutdown:** wait 5 s; `MarkShutdown` + `Server.Close`; `Wait` up to 10 s; end session; close store last.
- **Interactions:** `seq` = arrival order (atomic). Recording is synchronous (deferred).
- **Fingerprint:** SHA-256 of length-prefixed, versioned parts: method, escaped path with prefix, canonical query, canonical body. Secret query values redacted first. No headers. Truncated request -> empty fingerprint, which never matches.
- **Body hash:** canonical JSON; raw bytes if not JSON or duplicate keys.
- **Size limits:** 32 MiB per body by default. Over it: forwarded intact, incomplete.
- **Logging:** one line per request; never query strings, headers or credentials. Bodies: only the differing fields of a replay miss.
- **Redaction** of secret headers and query params (`internal/redact` plus config) before storage and hashing.
- **Config:** one YAML document, unknown keys rejected.
- **gzip:** when recording, the client's `Accept-Encoding` is dropped so Go's transport decodes gzip. Only gzip is decoded.
- **Chunks (v3):** `stream_chunks` = byte ranges into `response_body`, one per `statusWriter.Write`, `offset_ms` from the first byte. `text/event-stream` only. Must tile the body (`store.ValidateChunks`).

## Replay (C3-C4)

- `afr replay -session ID|NAME`. Config: `listen`, `redact`, `limits`, `match` only.
- **No network by construction:** `replay.Handler` has no client, transport or URL (`construction_test.go`).
- DB opened read-only (`mode=ro`, `query_only`), never migrated (older schema: error).
- Fingerprint computed exactly as recording does (`parity_test.go`). Candidates: `complete = 1 AND fingerprint <> ''`.
- Nth request with a fingerprint gets the Nth recording; claimed under a mutex; never reused.
- Miss: 404 with `afr_replay_miss` and the divergence. Never 5xx/408/409/429; never a guess. Exit 1 if any miss.
- `-timing fast|original` (default fast). original writes each chunk at `offset_ms`; TTFB is not replayed.

## Insight (C5)

- **Diff:** parses with `match.DecodeJSON`, so no differences = same body hash. Arrays by position.
- **Divergence:** nearest = complete, same method and path; fewest differences, then lowest seq; at most 50 compared. Never served. Query values hidden. Full in the log, 3 in the 404.
- **Stats:** usage read from stored bodies at stats time (no schema change), never estimated. No price list.
- **`afr diff`:** pairs by seq; exit 0 same, 1 different, 2 error. Ignores latency and headers.
- `--json` shapes are a contract: `docs/commands.md`, pinned by `cmd/afr/insight_test.go`.

## Demo and ignore paths (C6)

- **Paths** (`match.Paths`): diff syntax plus `[*]`; a path covers its subtree. `Strip` before hashing must agree with `diff.Ignore` after a diff (`TestIgnoringAgreesWithMatching`).
- **`match.ignore_request_paths`** (default empty): stored fingerprints stay raw; replay recomputes its index at startup. `afr diff` uses it too.
- **`diff.ignore_response_paths`** adds to `compare.DefaultIgnoreResponsePaths` (never token counts). Never affects replay.
- **`examples/agent-python`:** pinned deps. Tests need `openai` (`AFR_PYTHON`; CI sets `AFR_REQUIRE_PYTHON`). `TestLiveGroqAgent` is opt-in: `AFR_LIVE=1` and `GROQ_API_KEY`, never in CI.

## Releasing (C7)

- The user tags; never create a tag or release. Tag a green `main` (`git tag -a vX.Y.Z -m vX.Y.Z`) and push the tag: `release.yml` tests, then publishes binaries, checksums and the image. A `-` makes a pre-release. Never move a pushed tag (the Go proxy caches it).
- Version: `-X main.version/commit/date`. Plain build = `dev`; `go install @vX` reads the build info.
- Docker: `release.yml` pushes `ghcr.io/zelalem-g/agent-flight-recorder` (amd64, arm64); `latest` only without `-`. CI runs `examples/docker-demo/check.sh` (offline replay). Demo images: `afr-demo-*`; `afr` is the user's own.
- Published numbers: `go run ./tools/loadtest`, medians with ranges, rounded against AFR. A recording is saved just after the client has its answer, so measure back to back.
- README commands must have been run; `docs/comparison.md` claims need a source.

## Notes

- Module: `github.com/Zelalem-G/agent-flight-recorder`; remote `origin` on GitHub (user pushes).
- Dev machine: Windows, `windows/386` Go, no `-race` locally. Git Bash `kill` skips graceful shutdown.
- `.gitattributes` forces LF. Commit messages: `CN: ...` then a short bullet summary. No attribution trailer (no `Co-Authored-By`).

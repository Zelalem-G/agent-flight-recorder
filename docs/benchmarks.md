# Benchmarks

Measured on 24 December 2026 on one laptop, plugged in, with a normal desktop running:

| | |
|---|---|
| CPU | Intel Core i7-8665U, 1.90 GHz, 4 cores, 8 threads |
| RAM | 16 GB |
| Disk | 512 GB SSD |
| OS | Windows 11 Pro 64-bit (10.0.26200), "Balanced" power plan, antivirus on |
| Go | 1.26.1 |

Everything was measured twice: with `GOARCH=amd64`, which is what the release binaries are, and with
`GOARCH=386`, because this machine's Go toolchain is the **32-bit** one, `windows/386`. The 32-bit numbers are as
valid, but a build of your own is probably 64-bit.

Reproduce them from a clone; nothing but Go is needed. It took about 10 minutes per architecture here:

```sh
go run ./tools/loadtest
```

For a rough answer in about a minute: `go run ./tools/loadtest -runs 1 -latency-requests 200 -load-requests 300`.

## How to read the tables

- The upstream is `afr mock` on the same machine, not streaming, with no delay: 1,090-byte requests and 351-byte responses.
  A real LLM takes hundreds of milliseconds or more, so there AFR's share is small.
- AFR, the mock and the load generator are separate processes that share one CPU. On a server with the load coming
  from elsewhere, throughput would be different.
- Every cell is the **median of 5 runs, with the lowest and highest run in brackets**. Latencies are rounded up and
  requests per second are rounded down.
- "Added by" is the percentile through AFR minus the same percentile without it, run by run. A negative value is noise.
- Requests on a connection follow each other without a pause. AFR saves a recording just after the client has its
  answer, so an agent that pauses between requests would not notice most of the recording cost.

## 64-bit (windows/amd64)

Latency in ms, one request at a time (5 runs of 1000 requests per target)

| | p50 | p95 | p99 |
|---|---|---|---|
| direct | 0.33 (0.31 to 0.36) | 0.60 (0.56 to 0.70) | 0.79 (0.71 to 1.16) |
| pass-through (-no-record) | 0.53 (0.50 to 0.61) | 0.87 (0.80 to 1.02) | 1.20 (1.01 to 1.82) |
| record | 9.43 (8.77 to 9.73) | 13.90 (12.91 to 15.20) | 55.62 (19.49 to 189.40) |
| **added by pass-through (-no-record)** | 0.21 (0.17 to 0.29) | 0.24 (0.11 to 0.46) | 0.32 (-0.14 to 1.10) |
| **added by record** | 9.12 (8.46 to 9.40) | 13.21 (12.32 to 14.50) | 54.71 (18.77 to 188.25) |

Requests per second (5 runs of 2000 requests)

| Concurrency | 1 | 10 | 50 |
|---|---|---|---|
| mock alone, no AFR | 3203 (2482 to 3354) | 15784 (10938 to 16653) | 14538 (14137 to 15088) |
| record | 87 (86 to 93) | 104 (68 to 107) | 100 (97 to 103) |
| replay | 2671 (2417 to 3012) | 6766 (6717 to 6972) | 6109 (4619 to 6504) |

## 32-bit (windows/386)

Latency in ms, one request at a time (5 runs of 1000 requests per target)

| | p50 | p95 | p99 |
|---|---|---|---|
| direct | 0.17 (0.16 to 0.26) | 0.38 (0.35 to 0.50) | 0.52 (0.49 to 0.82) |
| pass-through (-no-record) | 0.31 (0.30 to 0.51) | 0.54 (0.46 to 1.09) | 0.70 (0.64 to 1.67) |
| record | 7.73 (7.61 to 7.99) | 9.92 (8.98 to 12.35) | 54.25 (14.84 to 60.78) |
| **added by pass-through (-no-record)** | 0.15 (0.13 to 0.26) | 0.17 (0.07 to 0.60) | 0.20 (-0.16 to 1.01) |
| **added by record** | 7.57 (7.36 to 7.84) | 9.53 (8.63 to 11.86) | 53.44 (14.34 to 60.12) |

Requests per second (5 runs of 2000 requests)

| Concurrency | 1 | 10 | 50 |
|---|---|---|---|
| mock alone, no AFR | 2653 (2265 to 3087) | 14555 (12383 to 16861) | 14579 (14024 to 16972) |
| record | 79 (70 to 93) | 93 (56 to 109) | 87 (69 to 105) |
| replay | 1607 (1322 to 2536) | 5050 (4244 to 6047) | 3281 (2593 to 5498) |

## What limits recording

About 100 requests per second, whatever the concurrency. Every recording is its own SQLite transaction, and SQLite
waits until the disk has it (`synchronous=FULL`). In an experiment on the same machine (32-bit, 3 runs of 200 requests),
`synchronous=NORMAL` lowered the added median from 7.15 to 0.44 ms. AFR keeps the slower setting: a recording that
was reported as saved survives a power cut. An agent that waits for an LLM does not come near this limit; a load
test would.

## Replay against live

The [demo agent](../examples/agent-python), same machine and day, 32-bit build, home internet connection. Two Groq
calls (`openai/gpt-oss-20b`) and two Open-Meteo calls per run.

| | Live (2 runs) | Replay (5 runs) |
|---|---|---|
| Time to answer | 5.48 s and 6.48 s | 0.51 to 0.80 s |
| Tokens | 471 and 473 | 0 |

Python's start-up, 4 to 5 s on this machine either way, is not included. With so few runs these are examples, not
statistics.

## Test coverage

`go test -cover ./...`, with the Python agent test included:

| Package | Statements |
|---|---|
| `cmd/afr` | 81.6% |
| `internal/compare` | 91.5% |
| `internal/config` | 98.8% |
| `internal/diff` | 96.8% |
| `internal/match` | 93.8% |
| `internal/mock` | 90.4% |
| `internal/proxy` | 87.8% |
| `internal/redact` | 0.0% (no tests of its own; the proxy and replay tests use it) |
| `internal/replay` | 92.5% |
| `internal/stats` | 98.8% |
| `internal/store` | 71.7% |
| `tools/loadtest` | 10.7% |
| **Total** | **79.5%** |

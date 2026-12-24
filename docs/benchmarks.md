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

Reproduce them from a clone; nothing but Go is needed. It took about a minute and a half per architecture here:

```sh
go run ./tools/loadtest
```

For a rough answer in about ten seconds: `go run ./tools/loadtest -runs 1 -latency-requests 200 -load-requests 300`.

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
| direct | 0.16 (0.15 to 0.19) | 0.97 (0.25 to 1.09) | 1.12 (0.34 to 1.21) |
| pass-through (-no-record) | 0.28 (0.27 to 0.38) | 0.55 (0.43 to 0.62) | 0.92 (0.73 to 1.24) |
| record | 0.53 (0.49 to 0.64) | 1.08 (1.01 to 1.55) | 2.02 (1.49 to 3.53) |
| **added by pass-through (-no-record)** | 0.13 (0.12 to 0.23) | -0.39 (-0.52 to 0.31) | -0.13 (-0.42 to 0.40) |
| **added by record** | 0.38 (0.33 to 0.49) | 0.44 (0.10 to 0.76) | 1.16 (0.44 to 2.41) |

Requests per second (5 runs of 2000 requests)

| Concurrency | 1 | 10 | 50 |
|---|---|---|---|
| mock alone, no AFR | 5992 (5220 to 6745) | 22395 (20387 to 25370) | 22273 (18814 to 23412) |
| record | 811 (678 to 888) | 1225 (767 to 1571) | 1481 (862 to 1521) |
| replay | 2778 (2138 to 2985) | 5376 (3163 to 6764) | 5348 (2827 to 6217) |

## 32-bit (windows/386)

Latency in ms, one request at a time (5 runs of 1000 requests per target)

| | p50 | p95 | p99 |
|---|---|---|---|
| direct | 0.17 (0.17 to 0.19) | 0.55 (0.29 to 1.15) | 1.13 (0.38 to 1.31) |
| pass-through (-no-record) | 0.32 (0.31 to 0.40) | 0.64 (0.53 to 0.92) | 0.85 (0.82 to 2.24) |
| record | 0.63 (0.58 to 0.82) | 1.40 (1.06 to 2.28) | 2.07 (1.86 to 3.93) |
| **added by pass-through (-no-record)** | 0.16 (0.14 to 0.23) | 0.10 (-0.47 to 0.44) | 0.45 (-0.43 to 1.44) |
| **added by record** | 0.46 (0.41 to 0.63) | 0.79 (0.48 to 1.14) | 1.52 (0.95 to 2.62) |

Requests per second (5 runs of 2000 requests)

| Concurrency | 1 | 10 | 50 |
|---|---|---|---|
| mock alone, no AFR | 4805 (3903 to 5929) | 25055 (22062 to 25334) | 21824 (18362 to 23485) |
| record | 684 (605 to 834) | 1088 (851 to 1500) | 1148 (867 to 1487) |
| replay | 2249 (1937 to 2407) | 5153 (4616 to 5914) | 4586 (3828 to 5348) |

The p95 and p99 of the direct calls varied a lot between these runs, so the p95 and p99 of "added by" are mostly
noise. The p50 is the number to rely on. The README quotes the slower of the two builds.

## Durability, and what it costs

AFR saves every recording in its own SQLite transaction, in WAL mode with `synchronous=NORMAL`: it does not wait
until the disk has each one. If `afr` crashes or is killed, saved recordings are kept (this harness kills the recorder
and then replays everything it saved). After a power cut or a crash of the operating system the file is still valid,
but the last recordings can be missing.

Waiting for the disk every time (`synchronous=FULL`) was measured the same way on the same day, 64-bit: it added
9.12 ms (8.46 to 9.40) at the median, and recording stopped at about 100 requests per second.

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

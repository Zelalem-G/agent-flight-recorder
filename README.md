# Agent Flight Recorder (AFR)

[![test](https://github.com/Zelalem-G/agent-flight-recorder/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/Zelalem-G/agent-flight-recorder/actions/workflows/test.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/Zelalem-G/agent-flight-recorder)](go.mod)
[![licence: MIT](https://img.shields.io/badge/licence-MIT-blue)](LICENSE)

**A testing tool for AI agents. It is a proxy that records the traffic between an agent and its APIs once, then
replays it offline. When the agent's behaviour changes, it tells you which JSON field changed.**

<p align="center">
  <img src="docs/media/divergence.gif" width="800" alt="Animation of a replay with the API switched off. The agent asks &quot;What is the weather in Tokyo?&quot;. AFR answers 404 and names the field that differs: messages[0].content changed, recorded &quot;What is the weather in Paris?&quot;, received &quot;What is the weather in Tokyo?&quot;.">
</p>

The full demo: record, replay, and a changed prompt (an animated re-creation of real output).

https://github.com/user-attachments/assets/ba6d9059-6445-4a40-8355-1d67afaf71f6

| | Live | Replay |
|---|---|---|
| Time to answer, [real agent](#a-real-agent-recorded-once-and-replayed-for-free) | 5.48 to 6.48 s (2 runs) | 0.51 to 0.80 s (5 runs) |
| Tokens used | 471 and 473 | 0 |
| API key, internet | needed | not needed |

Added to each request, median of 5 runs (range): **0.16 ms** (0.14 to 0.23) when AFR only forwards, **0.46 ms** (0.41 to
0.63) when it records.

<sub>All numbers are from one laptop: Windows 11 Pro, Intel Core i7-8665U, 16 GB RAM, with a 32-bit build
(`GOARCH=386`). The live runs used a slow home connection. [Every number, and how to reproduce it](docs/benchmarks.md).</sub>

## Quick start

**Install** it in one of three ways:

- **Go 1.26+:** `go install github.com/Zelalem-G/agent-flight-recorder/cmd/afr@latest`
- **Docker:** `docker pull ghcr.io/zelalem-g/agent-flight-recorder:latest`, then [record and replay](docs/docker.md), or try the
  [offline Compose demo](examples/docker-demo)
- **A binary:** from the [Releases page](https://github.com/Zelalem-G/agent-flight-recorder/releases/latest)

```sh
# 1. Get a config with routes for OpenAI, Anthropic, Groq and a local mock
curl -fo afr.yaml https://raw.githubusercontent.com/Zelalem-G/agent-flight-recorder/main/afr.example.yaml

# 2. Record: run your agent against the proxy, then press Ctrl+C
afr record -session demo

# 3. Replay: run the same agent again, and get the same answers
afr replay -session demo
```

In Windows PowerShell, write `curl.exe` instead of `curl`. Point the agent at AFR by changing its base URL:

| API | Base URL |
|---|---|
| OpenAI | `OPENAI_BASE_URL=http://127.0.0.1:8080/openai/v1` |
| Anthropic | `ANTHROPIC_BASE_URL=http://127.0.0.1:8080/anthropic` |
| Anything else over HTTP | [add a route](docs/configuration.md) |

No API key? `afr mock` is a fake LLM on your machine: follow the [two-minute walkthrough](docs/mock.md).

> [!WARNING]
> Recordings contain your prompts and the API's responses. Treat `.db` files like logs that may hold sensitive
> data, and add `*.db` to your `.gitignore`. API keys in headers are never saved.
> [What is stored](SECURITY.md#what-a-recording-contains).

## A real agent, recorded once and replayed for free

[`examples/agent-python`](examples/agent-python) is a small weather agent: a model on Groq
(`openai/gpt-oss-20b`) calls a `get_weather` tool, which calls two Open-Meteo APIs. All four requests
go through AFR. The output below is from real runs.

**1. Record a live run**, with `afr record -session live` running:

```text
$ python agent.py "What's the weather in Bahir Dar?"
tool: get_weather({"city":"Bahir Dar"}) -> {"city": "Bahir Dar", "temperature_c": 26.7, "humidity_percent": 27, "wind_kmh": 16.6}
answer: The weather in Bahir Dar is warm at 26.7 °C with 27 % humidity and a 16.6 km/h wind.
```

**2. Replay it** with `afr replay -session live` and no API key. The agent prints exactly the same two
lines, and AFR reports:

```text
Replay summary (session 1 "live"):
  requests served: 4
  hits:            4
  misses:          0
  unused:          0 of 4 recordings
```

**3. Change the system prompt and replay.** The agent stops, and its own error says which field changed:

```text
$ python agent.py --system "You are a weather assistant. Use the tool, then answer like a pirate."
The model API answered 404: No recording in session 1 matches POST /groq/v1/chat/completions; the nearest of 2 candidates is seq 1, with 1 difference: messages[0].content changed: recorded "You are a weather assistant. Use the tool, then answer in one short sentence.", received "You are a weather assistant. Use the tool, then answer like a pirate."
```

**4. Compare two live runs.** Between them the weather changed, and `afr diff` shows that. It counts,
but does not list, the fields that are new on every call, such as response IDs and timings:

```text
$ afr diff live live-2
A:  session 1 "live"    4 requests
B:  session 2 "live-2"  4 requests

First different request: seq 4 (requests differ at 1 of 4 shared positions)
  messages[3].content changed: A "{\"city\": \"Bahir Dar\", \"temperature_c\": 26.7, \"humidity_percent\": 27, \"wind_kmh\": 16.6}", B "{\"city\": \"Bahir Dar\", \"temperature_c\": 26.5, \"humidity_percent\": 28, \"wind_kmh\": 16.6}"

Same request, different response: 1 of 4 shared positions
  seq 3
    current.relative_humidity_2m changed: A 27, B 28
    current.temperature_2m changed: A 26.7, B 26.5
    current.time changed: A "2026-12-24T13:15", B "2026-12-24T13:30"

12 volatile fields ignored in responses, 2 in requests (-no-ignore shows them).

               A       B       B - A
requests       4       4       +0
total latency  5774ms  4304ms  -1470ms
input tokens   372     372     +0
output tokens  101     99      -2
total tokens   473     471     -2
Tokens cover the 2 of 4 shared positions where both responses report usage.
```

The 2 ignored request fields are tool call IDs, listed in the config under
[`match.ignore_request_paths`](docs/configuration.md#ignoring-fields-that-change-on-every-run).

## How AFR compares

Record and replay is not a new idea. These are good tools, and one of them may suit you better:

| | Choose it over AFR for | What AFR does differently |
|---|---|---|
| [Hoverfly](https://github.com/SpectoLabs/hoverfly) | Simulating any API: editable simulations, flexible matching, injected latency and failures | On a miss, names the field *inside* the JSON body, not only `body` |
| [Reel](https://pypi.org/project/reel-vcr/) | pytest plugin, readable JSONL cassettes, secrets removed from bodies, web UI, prices | Works with any HTTP API, not only LLM providers. Its page does not describe naming the changed field |
| [Docker Agent](https://github.com/docker/docker-agent) (cagent) | Agents that already run on it: one flag, no proxy to start | Works with any agent whose base URL you can change |
| [llmreplay](https://github.com/dmallya93/llmreplay) | Claude Code and Codex: hooks, forking a recording at one turn | Explains a miss in the failed response itself, and stores streams as they arrived |

What AFR puts together:

- **The divergence report** reaches you inside the error your agent already prints.
- **`afr diff`** compares two whole runs, not only a request with its recording.
- **Streams keep their pace.** Every chunk is stored with its time; replay is instant, or as it was live.
- **Repeated requests stay in order.** The 2nd identical request gets the 2nd recording, and none is served twice,
  also when requests arrive at the same time. CI tests this with Go's race detector.

Most of these exist somewhere else too. [The detailed comparison](docs/comparison.md) has the sources, and what AFR
does not do.

## Documentation

- [Commands](docs/commands.md): every flag, the divergence report, `afr stats`, `afr diff`, `--json`
- [Configuration](docs/configuration.md): routes, redaction, limits, fields to ignore
- [Recordings](docs/recordings.md): what is stored, and how to look at it
- [Mock LLM](docs/mock.md): a walkthrough without an API key
- [Docker](docs/docker.md)
- [Benchmarks](docs/benchmarks.md), [demo script](docs/demo-script.md)
- [Contributing](CONTRIBUTING.md), [security](SECURITY.md)

**In CI on a public repository**, use `afr replay -hide-values`. A miss prints the prompt fields that changed, and
anyone can read those logs. [What it hides](docs/commands.md#public-ci-logs--hide-values).

## Licence

MIT. See [LICENSE](LICENSE).

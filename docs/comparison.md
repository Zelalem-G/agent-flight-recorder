# How AFR compares, in detail

Checked on 24 December 2026, from each project's own documentation or source, not by running them side by side.
If something is wrong or out of date, please open an issue.

## Hoverfly

[Hoverfly](https://github.com/SpectoLabs/hoverfly) simulates APIs of any kind, as a proxy or a web server.

- **Better than AFR:** years of use; [flexible matchers](https://docs.hoverfly.io/en/latest/pages/keyconcepts/matching/matching.html),
  simulations you can edit by hand, injected latency, random failures and rate limits, middleware in any
  language, Java bindings. AFR has none of that.
- **On a miss** it also [reports the closest match](https://docs.hoverfly.io/en/latest/pages/troubleshooting/troubleshooting.html),
  and says that `body` did not match. AFR goes on to say which field inside the JSON body, and both values.
- **Comparing:** its [diff mode](https://docs.hoverfly.io/en/latest/pages/keyconcepts/modes/diff.html) compares
  live responses with the simulation. `afr diff` compares two recordings, requests included.
- **The same request many times:** capture ignores duplicates unless you turn on its stateful mode, and a
  [sequence](https://docs.hoverfly.io/en/latest/pages/keyconcepts/state/sequences.html) that has ended repeats
  its last response. AFR always records each one, and one request too many is a miss.

## Reel

[Reel](https://pypi.org/project/reel-vcr/) is a record and replay proxy for the OpenAI, Anthropic and Gemini
APIs, written in Python. It is the closest to AFR. On the day we looked, its GitHub repository answered 404, so
this is from its page on PyPI (0.1.0, which calls itself pre-alpha).

- **Better than AFR:** a pytest plugin, cassettes in JSONL that you can read in a pull request, secrets and
  personal data removed from bodies, a web UI, prices for the major models, fuzzy matching.
- **The same idea:** streaming replayed with the recorded timing, ignored fields, a diff of two cassettes,
  statistics, 404 on a miss.
- **Different:** its page does not describe a miss that names the changed field. AFR works with any HTTP API,
  such as the weather API in the demo agent, not only LLM providers.

## Docker Agent (cagent)

[Docker Agent](https://github.com/docker/docker-agent), formerly cagent, runs agents defined in YAML. It can
[record a session with `--record` and replay it with `--fake`](https://www.docker.com/blog/deterministic-ai-testing-with-session-recording-in-cagent/).

- **Better than AFR:** nothing to set up, if your agent already runs on it: one flag, a readable YAML cassette,
  and random tool call IDs are ignored without configuration.
- **Different:** it is a feature of that runtime, for agents that run on it. AFR sits in front of any program
  that lets you change its base URL. When it simulates streaming, it waits
  [a fixed time between chunks](https://github.com/docker/docker-agent/blob/main/pkg/fake/proxy.go); AFR can
  repeat the recorded gaps.

## llmreplay

Two projects have this name.

[dmallya93/llmreplay](https://github.com/dmallya93/llmreplay) (`coding-agent-vcr` on PyPI, early alpha) is a proxy
for coding agents such as Claude Code and Codex.

- **Better than AFR:** hooks for Claude Code, secrets removed from bodies, parallel tool results matched in any
  order, a cassette can be forked at one turn and edited, a pytest marker.
- **The same idea:** ignored fields, and a `why` command that explains a miss.
- **Different:** AFR puts the explanation in the failed response itself, so it shows up in the agent's own
  error. Streams are [made up from the final message](https://github.com/dmallya93/llmreplay/blob/main/docs/alpha-limitations.md)
  on replay; AFR stores the stream itself, chunk by chunk.

[chrislernunes/llmreplay](https://github.com/chrislernunes/llmreplay) is a Python library that records inside
your process.

- **Better than AFR:** it also records tool calls that are not HTTP, random seeds and exceptions, and has a
  timeline UI, cost breakdown and regression suites.
- **Different:** it needs Python and a change to your code. AFR needs a changed base URL, in any language.

## What AFR does not do

- It does not remove secrets from bodies, only from headers and query parameters.
- Recordings are SQLite files: easy to query, but not readable in a pull request.
- No pytest plugin, no web UI, no fuzzy matching, no price list.
- Recording is slow for load tests: see [the numbers](benchmarks.md).

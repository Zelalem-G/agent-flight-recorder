# Contributing

Bug reports and small pull requests are welcome. For anything larger, please open an issue first.

```sh
go test ./...
go vet ./...
gofmt -l .      # must print nothing
```

- **Failing test first.** A fix or a feature starts with a test that fails without it. Say in the pull request
  how it failed.
- **Race detector.** CI runs `go test -race ./...`. Run it yourself if you can; it needs a C compiler, and a
  64-bit Go.
- **Python agent.** Its end-to-end test is skipped unless Python has the packages in
  `examples/agent-python/requirements.txt`. Set `AFR_PYTHON` to use a virtual environment. CI always runs it,
  against the mock.
- **Live test.** `AFR_LIVE=1` together with `GROQ_API_KEY` runs the agent against the real APIs (two Groq
  calls). It never runs in CI.
- **Dependencies.** Please do not add Go modules; the standard library, YAML and SQLite are enough so far.
- **Speed.** `go run ./tools/loadtest` measures it. See [docs/benchmarks.md](docs/benchmarks.md).
- Never commit a `.db` or `.env` file.

# Weather agent

One file, [`agent.py`](agent.py): a model on Groq calls a `get_weather` tool, the tool calls Open-Meteo, and
the model answers. Every request goes through AFR, each API on its own route.

You need Go, Python 3.10+ and a free [Groq](https://console.groq.com/keys) key in `GROQ_API_KEY`. Only
recording uses the key. Open-Meteo needs none.

## Record

Run these from the repository root. The fourth command keeps running, so give it its own terminal.

PowerShell:

```powershell
go build -o bin/afr.exe ./cmd/afr
Copy-Item afr.example.yaml afr.yaml
python -m pip install -r examples/agent-python/requirements.txt
.\bin\afr.exe record -session demo
python examples/agent-python/agent.py "What's the weather in Bahir Dar?"
```

macOS / Linux:

```sh
go build -o bin/afr ./cmd/afr
cp afr.example.yaml afr.yaml
python3 -m pip install -r examples/agent-python/requirements.txt
./bin/afr record -session demo
python3 examples/agent-python/agent.py "What's the weather in Bahir Dar?"
```

The second command replaces an existing `afr.yaml`. If you have your own, add the `groq`, `geocoding` and
`weather` routes from `afr.example.yaml` to it instead.

## Replay

Stop the recorder with Ctrl+C, then start `afr replay -session demo` in its place and run the agent again:
same answer, no network. To see that no key is needed, unset it first (`Remove-Item Env:GROQ_API_KEY`, or
`unset GROQ_API_KEY`).

Then change something, and the agent's error names the field that changed:

```sh
python examples/agent-python/agent.py --system "Answer like a pirate."
```

## Notes

- **Model:** `openai/gpt-oss-20b`. It is a production model on Groq, supports tool calling, and is the cheapest
  there that does. It makes one tool call at a time, which keeps the loop easy to follow.
- **`AFR_URL`** changes where the agent looks for AFR (default `http://127.0.0.1:8080`).
- **Comparing two live runs** with `afr diff`: the model makes up a new ID for each tool call. Uncomment
  `match.ignore_request_paths` in `afr.yaml` to ignore those IDs.

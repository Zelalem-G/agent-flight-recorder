# Docker Compose demo

The [Python agent](../agent-python) runs twice, in containers:

1. **Recorded**, against a fake LLM and a fake weather API. No API key is needed.
2. **Replayed**, on a network that has no internet access. The fakes are gone too. The agent prints the same answer,
   because AFR serves every response from the recording.

You need Docker with Compose (Docker Desktop has both). Run everything in this folder. The first command also builds
the two images, which takes a few minutes.

```sh
# 1. Record. Starts the fakes and AFR, then the agent
docker compose run --rm agent

# 2. Stop everything. The recording stays, in a volume
docker compose down

# 3. Replay, offline
docker compose run --rm agent-offline

# 4. Stop AFR, so that it prints its summary, and read it
docker compose stop replay
docker compose logs replay

# 5. Remove everything, the recording too
docker compose down -v
```

Steps 1 and 3 print the same two lines (and a time):

```text
tool: get_weather({"city":"mock city"}) -> {"city": "mock city", "temperature_c": 26.9, "humidity_percent": 31, "wind_kmh": 16.9}
answer: This is a mock answer based on the tool result: {"city": "mock city", "temperature_c": 26.9, "humidity_percent": 31, "wind_kmh": 16.9}
```

The city is "mock city" because the fake LLM makes up the arguments of its tool call. Step 4 ends with:

```text
Replay summary (session 1 "demo"):
  requests served: 4
  hits:            4
  misses:          0
  unused:          0 of 4 recordings
```

## Run `docker compose down -v` before you record again

`docker compose down` keeps the volume with the recording; `-v` deletes it. If you record twice into the same volume,
it holds two sessions named "demo". `afr replay -session demo` cannot know which one you mean, so it stops with an
error, and the agent reports that it cannot reach AFR.

## See that it is really offline

After step 3, try to reach the internet from the same network:

```sh
docker compose run --rm --entrypoint python agent-offline -c "import socket; socket.create_connection(('1.1.1.1', 443), 5)"
```

It fails with `Network is unreachable`. With `agent` instead of `agent-offline` it succeeds and prints nothing.

[`check.sh`](check.sh) runs the demo and checks all of this. CI runs it too.

## Files

| File | |
|---|---|
| [`compose.yaml`](compose.yaml) | The six services and two networks, with comments for Docker beginners |
| [`demo.yaml`](demo.yaml) | AFR's config: where each route goes |
| [`fake_weather.py`](fake_weather.py) | The fake weather API |

After you change the code or pull a new version, run `docker compose build`: Compose does not rebuild on its own.

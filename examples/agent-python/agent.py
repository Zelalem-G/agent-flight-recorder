"""A small weather agent whose every API call goes through Agent Flight Recorder.

    python agent.py "What's the weather in Bahir Dar?"

Run it once against `afr record`, then as often as you like against
`afr replay`: no network, no API key, the same answer.
"""

import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

import openai

AFR_URL = os.environ.get("AFR_URL", "http://127.0.0.1:8080")
# Only recording needs a real key. AFR never stores it, and replay ignores it.
API_KEY = os.environ.get("GROQ_API_KEY", "replay-needs-no-key")
# A production model on Groq that supports tools, and the cheapest that does.
MODEL = "openai/gpt-oss-20b"
SYSTEM_PROMPT = "You are a weather assistant. Use the tool, then answer in one short sentence."

TOOLS = [{
    "type": "function",
    "function": {
        "name": "get_weather",
        "description": "Get the current weather in a city.",
        "parameters": {
            "type": "object",
            "properties": {"city": {"type": "string", "description": "City name, without the country"}},
            "required": ["city"],
        },
    },
}]


def get_json(path, **params):
    """GET a JSON document through AFR. The first path segment picks the AFR route."""
    with urllib.request.urlopen(f"{AFR_URL}{path}?{urllib.parse.urlencode(params)}", timeout=30) as response:
        return json.load(response)


def get_weather(city):
    """The tool: look up the city's coordinates, then its current weather."""
    places = get_json("/geocoding/v1/search", name=city, count=1).get("results")
    if not places:
        return {"error": f"unknown city: {city}"}
    place = places[0]
    now = get_json("/weather/v1/forecast", latitude=place["latitude"], longitude=place["longitude"],
                   current="temperature_2m,relative_humidity_2m,wind_speed_10m")["current"]
    return {"city": place["name"], "temperature_c": now["temperature_2m"],
            "humidity_percent": now["relative_humidity_2m"], "wind_kmh": now["wind_speed_10m"]}


def run(question, system_prompt):
    """Ask the model, run the tools it asks for, and repeat until it answers."""
    client = openai.OpenAI(base_url=f"{AFR_URL}/groq/v1", api_key=API_KEY)
    messages = [{"role": "system", "content": system_prompt}, {"role": "user", "content": question}]
    for _ in range(5):  # a limit, in case the model never stops calling tools
        reply = client.chat.completions.create(
            model=MODEL, temperature=0, messages=messages, tools=TOOLS).choices[0].message
        if not reply.tool_calls:
            return reply.content
        calls = [{"id": c.id, "type": "function",
                  "function": {"name": c.function.name, "arguments": c.function.arguments}} for c in reply.tool_calls]
        messages.append({"role": "assistant", "tool_calls": calls})
        for call in reply.tool_calls:
            result = get_weather(**json.loads(call.function.arguments))
            print(f"tool: get_weather({call.function.arguments}) -> {json.dumps(result)}")
            messages.append({"role": "tool", "tool_call_id": call.id, "content": json.dumps(result)})
    sys.exit("The model kept calling tools without answering.")


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("question", nargs="?", default="What's the weather in Bahir Dar?")
    parser.add_argument("--system", default=SYSTEM_PROMPT, help="replace the system prompt")
    args = parser.parse_args()
    sys.stdout.reconfigure(encoding="utf-8")  # answers contain characters old Windows consoles lack
    sys.stderr.reconfigure(encoding="utf-8")

    try:
        urllib.request.urlopen(f"{AFR_URL}/_afr/health", timeout=5).close()
    except urllib.error.URLError:
        sys.exit(f"Cannot reach AFR at {AFR_URL}. Start `afr record` or `afr replay` first, or set AFR_URL.")

    started = time.perf_counter()
    try:
        answer = run(args.question, args.system)
    except openai.APIStatusError as err:  # includes AFR's 404 when a replay has no matching recording
        detail = err.body.get("message") if isinstance(err.body, dict) else None
        sys.exit(f"The model API answered {err.status_code}: {detail or err.message}")
    except urllib.error.HTTPError as err:
        sys.exit(f"The weather API answered {err.code}: {err.read().decode(errors='replace')}")
    print(f"answer: {answer}")
    print(f"({time.perf_counter() - started:.2f} s)", file=sys.stderr)


if __name__ == "__main__":
    main()

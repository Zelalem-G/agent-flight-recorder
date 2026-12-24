# Demo script: 90 seconds

A terminal demo against the mock LLM. It needs no API key and no network, so nothing outside your machine can
make it fail. Every command was run in Windows PowerShell 5.1.

## Before you record

**Screen recorder:** [OBS Studio](https://obsproject.com/). It is free, has no watermark or time limit, and can
crop to one window. The Snipping Tool built into Windows 11 (`Win+Shift+R`) is enough for a quick take.

**Terminal, so that it can be read on a phone:**

- One Windows Terminal window, dark background, **font size 24** (Settings > Profiles > Defaults > Appearance).
- About **80 columns by 20 rows**. Record at 1920x1080 and let the window fill the frame.
- Two tabs, not two panes: panes halve the width. Rename them `AFR` and `agent`.
- Turn on Do Not Disturb. Hide the taskbar and the prompt path (see `prompt` below).

**In both tabs**, in the same empty folder:

```powershell
function prompt { "> " }
```

**In the `AFR` tab**, make a config with one route. With `afr.example.yaml`, the list of routes fills half the
screen:

```powershell
"listen: 127.0.0.1:8080`nroutes:`n  - {name: mock, prefix: /mock, upstream: 'http://127.0.0.1:9090'}" | Out-File -Encoding ascii afr.yaml
```

**In the `agent` tab**, paste the "agent", a function that sends one question and prints the answer or the
error:

```powershell
function ask($question) {
  $body = @{ model = "mock-gpt"; messages = @(@{ role = "user"; content = $question }) } | ConvertTo-Json -Compress
  $reply = $body | curl.exe -s http://127.0.0.1:8080/mock/v1/chat/completions -H "Content-Type: application/json" -d "@-" | ConvertFrom-Json
  if ($reply.error) { Write-Host $reply.error.message -ForegroundColor Red } else { $reply.choices[0].message.content }
}
```

**In a third window that is not on screen**, start the mock:

```powershell
afr mock
```

Then clear both tabs with `cls`. Before every new take, delete the old recording: `Remove-Item demo.db`.

## The demo

### 0:00 to 0:10, the problem

Say: *"Testing an AI agent costs tokens, needs a key, and gives a different answer every time. This records it
once, and replays it."*

### 0:10 to 0:30, record

`AFR` tab:

```powershell
afr record -db demo.db -session demo
```

`agent` tab:

```powershell
ask "What is the weather in Paris?"
```

Point out: the agent only changed its base URL. Then in the `AFR` tab point at the `proxied` line: one request,
saved. Press **Ctrl+C**.

### 0:30 to 0:50, replay offline

Close the mock window on camera, or say that you did: *"The API is now gone."* `AFR` tab:

```powershell
afr replay -db demo.db -session demo
```

`agent` tab, press the up arrow and Enter:

```powershell
ask "What is the weather in Paris?"
```

Point out: the same answer, with no API behind it.

### 0:50 to 1:20, change one word

`agent` tab, press the up arrow, and change `Paris` to `Tokyo`:

```powershell
ask "What is the weather in Tokyo?"
```

**Stop talking for two seconds** so that people can read the red text. Point at `messages[0].content changed`:
*"Not just 'not found'. It names the field, what was recorded, and what it received."*

### 1:20 to 1:30, the ending

`AFR` tab, press **Ctrl+C**. Point at `misses: 1`. Then:

```powershell
$LASTEXITCODE
```

It prints `1`. Say: *"So CI fails when your agent's behaviour changes. Link below."*

## If something goes wrong

| You see | Do this |
|---|---|
| Nothing after `ask` | AFR is not running in the other tab |
| `session name "demo" matches 2 sessions` | `Remove-Item demo.db`, and record again |
| The first `ask` prints an error about the upstream | Start `afr mock` |

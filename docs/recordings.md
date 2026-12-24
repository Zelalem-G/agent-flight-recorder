# Recordings

Each `afr record` run is a session in a SQLite file (`afr.db` by default). Every request is stored with its response,
status, headers, timing and a fingerprint used for replay matching (method, path, query and body), including the full
event stream for streamed responses. You can query the file with any SQLite tool.

An exchange that was cut short is still stored, marked incomplete with a reason: the upstream or the agent disconnected,
afr was shutting down, the upstream could not be reached, or a body was larger than the recording limit.
`afr sessions show ID` lists that in the COMPLETE column. Replay will never serve an incomplete recording.

If the database cannot be written, the agent still gets its response; the lost recordings are counted, a warning is
printed when afr stops, and `afr sessions` shows the count in the UNSAVED column.

API keys are never written to disk: `Authorization`, `X-Api-Key`, `Api-Key`, `X-Goog-Api-Key` and cookie headers,
the `key`/`api_key`/`apikey`/`access_token`/`token`/`appid` query parameters, and anything listed under `redact`,
are replaced with `[REDACTED]`.

Recordings survive a crash of `afr`. After a power cut, the last few can be missing
([why](benchmarks.md#durability-and-what-it-costs)).

> [!WARNING]
> Bodies are stored as they are. A recording contains your prompts, the tool results and the API's answers,
> so treat a `.db` file like a log that may hold sensitive data. `.gitignore` in this repository excludes
> them. See [SECURITY.md](../SECURITY.md).

Look at a recording from the command line:

```sh
afr sessions              # list sessions
afr sessions show 1       # one session's requests
afr sessions show 1 1     # one request and response in full
```

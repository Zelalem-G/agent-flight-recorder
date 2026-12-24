# Security

## Reporting a vulnerability

Please report it privately, not in a public issue: open the repository's **Security** tab and choose
[**Report a vulnerability**](https://github.com/Zelalem-G/agent-flight-recorder/security/advisories/new).
Say what you did, what happened and which version (`afr version`) you used. Do not attach a real recording;
make one with `afr mock`. Fixes are made on the latest release only.

## What a recording contains

`afr record` writes to a SQLite file, `afr.db` by default. For every request it stores:

- the **request and response bodies, as they are**: prompts, tool arguments, tool results, the API's answers;
- the method, path, query string, status, headers and timing.

So a recording can hold personal data, or a secret that somebody pasted into a prompt.

**Replaced with `[REDACTED]` before anything is written:** `Authorization`, `X-Api-Key`, `Api-Key`,
`X-Goog-Api-Key` and cookie headers; the query parameters `key`, `api_key`, `apikey`, `access_token`, `token`
and `appid`; and whatever you list under [`redact`](docs/configuration.md).

**Not redacted:** anything inside a body or a URL path.

Treat `.db` files like logs that may hold sensitive data: do not commit or share one before you have looked
through it with `afr sessions show`. The file is not encrypted.

## Running AFR

- AFR listens on `127.0.0.1` by default and has **no authentication**. Anyone who can reach the port can use
  your upstream routes, and in replay can read the recorded answers. Do not expose it to a network.
- `afr replay` prints the prompt fields that changed. In public CI logs, use
  [`-hide-values`](docs/commands.md#public-ci-logs--hide-values).

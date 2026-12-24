# Configuration

`afr record` and `afr replay` read `afr.yaml`, or the file given with `-config`. Start from
[`afr.example.yaml`](../afr.example.yaml).

Each route maps a path prefix on the proxy to an upstream. The prefix is stripped before the request is forwarded:

```yaml
listen: 127.0.0.1:8080
routes:
  - name: openai
    prefix: /openai
    upstream: https://api.openai.com
```

`/openai/v1/chat/completions` → `https://api.openai.com/v1/chat/completions`.
In replay mode only `listen`, `redact`, `limits` and `match` are used; the routes are ignored. Use the same
`redact` and `limits` settings as when recording, or requests may not match.
The longest matching prefix wins. `GET /_afr/health` is answered by the proxy itself.
Upstream URLs must not contain a username or password, and the file must hold a single YAML document.

Optional settings (all shown with example values):

```yaml
# Extra secrets to replace with [REDACTED], on top of the built-in lists.
redact:
  headers: [X-Custom-Token]   # header names, case-insensitive
  query_params: [sig]         # query parameter names, case-insensitive

# How much of each body to record. Default 33554432 (32 MiB) each.
# Larger bodies are still forwarded in full; the recording keeps the first
# bytes and is marked incomplete ("truncated").
limits:
  max_request_body_bytes: 33554432
  max_response_body_bytes: 33554432
```

## Ignoring fields that change on every run

An agent that puts a request ID or a timestamp in the body misses on every replay. The report names the
field, for example `metadata.request_id`. Add it to `afr.yaml` and replay again; **there is no need to
record again**:

```yaml
match:
  ignore_request_paths:
    - metadata.request_id
    - messages[*].tool_call_id     # [*] is any array item
```

The listed fields are left out of both the recorded and the received body before matching. The recording
keeps them, and `afr diff` applies the same list to requests. The list is empty by default.

For responses, `afr diff` already ignores the fields that differed between identical live calls: `id`,
`created`, `system_fingerprint`, `usage.queue_time`, `usage.prompt_time`, `usage.completion_time`,
`usage.total_time`, `x_groq.id`, `x_groq.seed`, `choices[*].message.tool_calls[*].id` and
`generationtime_ms`. Token counts are always compared. Add your own like this:

```yaml
diff:
  ignore_response_paths:
    - metadata.trace_id
    - debug                        # a whole subtree
```

This list never affects replay. Ignored fields are counted in the output, and `-no-ignore` shows
everything. Paths are written as AFR prints them, starting at the first key; a key with dots or spaces is
written `["like.this"]`.

# The mock provider

`llm-gateway mock` is a stand-in for an LLM provider. It speaks the OpenAI chat-completions protocol (`POST /v1/chat/completions`) and the Anthropic Messages API (`POST /v1/messages`), so the gateway cannot tell it from the real thing. The faults below apply to both. Everything in this repository (tests, demo, CI) runs against it, which is why nothing here needs an account or a key.

It also does what a real provider cannot be asked to do: fail on command, in the ways a gateway has to survive.

```
llm-gateway mock -addr 127.0.0.1:9001 -name mock-openai
llm-gateway mock -name flaky -faults '{"error_rate":0.3,"latency_ms":50}'
```

Replies quote the question and name the provider, so a test or a demo can see who answered. Tokens are counted as words: crude, but deterministic. `max_tokens` is honoured. If `MOCK_API_KEY` is set, the mock demands it: as a bearer token on the OpenAI endpoint, as `x-api-key` on the Anthropic one. That is how the gateway's provider credentials are tested.

The Anthropic endpoint is strict where the real API is strict, so that a translation that gets something wrong fails a test instead of passing quietly: unknown fields, a missing or non-positive `max_tokens`, a temperature outside 0 to 1, empty text blocks, a `system` role inside `messages` and a missing `anthropic-version` header are all refused with Anthropic's error shape (`{"type": "error", "error": {"type": ..., "message": ...}}`), and an injected 529 reads as `overloaded_error`.

## Faults

Set at start with `-faults`, or changed while it runs with `PUT /__mock/faults` (the whole object is replaced). `GET /__mock/faults` shows the current ones, `GET /__mock/stats` the counters (`requests`, `failed`, `served`).

| Field | Effect |
|---|---|
| `error_rate` | Share of requests, 0 to 1, that fail. `1` is a provider that is down. Draws are seeded (`-seed`), so a run can be repeated. |
| `error_status` | Status of a failed request. Default 500. |
| `retry_after_seconds` | Sent as `Retry-After` with a failed request. |
| `latency_ms`, `jitter_ms` | Delay before the first byte. |
| `hang` | Accept the request and never answer it. |
| `chunk_delay_ms` | Pause between chunks of a streamed answer. |
| `cut_stream_after` | Close the connection abruptly after that many content chunks, as a crashed upstream would. |

```
curl -X PUT http://127.0.0.1:9001/__mock/faults -d '{"error_rate":1,"error_status":503}'   # take it down
curl -X PUT http://127.0.0.1:9001/__mock/faults -d '{}'                                     # bring it back
```

The control endpoints have no authentication. Keep the mock on localhost.

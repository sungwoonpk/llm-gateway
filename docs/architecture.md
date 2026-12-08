# Architecture

## One request, start to finish

```
client
  |  POST /v1/chat/completions   Authorization: Bearer <team key>
  v
gateway.ServeHTTP            request id, trace span, access log, metrics, usage ledger (when the request ends)
  |
  |-- authenticate           sha256(key) -> team and key id          401 invalid_api_key
  |-- read body              capped at max_body_bytes                413 request_too_large
  |-- chat.ParseRequest      model, messages, stream checked         400 invalid_request_error
  |-- route                  alias -> chain of targets               404 model_not_found
  |                          (also checks the team's allow-list)
  |-- limiter.Admit          reserve requests, tokens and dollars    429 rate_limit_exceeded
  |                          in one atomic step                      429 budget_exceeded
  v
router                       walks the chain: breaker check, call, retry with backoff,
  |                          next provider; see routing.md
  v
provider.Chat / provider.Stream      the adapter for that target
  |
  v
upstream (OpenAI, Ollama, Anthropic, mock ...)
  |
  v
Ticket.Settle                the reservation becomes what the request really used
```

A refused request never reaches a provider. The tests count the provider's requests to prove it.

## Packages

| Package | Job |
|---|---|
| `cmd/llm-gateway` | The command line: `serve`, `mock`, `keygen`, `demo`, `loadtest`, `bench`, `usage`. `selfstack.go` starts the in-process topology (two mocks and a gateway) that `demo`, `loadtest` and `bench` share. |
| `internal/chat` | The types everything agrees on: `Request`, `Provider`, `Stream`, `Chunk`, `UpstreamError`. No I/O. |
| `internal/config` | Strict JSON loading, defaults, and validation that reports every problem at once. |
| `internal/gateway` | The HTTP handler: auth, model lookup, relaying, error translation, the access log. Everything it derives from the configuration (keys, routes, limits, prices) lives in one immutable snapshot that a request takes when it starts and a reload replaces. |
| `internal/router` | The policy: which provider answers, retries and backoff, the circuit breaker and the retry budget per provider. See [routing.md](routing.md). |
| `internal/limiter` | The per-team requests, tokens and dollars: token buckets, budgets, the reservation and its settlement, a memory store and a Redis store behind one interface, and what to do when the store is down. See [limits.md](limits.md). |
| `internal/usage` | The ledger of what each key used (requests and how they ended, tokens, dollars) per UTC day and model alias: recording in memory, a once-a-second flush to a memory store or a Redis store behind one interface. See [usage.md](usage.md). |
| `internal/metrics` | The Prometheus collectors and what they are labelled with. See [observability.md](observability.md). |
| `internal/tracing` | OpenTelemetry setup: an OTLP/HTTP exporter, the sampler. The spans themselves are made in `internal/gateway/telemetry.go`, which is also the router's observer. |
| `internal/provider` | Adapters. `openai.go` speaks the OpenAI protocol (also Ollama), `anthropic.go` the Anthropic Messages API with a translation layer. `upstream.go` and `sse.go` are what they share. `build.go` creates them from the configuration. |
| `internal/loadgen` | The open-loop load generator and its statistics: exact percentiles, a timeline, phases cut at timed events. See [performance.md](performance.md) and [decision 0016](decisions/0016-open-loop-load-and-overhead-by-difference.md). |
| `internal/mock` | A provider stand-in with fault injection, speaking both protocols, see [mock-provider.md](mock-provider.md). |
| `internal/httpserve` | Serve until a context ends, then drain gracefully. |

The dependency direction is one way: `gateway` depends on `router`, `limiter`, `metrics` and `chat`, `router` and `provider` both depend on `chat`, and nothing depends on `gateway`. The router does not know what a provider is beyond the `chat.Provider` interface, so a new provider is a new file that implements it. Adding a provider with a different wire format means writing the translation in that file and a decoder for its stream events; the framing, the idle limit and the "ended before it said it was done" rule are shared (`sse.go`).

## Requests are rewritten, not rebuilt

`chat.ParseRequest` decodes only the fields the gateway acts on (`model`, `messages`, `stream`, `stream_options`) and keeps every other field as raw JSON. `Request.Body(model)` writes the same object back with the model swapped for the upstream's own name. A parameter the gateway has never heard of, such as a new tool option, still reaches the upstream untouched. Tests check this.

## Streaming

A streamed call goes through four steps, and the order matters:

1. The adapter sends the request and waits for the response headers. A non-2xx answer is an error here.
2. The router reads the first chunk before the gateway sends any status line. A provider that fails at the start is retried, or replaced by the next one in the chain, and the client never notices. If every provider fails, the client gets a real error status (502, 503, 504 and so on) instead of a 200 with an error in the body.
3. After the first chunk the gateway commits to `200 text/event-stream` and flushes every chunk as it arrives. A client that leaves cancels the request context, which cancels the upstream call.
4. If the stream breaks after that, the status line is gone, and switching provider would splice two different answers together. The gateway sends one `data: {"error": ...}` event and ends the body without `data: [DONE]`. A client that sees the stream end without `[DONE]` knows the answer is incomplete.

The adapter treats a stream that ends before `[DONE]` as truncated, never as finished. It also enforces an idle limit between chunks (`stream_idle_timeout`), because a provider that goes quiet would otherwise hold the connection open forever.

### Usage

Token counts come from the final usage chunk. The gateway always asks the upstream for it (`stream_options.include_usage: true`). If the client did not ask for it, the gateway keeps the numbers and drops that chunk, so a client sees exactly the stream it asked for.

## How upstream failures are reported

| Upstream | Client sees | Why |
|---|---|---|
| 429 | 429 `upstream_rate_limited`, with `Retry-After` | The caller can back off. |
| 401, 403 | 502 `upstream_auth_failed` | The client's request was fine. The gateway's own credential was refused, and that is not the client's to fix. The provider's message is not passed on. |
| every provider kept out by its circuit breaker | 503 `all_providers_unavailable`, with `Retry-After` | Nothing was called, so nothing failed. It will pass. |
| no provider in the chain can express the request | 400 `unsupported_by_provider` | The client can change the request, see [anthropic-translation.md](anthropic-translation.md). |
| other 4xx | the same status, `upstream_rejected_request`, with the provider's message | The client's request is the problem. |
| 5xx | 502 `upstream_error` | |
| timeout or idle stream | 504 `upstream_timeout` | |
| no answer, cut-off answer, not JSON | 502 `upstream_unreachable` | |

When a chain was tried, the status is that of the last provider that actually failed.

## Access log

One JSON line per request, written when the request ends: request id, method, path, status, outcome, duration, and where known the team, key id, model alias, the provider that answered, every attempt (`["mock-openai:http_503", "mock-anthropic:ok"]`), whether it fell back, whether it streamed, time to first token, and prompt and completion tokens, and `limited_by` (`key` or `team`) on a request that a limit refused. A circuit breaker changing state is logged separately, at WARN. It never contains a key, a header or any prompt text. Tests check that.

`outcome` is one of `ok`, `unauthorized`, `bad_request`, `too_large`, `model_not_found`, `rate_limited`, `budget_exceeded`, `limiter_unavailable`, `upstream_error`, `stream_error`, `client_gone`, and `usage_unavailable` for a usage report that could not be read. A client that leaves is `client_gone`, not an upstream failure.

# API

The gateway speaks the OpenAI chat-completions protocol, so an OpenAI SDK works by pointing its base URL at the gateway and its key at a team key.

```
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{"model": "smart", "messages": [{"role": "user", "content": "hello"}]}'
```

## Endpoints

| Endpoint | Auth | Meaning |
|---|---|---|
| `POST /v1/chat/completions` | team key | Plain and streamed (`"stream": true`) chat completions. Any other field is passed through. |
| `GET /v1/models` | team key | The aliases this team may use, in the OpenAI list shape, sorted. `owned_by` is always `llm-gateway`: which providers stand behind a model is not the client's business. |
| `GET /v1/usage` | team key | What the calling key has used, and what its team has used in all, by day and by model alias: requests and how they ended, tokens, dollars. `?from=2026-12-01&to=2026-12-06` (UTC days, at most 31, the month so far by default). Another key of the team is never shown. See [usage.md](usage.md). |
| `GET /healthz` | none | `200 ok` while the process runs. |

The operator's report of every team and key is not on this port. It is `GET /usage` on the metrics listener, see [usage.md](usage.md#the-operators-report).

## Response headers

| Header | Meaning |
|---|---|
| `X-Request-Id` | The caller's own `X-Request-Id` when it is at most 64 characters of letters, digits, `-`, `_` and `.`, otherwise a generated `req_...`. Matches the access log line. |
| `X-Trace-Id` | On a chat request, when tracing is on: the id of its trace, the caller's own when the request carried a `traceparent`. Look it up in the trace backend. |
| `X-Gateway-Provider` | The provider that answered. With a fallback chain, this is how to tell the first provider from a fallback. |
| `X-Gateway-Attempts` | How many calls were made to providers for this request, retries and failed providers included, providers skipped by an open circuit breaker not. |
| `X-RateLimit-Limit-Requests`, `X-RateLimit-Remaining-Requests`, `X-RateLimit-Limit-Tokens`, `X-RateLimit-Remaining-Tokens` | Only for a key or team that has those limits: the limit and what is left after this request's reservation. When both the key and its team have one, the one with less left. Also on a refusal. |
| `X-Budget-Remaining-Usd`, `X-Budget-Resets` | Only with a budget, the key's or the team's, whichever has less left: the dollars left after this request's reservation, and when the period ends. |
| `Retry-After` | On a 429 for a rate limit and on a 503: seconds to wait. Not on a budget refusal. |
| `X-Should-Retry` | `false` on a budget refusal, which retrying cannot fix before the period ends. The OpenAI SDKs honour it. |

## Errors

Every error has the OpenAI shape: `{"error": {"message": "...", "type": "...", "code": "..."}}`. The `code` is the stable part.

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request_error` | Body is not a JSON object, `model` or `messages` missing or wrong, `stream` not a boolean. |
| 401 | `invalid_api_key` | No key, a malformed header, or an unknown key. Comes with `WWW-Authenticate`. |
| 404 | `model_not_found` | The alias does not exist or this team may not use it. |
| 413 | `request_too_large` | Body above `max_body_bytes`. |
| 429 | `rate_limit_exceeded` | The key or its team is over its requests or tokens per minute; the message says which. `Retry-After` says when one more would fit. Nothing reached a provider. |
| 429 | `budget_exceeded` | The key's or the team's budget has no room for this request's worst case; the message says which, and when the period ends. `type` is `insufficient_quota`. |
| 503 | `usage_unavailable` | `GET /v1/usage` could not read the totals, because the store they are in cannot be reached. Requests are not affected. |
| 503 | `rate_limiter_unavailable` | The limit store is down and the gateway is set to `deny`, see [limits.md](limits.md#when-redis-is-down). |
| 400 | `unsupported_by_provider` | No provider in the chain can express the request, for example JSON mode (`response_format`) sent to a chain of Anthropic providers. |
| 429 | `upstream_rate_limited` | The provider is rate limiting the gateway. `Retry-After` is passed on. |
| 4xx | `upstream_rejected_request` | The provider rejected the request itself. |
| 502 | `upstream_error` | The provider answered 5xx. |
| 502 | `upstream_auth_failed` | The provider refused the gateway's credential. |
| 502 | `upstream_unreachable` | No answer, a cut-off answer, or an answer that is not JSON. |
| 503 | `all_providers_unavailable` | Every provider for this model is being kept out by its circuit breaker, so none was called. `Retry-After` says when the first will be tested. |
| 504 | `upstream_timeout` | The provider did not answer in time. |

When a chain was tried, the upstream codes above describe the last provider that actually failed.

For a streamed request a failure before the first chunk is one of the above. A failure after it arrives as a final `data: {"error": ...}` event with no `[DONE]` after it, see [architecture.md](architecture.md#streaming).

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
| `GET /v1/models` | team key | The aliases this team may use, in the OpenAI list shape, sorted. |
| `GET /healthz` | none | `200 ok` while the process runs. |

## Response headers

| Header | Meaning |
|---|---|
| `X-Request-Id` | The caller's own `X-Request-Id` when it is at most 64 characters of letters, digits, `-`, `_` and `.`, otherwise a generated `req_...`. Matches the access log line. |
| `X-Gateway-Provider` | The provider that answers this request. |

## Errors

Every error has the OpenAI shape: `{"error": {"message": "...", "type": "...", "code": "..."}}`. The `code` is the stable part.

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request_error` | Body is not a JSON object, `model` or `messages` missing or wrong, `stream` not a boolean. |
| 401 | `invalid_api_key` | No key, a malformed header, or an unknown key. Comes with `WWW-Authenticate`. |
| 404 | `model_not_found` | The alias does not exist or this team may not use it. |
| 413 | `request_too_large` | Body above `max_body_bytes`. |
| 429 | `upstream_rate_limited` | The provider is rate limiting the gateway. `Retry-After` is passed on. |
| 4xx | `upstream_rejected_request` | The provider rejected the request itself. |
| 502 | `upstream_error` | The provider answered 5xx. |
| 502 | `upstream_auth_failed` | The provider refused the gateway's credential. |
| 502 | `upstream_unreachable` | No answer, a cut-off answer, or an answer that is not JSON. |
| 504 | `upstream_timeout` | The provider did not answer in time. |

For a streamed request a failure before the first chunk is one of the above. A failure after it arrives as a final `data: {"error": ...}` event with no `[DONE]` after it, see [architecture.md](architecture.md#streaming).

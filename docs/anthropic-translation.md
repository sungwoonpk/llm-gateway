# Translating to the Anthropic Messages API

A provider with `"type": "anthropic"` takes the OpenAI-format request the client sent, translates it to the Anthropic Messages API, and translates the answer, streamed or not, back. A client never knows which kind of provider answered. This page says what survives the trip.

The rule behind it: a field that only tunes the answer may be dropped. A field that would change what the request means is refused with `unsupported_by_provider`, so that the router can try the next provider in the chain instead of answering something the client did not ask for. If no provider in the chain can express the request, the client gets a 400 saying which feature.

## Request

| OpenAI field | Anthropic | Notes |
|---|---|---|
| `model` | `model` | Replaced by the name configured for this target. |
| `messages` with `system` and `developer` roles | top-level `system` | Joined with a blank line. |
| `messages` with `user` and `assistant` roles | `messages` | A string or text parts. A single text part becomes a plain string. Empty messages are left out, because Anthropic refuses empty text blocks. |
| image parts (`image_url`) | `image` blocks | A base64 `data:` URL or an `https://` URL. Anything else is refused. |
| `max_tokens`, `max_completion_tokens` | `max_tokens` | Required by Anthropic. When the client sends neither, the provider's `default_max_tokens` (default 4096) is used. |
| `temperature` | `temperature` | OpenAI allows up to 2, Anthropic up to 1: values above 1 are clamped to 1. |
| `top_p` | `top_p` | |
| `stop` | `stop_sequences` | A string or a list of strings. |
| `user` | `metadata.user_id` | |
| `stream` | `stream` | |

**Dropped** (they tune or label the answer, and have no equivalent): `presence_penalty`, `frequency_penalty`, `seed`, `logit_bias`, `store`, `metadata`, `service_tier`, `stream_options`, and any field the gateway has never heard of. Anthropic refuses unknown fields, so these cannot be passed on as they are.

**Refused** (they change what the request means): `tools`, `tool_choice`, `functions`, `function_call`, `response_format` (JSON mode), `logprobs`, `top_logprobs`, `n` above 1, `audio`, `modalities` other than text, `prediction`, messages with the `tool` role or `tool_calls`, content parts other than text and images, images in system or assistant messages, and unknown roles. The values that mean "nothing asked for" and that some clients send on every request (`logprobs: false`, `tools: []`, `response_format: {"type": "text"}`, `modalities: ["text"]`, `tool_choice: "none"`, `n: 1`) are accepted.

Tool calls are the largest gap. Agents that use tools can still be served by an OpenAI-protocol provider in the chain, and a request with tools that reaches a chain of Anthropic providers only gets a 400.

## Answer

| Anthropic | OpenAI |
|---|---|
| `id` (`msg_...`) | `id` (`chatcmpl-...`) |
| text content blocks | `choices[0].message.content`, joined |
| `stop_reason`: `end_turn`, `stop_sequence`, `pause_turn` | `finish_reason`: `stop` |
| `max_tokens`, `model_context_window_exceeded` | `length` |
| `tool_use` | `tool_calls` |
| `refusal` | `content_filter` |
| `usage.input_tokens`, `usage.output_tokens` | `usage.prompt_tokens`, `usage.completion_tokens`, `usage.total_tokens` |

Non-text blocks in an answer (thinking, for example) are left out.

## Stream

| Anthropic event | OpenAI chunk |
|---|---|
| `message_start` | A first chunk with `delta: {role: "assistant", content: ""}`. The id, the model and the input tokens are kept from it. |
| `content_block_delta` with `text_delta` | A chunk with `delta: {content: "..."}`. |
| `message_delta` | A chunk with `finish_reason`. The output tokens are kept from it. |
| `message_stop` | A final chunk with `usage` and no `choices`, then the end. The gateway drops it again if the client did not ask for usage. |
| `error` | A failure of the stream, with the HTTP status Anthropic uses for that kind of error (`overloaded_error` is 529, `rate_limit_error` 429), so that the router treats it the same way. |
| `ping`, `content_block_start` and `content_block_stop`, thinking and tool deltas, events from the future | Nothing. |

A stream that ends before `message_stop` is truncated, never complete.

## Not verified against the real API

The translation is written from the public API documentation and tested against the mock in `internal/mock`, which is strict where the real API is strict (unknown fields, a missing `max_tokens`, a temperature above 1, empty text blocks, a system role inside `messages` are all refused). It has not been run against the real service, which needs an API key. Fields that the real API treats differently from the documentation would only show up there.

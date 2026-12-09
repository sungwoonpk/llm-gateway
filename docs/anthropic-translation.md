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
| `tools` | `tools` | `{"type": "function", "function": {name, description, parameters}}` becomes `{name, description, input_schema}`. The parameters must be a JSON schema of type object; none at all becomes an empty object schema. |
| `tool_choice` | `tool_choice` | `"auto"` is Anthropic's default and is not sent, `"required"` becomes `any`, `"none"` becomes `none`, `{"type": "function", "function": {"name": X}}` becomes `{"type": "tool", "name": X}`. |
| `parallel_tool_calls: false` | `disable_parallel_tool_use: true` | Inside `tool_choice`, which is sent as `auto` when the client chose nothing. |
| assistant `tool_calls` | `tool_use` blocks | After the message's text. The arguments, a string of JSON, are parsed into `input`; an empty string is `{}`. |
| messages with the role `tool` | `tool_result` blocks | Each in a user message, with the text of the result. Consecutive results go into one message, as Anthropic wants for parallel calls, and a user message right after them joins that message, after the results. |

**Dropped** (they tune or label the answer, and have no equivalent): `presence_penalty`, `frequency_penalty`, `seed`, `logit_bias`, `store`, `metadata`, `service_tier`, `stream_options`, `strict` on a function, and any field the gateway has never heard of. Anthropic refuses unknown fields, so these cannot be passed on as they are.

**Refused** (they change what the request means): `functions` and `function_call` (the legacy form of tools, also as a message role or inside a message), `response_format` (JSON mode), `logprobs`, `top_logprobs`, `n` above 1, `audio`, `modalities` other than text, `prediction`, content parts other than text and images, images in system or assistant messages, and unknown roles. About tools, specifically: a tool whose type is not `function`; a name that is not 1 to 64 letters, digits, `_` or `-`, or a name offered twice; parameters that are not an object schema; a `tool_choice` that names a tool that was not offered, or that is in any other shape (`allowed_tools`); a `tool_choice` other than `"none"` with no tools; a call with no id, or an id with characters Anthropic does not accept, or a type other than `function`; arguments that are not a JSON object; a result with no `tool_call_id`, or with anything but text; and a conversation that has calls or results in it but no `tools` beside it, which Anthropic refuses. The values that mean "nothing asked for" and that some clients send on every request (`logprobs: false`, `tools: []`, `response_format: {"type": "text"}`, `modalities: ["text"]`, `tool_choice: "none"`, `n: 1`) are accepted.

## Tool calls

A tool call survives the trip in both directions, streamed or not, and a conversation can move between an OpenAI provider and an Anthropic one in the middle of a tool exchange: the first provider asks for a call, the client runs it and sends the result, and a different provider answers. What a client should know:

- The ids are passed on as they are. An Anthropic call has an id that starts with `toolu_`, which the client sends back with the result, and Anthropic accepts the ids OpenAI makes (`call_` and letters and digits).
- Anthropic often says a sentence before it calls a tool. It arrives as `content` next to `tool_calls`, where OpenAI's own models usually send `content: null`. A message that is only calls has `content: null`.
- In a stream, the call arrives as OpenAI sends it: a first chunk with the id, the type and the name, then the arguments in pieces. Calls are numbered from 0 in the order they come, whatever blocks came before them. A call that has no arguments at all gets `{}`, so that a client that parses the arguments when the call is complete does not fail on an empty string.
- `finish_reason` is `tool_calls` when Anthropic stops with `tool_use`.
- The arguments are what the model made up for the schema. OpenAI's `strict` mode, which makes the model follow the schema exactly, is dropped because Anthropic has no equivalent, so a client that relied on it has to validate the arguments itself.
- A result is only text. Anthropic's `is_error` flag has no OpenAI equivalent and is never set.
- The gateway counts the tools of a request in its prompt estimate for token limits and budgets, since their definitions are text the model reads ([limits.md](limits.md)).

## Answer

| Anthropic | OpenAI |
|---|---|
| `id` (`msg_...`) | `id` (`chatcmpl-...`) |
| text content blocks | `choices[0].message.content`, joined |
| `stop_reason`: `end_turn`, `stop_sequence`, `pause_turn` | `finish_reason`: `stop` |
| `max_tokens`, `model_context_window_exceeded` | `length` |
| `refusal` | `content_filter` |
| `tool_use` blocks | `message.tool_calls`: `{id, type: "function", function: {name, arguments}}`, the `input` as a compact JSON string. `content` is `null` when there is no text. |
| `usage.input_tokens`, `usage.output_tokens` | `usage.prompt_tokens`, `usage.completion_tokens`, `usage.total_tokens` |

Non-text blocks in an answer (thinking, for example) are left out.

## Stream

| Anthropic event | OpenAI chunk |
|---|---|
| `message_start` | A first chunk with `delta: {role: "assistant", content: ""}`. The id, the model and the input tokens are kept from it. |
| `content_block_delta` with `text_delta` | A chunk with `delta: {content: "..."}`. |
| `content_block_start` of a `tool_use` block | A chunk with `delta: {tool_calls: [{index, id, type: "function", function: {name, arguments: ""}}]}`. |
| `content_block_delta` with `input_json_delta` | A chunk with `delta: {tool_calls: [{index, function: {arguments: "..."}}]}`. An empty piece is not forwarded. |
| `content_block_stop` of a tool block that got no input | A chunk with the arguments `{}`. |
| `message_delta` | A chunk with `finish_reason`. The output tokens are kept from it. |
| `message_stop` | A final chunk with `usage` and no `choices`, then the end. The gateway drops it again if the client did not ask for usage. |
| `error` | A failure of the stream, with the HTTP status Anthropic uses for that kind of error (`overloaded_error` is 529, `rate_limit_error` 429), so that the router treats it the same way. |
| `ping`, other `content_block_start` and `content_block_stop`, thinking deltas, events from the future | Nothing. |

A stream that ends before `message_stop` is truncated, never complete.

## Not verified against the real API

The translation is written from the public API documentation and tested against the mock in `internal/mock`, which is strict where the real API is strict (unknown fields, a missing `max_tokens`, a temperature above 1, empty text blocks, a system role inside `messages` are all refused, and for tools: a call without its result or a result without its call, results that do not come first in their message, tool blocks without `tools`, a `tool_choice` without tools). It has not been run against Anthropic's service, which needs an API key. It has run against Ollama's Anthropic-compatible endpoint, a real server that is not Anthropic's: a plain request, a stream and a tool call, see [development.md](development.md#against-a-real-model). Fields that the real API treats differently from the documentation would only show up there. For tools that means what the mock enforces is the author's reading of the documentation: the rule that tool blocks need `tools` beside them, the ordering of results, the `none` kind of `tool_choice`, and the characters allowed in an id. If one of them is wrong, a request that the mock accepts would be refused by the real API (a 400 that goes to the client, because it is a client error), or one that the real API accepts would be refused by the translation first. Nobody has seen how the real model chooses between text and a call, or how it breaks arguments into pieces in a stream: the mock always calls the first tool, and splits at every six bytes.

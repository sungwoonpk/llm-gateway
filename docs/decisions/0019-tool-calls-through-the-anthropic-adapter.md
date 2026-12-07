# 0019. Tool calls are translated, and the mock is as strict about them as the real APIs

## Decision

The Anthropic adapter translates tool calls in both directions, streamed or not. OpenAI's `tools`, `tool_choice` and `parallel_tool_calls` become Anthropic's `tools`, `tool_choice` and `disable_parallel_tool_use`. The `tool_calls` of an assistant message become `tool_use` blocks, and messages with the role `tool` become `tool_result` blocks at the start of a user message. An answer's `tool_use` blocks become `tool_calls`, and in a stream the `input_json_delta` events become pieces of the arguments. The table is in [anthropic-translation.md](../anthropic-translation.md).

What cannot be expressed is still refused, with `unsupported_by_provider`, so that the router tries the next provider: the legacy `functions`, tools that are not functions, parameters that are not an object schema, a `tool_choice` that names a tool that was not offered, arguments that are not a JSON object, ids Anthropic would not accept, and a conversation with calls or results but no `tools`.

The mock calls tools on both of its endpoints and the Anthropic endpoint refuses what the real API refuses about them. The gateway counts the tools of a request in its prompt estimate.

## Why

- Tool use is what agents do. A chain that ended in an Anthropic provider was a fallback for plain chat only, so the one traffic where a fallback matters most could not use it. Before this, a tool request that reached a chain of Anthropic providers got a 400, and the moment the OpenAI provider was down the agent stopped.
- A conversation has to be able to move between providers in the middle of an exchange, because that is when a provider happens to fail. That means both directions of every part (the call, the result, the history that carries them) and the same ids on both sides: the gateway passes ids through, and refuses the few that Anthropic would not take, so that another provider is tried instead of the client getting a 400 that it cannot do anything about.
- Refusing what cannot be expressed keeps the rule of decision 0010: a field that only tunes the answer is dropped, one that changes what the request means is not. `strict` only tightens how the model follows a schema, so it is dropped (and written down), where an unknown tool type or a `tool_choice` that names nothing the model has would change what the request means.
- A mock that only accepted tools would pass a translation that sent them wrong. The Anthropic endpoint refuses a result with no call, a call with no result, results that are not first in their message and tool blocks with no tools, so that a translation which gets the pairing wrong fails a test. The main rules (pairing, order, tools beside tool blocks, schemas, `tool_choice`) were each removed in turn to see that a test catches it; the rest of the checks (names, the text of a result) were not.
- Tool definitions can be most of a prompt. The estimate that reserves tokens and budget before an answer exists counted only the messages, so an agent with a large toolbox reserved far less than it used, and the settlement afterwards charged the difference. Counting the tools makes the reservation honest, for providers of both kinds.

## Costs

- **Not verified against the real API.** The translation follows the public documentation, and the mock enforces the author's reading of it. A rule that is wrong there (the need for `tools` beside tool blocks, the order of results, `none` as a kind of `tool_choice`, the pattern of ids) would show up only against the real service, as a request the real API refuses but the mock took, or one that the translation refuses and the real API would have taken.
- The mock always calls the first tool and splits arguments every six bytes. The real model decides for itself whether to call a tool, which one, and how its output is cut in a stream. A client or a translation that depends on something the mock never does would pass here and not there.
- `strict` is dropped: a client that relied on guaranteed arguments has to validate them. The translated answer can also carry text beside the calls, which OpenAI's own models rarely do.
- A tool result is text only, and Anthropic's `is_error` has no OpenAI equivalent.
- Tools make requests larger, and the estimate counts four bytes a token for them as for text. Schemas with long property names may be cheaper than that and compact ones dearer, which only changes how much is held back until the real count arrives.
- The legacy `functions` and `function_call` stay refused. They are deprecated, and clients that still send them are served by an OpenAI-protocol provider.

## Alternatives

- Drop `tools` for Anthropic and answer in text: the agent would get an answer that never calls a tool, and nothing would say why.
- Translate only requests without history, so that the first call works and the result does not: a conversation could not be continued on the provider that started it.
- Translate ids to the provider's own format and keep a table: a state to share between instances, to expire, and to lose. Ids pass through as they are, and the few that do not fit are refused.
- Make the mock lenient about the pairing of calls and results and leave that to the real API: the one rule most likely to be got wrong could then not be tested.

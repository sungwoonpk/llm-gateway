# 0010. The Anthropic adapter drops what only tunes the answer and refuses what changes its meaning

## Decision

The adapter translates text, system prompts, images, sampling parameters and stop sequences in both directions, streamed events included, see [anthropic-translation.md](../anthropic-translation.md). Fields that only tune the answer and have no equivalent (penalties, `seed`, `logit_bias` and the like) are dropped. Fields that would change what the request means (tools, JSON mode, several choices, audio) are refused with `chat.UnsupportedError`. The router treats that as "this provider cannot serve this request" and moves on without blaming the provider. If no provider in the chain can, the client gets a 400 `unsupported_by_provider`.

## Why

- Dropping a seed gives an answer that is slightly different from what was asked for. Dropping a tool definition gives an answer to a different question. The first is acceptable, the second is a silent wrong answer.
- Refusing as "unsupported" rather than as a client error keeps failover working: the same request may be perfectly valid for the next provider.
- A 400 for the client only when nothing in the chain can serve the request makes the cause visible, instead of a vague 502.
- Anthropic refuses unknown fields, so unlike the OpenAI adapter this one cannot forward what it does not understand and has to choose.

## Costs

- Tool calls, the main feature of agents, were not translated at first: a chain that ended in an Anthropic provider was a fallback for plain chat, not for tool use. That gap was closed later, see [decision 0019](0019-tool-calls-through-the-anthropic-adapter.md).
- Clamping a temperature above 1 to 1 changes the sampling a little. OpenAI allows up to 2 and Anthropic up to 1, and refusing the request would fail clients that did nothing wrong.
- **Not verified against the real API.** Only the mock has been used, which is strict where the real API is strict.

## Alternatives

- Pass unknown fields through: Anthropic would answer 400 for any extension field.
- Drop everything that does not fit, tools included: simple, and wrong in the way that is hardest to notice.
- Translate tools now: the right next step for agent traffic, and a milestone of its own (done in decision 0019).

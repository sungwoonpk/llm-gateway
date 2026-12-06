# 0006. The gateway always asks for the usage chunk, and hides it if the client did not

## Decision

For every streamed request the gateway sets `stream_options.include_usage` to true when it talks to the provider. If the client did not ask for usage, the final usage-only chunk (usage present, `choices` empty) is read and counted but not forwarded.

## Why

- Token counts are what budgets, rate limits and cost dashboards are built on (later milestones), and a stream is the only place they appear at the very end.
- A client that did not ask for usage may not expect a chunk with an empty `choices` list. Some SDKs index `choices[0]` and fail. The client should see exactly the stream it asked for.

## Costs

- A provider that ignores `include_usage` leaves the gateway without counts for streamed requests. The access log then has no token fields for them, and later milestones need an estimate as a fallback.
- One extra chunk travels from the provider to the gateway on every stream.

## Alternatives

- Count tokens locally from the streamed text: needs the model's tokenizer, and is only an estimate.
- Forward the usage chunk always: simpler, but changes what clients receive.

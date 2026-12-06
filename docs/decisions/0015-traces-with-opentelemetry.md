# 0015. Traces with OpenTelemetry: one span per step, none of the content

## Decision

Each chat request is one trace, joined to the caller's when the request carries a `traceparent` header. The root span is the request, with one child span for the limit check and one for every try of a provider. The trace context is passed on to the provider in a `traceparent` header. Spans are sent over OTLP/HTTP (`observability.tracing.otlp_endpoint`), batched, to any receiver such as Tempo; tracing is off unless configured. Requests other than chat completions, such as health checks, are not traced.

A span holds names from the configuration and counts: the team, the alias, the upstream model, the provider, the outcome, the token counts, the cost, the time to first token. It never holds a prompt, an answer, a header or a key.

## Why

- A request that retries and fails over crosses several providers, and the question an operator asks is which of them was slow or failed, and what happened next. One span per try answers it, with the outcome of each (`http_503`, `ok`), so a trace reads like the access log with times on it.
- The router tells an observer about each try, and the context the observer returns is the one the provider is called with. That is what puts the right span id into the `traceparent` the provider receives, so a provider that keeps its own trace can join it. Spans made after the fact from the access log could not do that.
- A prompt can hold anything a user typed, and spans are kept in a system with its own access rules, retention and readers. The tests build spans for a request that carries a prompt and an email address and check that neither appears anywhere in them.
- Attribute names follow the OpenTelemetry conventions for generative AI (`gen_ai.request.model`, `gen_ai.usage.input_tokens` and so on) where there is one, and `llm_gateway.*` for what only this gateway knows. Those conventions are still marked experimental upstream, so the names may change.
- A caller that has decided not to sample a trace is followed, and new traces are sampled at `sample_ratio` (1 by default, which is right for a demo and too much for a busy gateway).
- A failing exporter must not hurt requests: spans are exported in the background and dropped when the receiver is gone, and the failure is logged once in a while, as JSON, instead of once per batch.

## Costs

- The OpenTelemetry SDK and the OTLP exporter bring a good number of indirect dependencies (protobuf, gRPC's libraries among them), more than everything else in the module together.
- For a stream, the span of a try ends at the first chunk, because that is when the router has its answer. The request span covers the whole stream.
- A request that is refused before it reaches a provider still has a trace, because that is often the one an operator wants to look at.
- Shutdown waits up to five seconds to send what is still batched.

## Alternatives

- Only logs with a request id: nothing to look at across services, and no timing of a single try.
- gRPC for OTLP: more dependencies for no gain here. HTTP works with Tempo and with the collector.
- Putting the prompt in spans for debugging: it is the most useful thing in a trace and the most dangerous. If it is ever wanted, it should be an explicit, off-by-default switch with its own decision.

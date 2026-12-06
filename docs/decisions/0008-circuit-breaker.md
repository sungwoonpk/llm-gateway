# 0008. A circuit breaker per provider, judged by the outcome of streams

## Decision

Each provider has a circuit breaker shared by every request. `breaker_failures` failures in a row open it. While open the provider is skipped. After `breaker_open_for` one request at a time is let through to test it, and its result closes or reopens the breaker.

What counts: connection failures, timeouts, 5xx, and refusals of the gateway (401, 403, 404) count as failures. A 429 counts as nothing (busy, not broken). A 4xx about the request counts as a success (the provider answered correctly). A client that leaves counts as nothing.

For a stream the first chunk closes a half-open breaker but does not reset the count of failures. The end of the stream decides: a clean end is a success, a break is a failure.

## Why

- Without a breaker a dead provider costs a timeout on every request, and every retry adds load to a provider that is trying to recover.
- One test request at a time means a recovering provider is not hit by everything that was waiting.
- If the first chunk reset the count, a provider that starts every stream and cuts it halfway would never be counted as failing, because each start would erase the last break. A test caught exactly that.

## Costs

- A request skipped because of an open breaker may have succeeded. That is the trade: a few lost chances against not waiting on a provider that is known to be down.
- "In a row" means a provider that fails four times in five is never opened. A failure rate over a window is a later refinement.
- Between the moment a test request is let through and its first byte, every other request keeps skipping the provider. A test that never reports back, which would be a bug, is replaced after one open period, so a lost report cannot lock a provider out for ever.

## Alternatives

- A failure rate over a sliding window: better for flapping providers, more to tune and to explain.
- A breaker per target (provider and model): a model that is down on a provider that is otherwise fine would be caught, but the usual outage is the provider.

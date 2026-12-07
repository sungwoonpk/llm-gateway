# 0007. Which failures are retried, which move on, and which are the client's

## Decision

The router sorts every failure into one of three actions: retry on the same provider, move to the next provider, or return it to the client. The full table is in [routing.md](../routing.md). The rules behind it:

- A failure that may pass in a moment (a refused connection, a 5xx, a cut-off answer) is retried once, after a jittered backoff, and then the next provider is tried.
- A failure that will not pass by asking again (401, 403, 404, a timeout) moves to the next provider at once. A timeout has already cost a whole timeout, and asking again would double it.
- A rate-limited answer (429) moves on at once when there is another provider, since waiting helps only the provider. With no other provider a short `Retry-After` is honoured and a long one is not.
- A 4xx that says the request is wrong (400, 413, 422) goes back to the client unchanged. Another provider would say the same, and hiding it behind a fallback would only make the failure slower.
- A request that a provider cannot express (for example JSON mode sent to the Anthropic adapter) moves on without blaming the provider.
- The wait before a retry is full jitter: a random time up to a ceiling that doubles, capped. A `Retry-After` longer than the cap means move on.
- A request makes at most `max_total_attempts` calls across the whole chain, so the time to fail is bounded.

When the chain runs out, the client sees the error of the last provider that really failed, not a generic one. If nothing failed because every breaker was open, it is a 503 with `Retry-After`. If nothing failed because no provider could express the request, it is a 400.

## Why

- Retrying everything wastes time on failures that cannot pass, and retrying nothing gives up on blips that would.
- Treating a client mistake as a provider failure would open breakers and burn retries because of one bad request.
- Jitter keeps clients that failed together from retrying together.

## Costs

- The table is a judgement. A 404 can be a wrong model name (the gateway's configuration) and is treated as such, which is wrong if a provider ever answers 404 for a transient reason.
- A 4xx that a provider returns for a gateway-specific reason, such as a feature one provider lacks and another has, is returned to the client instead of tried elsewhere. Only the adapters' own "unsupported" refusals move on.

## Alternatives

- Retry on every non-2xx: simpler, and it would retry requests that can never succeed.
- Retry only the same provider: no failover, no point in a chain.

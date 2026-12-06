# 0013. When the limit store is down, the operator chooses

## Decision

`limiter.on_redis_error` sets what a request meets when Redis cannot be reached: `local` (the default) keeps limiting with a counter in this process, `allow` lets everything through, `deny` refuses with 503 `rate_limiter_unavailable`. A store that failed is left alone for `retry_redis_after` (2 s by default), after which one request tries it, while the others are handled by the policy until it answers. The gateway starts even when Redis is down. A team without limits never touches the store, so it is not affected by any of this.

## Why

- A gateway exists so that LLM traffic keeps flowing, and a rate limiter is a safeguard. Refusing all traffic because the safeguard's storage is down turns a small failure into a big one. But it is the operator's money and the operator's providers, so the choice is theirs, not the code's.
- `local` is the default because it keeps both properties as far as possible: traffic flows, and nobody gets unlimited use. Each instance then limits on its own, so the real ceiling is up to the number of instances times the limit until Redis is back. The log says when this starts and when it stops.
- `deny` is for a budget that must never be exceeded. `allow` is for a deployment where availability is everything.
- Without the pause after a failure, every request would wait for the connection timeout while Redis is down, and a dead store would make the whole gateway slow. With the pause, a request pays that once per window. Only one request probes, so a recovering Redis is not hit by everything at once.

## Costs

- In `local` mode the counters of the two sides, memory and Redis, are separate. When Redis comes back, what was used in the meantime is not added to it, and a budget spent in `local` mode is spent again. This is documented, and the gateway says so: it logs `rate limit store unavailable` when the store is first skipped and `rate limit store is back` when it is used again.
- A budget that was spent during the outage by a `local` or `allow` gateway may be overspent by the time Redis is back.

## Alternatives

- Fail closed always: simplest to reason about, the worst outage.
- Fail open always: a silent loss of the protection.
- Replay the local counts into Redis afterwards: more code, and the numbers would still be wrong for the time between.

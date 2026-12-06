# Routing, retries and failover

Each model alias has a chain of targets: a provider, and the name that provider knows the model by. The router walks the chain until a provider answers. This page is the policy; the reasons for it are in the decision records ([0007](decisions/0007-retry-and-failover-policy.md), [0008](decisions/0008-circuit-breaker.md), [0009](decisions/0009-retry-budget.md)).

## What happens to one request

For each target in order, up to `max_attempts_per_target` times:

1. If the provider's circuit breaker is open, skip it (recorded as `circuit_open`, not counted as an attempt).
2. Call it.
3. If it worked, done. If not, the error decides what happens next, see the table below.
4. To retry on the same provider the breaker must still be closed, the retry budget must have a retry to spend, and the router waits first: a random time up to an exponentially growing ceiling (`backoff_initial`, doubling, capped at `backoff_max`), or the provider's own `Retry-After` if that is longer and not above the cap.

Across the whole chain a request makes at most `max_total_attempts` calls, which bounds how long it can take to fail. If the chain runs out, the client gets the error of the last provider that actually failed.

## What each failure means

| What came back | Retried on the same provider | Moves to the next provider | Counts against the breaker |
|---|---|---|---|
| Connection refused, reset, answer cut off, answer not JSON | yes | after the retries | yes |
| Timeout, or a stream that went quiet | no (it already cost a whole timeout) | yes | yes |
| 408 and 5xx (500, 502, 503, 504, 529 ...) | yes | after the retries | yes |
| 429 | only if it is the last provider and the wait it asks for is short | yes, at once, when there is one | no (busy is not broken) |
| 401, 403, 404, 3xx | no (asking again changes nothing) | yes | yes (a wrong key fails every time) |
| `Retry-After` above `backoff_max` on a 5xx | no | yes | yes |
| Any other 4xx (400, 413, 422 ...) | no | no: the client gets it | no (the provider answered correctly) |
| "This provider cannot express the request" (see [anthropic-translation.md](anthropic-translation.md)) | no | yes | no |
| The client left | no | no | no |

A request error is not passed to another provider because another provider would say the same, and hiding it behind a fallback would only make the failure slower.

## Circuit breaker

One per provider, shared by every request.

- **Closed**: calls go through. Failures in a row are counted, and `breaker_failures` of them open the breaker. Any success resets the count.
- **Open**: the provider is not called for `breaker_open_for`. Requests skip it at no cost, which is the point: a dead provider costs one fast refusal instead of a timeout on every request, and it gets room to recover instead of a stream of retries.
- **Half-open**: after that time exactly one request is let through to find out. If it works the breaker closes. If it fails the breaker opens again for a whole new period. Only one test request runs at a time.

Every change of state is logged at WARN as `circuit breaker changed`.

## Slow calls

A breaker that counts only failures notices a provider that hangs only when the call times out: for `request_timeout`, 60 seconds by default, during which every request sent to it waits. With `slow_after` on a provider (off by default) the router also watches each call to it. A call that is still waiting for its answer after `slow_after`, which for a stream means its first chunk, is counted once as a failure against the breaker, and left running. It is not cancelled: it may still answer, and if it does the answer is used and the count is cleared like any success. If it ends in a failure, that failure is not counted a second time.

Once `breaker_failures` calls have waited that long, the breaker opens and later requests skip the provider at once. The requests that were already waiting are not helped: they wait for their own timeout and then move to the next provider. What `slow_after` changes is how many requests that is, roughly `slow_after` times the request rate plus `breaker_failures`, instead of `request_timeout` times the request rate. A slow call is recorded as a try with the outcome `slow` in `llm_gateway_upstream_attempts_total` and as an event on the request's trace, when it is first counted, in addition to the outcome the call ends with. A test call of a half-open breaker that turns slow reopens the breaker at once. The measurement is in [performance.md](performance.md#when-the-provider-hangs-instead-of-failing).

The setting is per provider because only the operator knows what is slow for it. Too short and healthy answers open the breaker (a plain request counts the whole generation, so a long answer is slow by this measure); too long and it does little. The configuration refuses a value that is not shorter than `request_timeout`.

## Hedging

`slow_after` stops later requests from joining a pile of calls waiting on a hung provider, but the calls already waiting still wait for their own timeout. With `hedge: true` on the provider (it needs `slow_after`), a call that turns slow also starts a call to the next provider in the chain, at once and without cancelling the first. Whichever answers first is used, and the other call is cancelled. For a stream, "answers" means its first chunk, and a stream that the loser had managed to open anyway is closed.

What it costs, and what limits that:

- A hedge is a second call, which on a real provider is a second bill. It is paid for from the slow provider's retry budget (about one for every ten requests to it, see below), so a provider that is merely slow, and would have answered, gets duplicated for at most about a tenth of its traffic.
- Once the slow calls have opened the provider's breaker, the provider is treated as down, and a hedge is then a failover that would have happened after the timeout anyway. It no longer needs the budget. Without that rule a pile of calls waiting on a hung provider would be rescued only as fast as the budget refills.
- A hedge goes only to the next target in the chain, only if that is a different provider whose breaker lets it through, and counts against `max_total_attempts` like any other try.
- The call that lost is not a failure of its provider: its breaker is not touched (the slow call was counted once when it turned slow). A half-open breaker whose test call was cancelled gets its test slot back.
- In the log a hedged request reads `a:hedge_lost b:ok` (or `a:ok b:hedge_lost` when the slow call answered after all), and `X-Gateway-Attempts` counts both calls. The outcome `hedge_lost` is in `llm_gateway_upstream_attempts_total`.

Hedging does not help against a provider that is slow for everyone, because the next one is probably not faster, and it makes no sense for requests whose answer takes long by nature: set `slow_after` above what is normal. The measurements are in [performance.md](performance.md#with-hedging).

## Retry budget

One per provider. Every request that reaches the provider earns `retry_budget_ratio` of a retry (default 0.1, so one retry per ten requests), saved up to `retry_budget_max` (default 10). A retry on the same provider spends one. When the budget is empty the retry is skipped (`retry_budget_exhausted`) and the router moves on.

Without a limit, a provider that starts failing gets every request twice, and the extra load meant to hide the failure deepens it. The budget keeps retries cheap while failures are rare and stops them once failures are common. **Moving to the next provider is not limited by the budget:** that is the way out of an outage, and limiting it would let only one request in ten escape.

## Streams

A streamed request counts as served by a provider only once its first chunk has arrived, because until then the client has seen nothing and another provider can take over unnoticed. Everything above applies up to that point, including retries and failover.

After the first chunk the provider is committed to. Switching would splice two different answers together, so a failure later in the stream is passed on as a final error event with no `[DONE]` (see [architecture.md](architecture.md#streaming)). The breaker is told how the stream ended: a clean end is a success, a break is a failure, a client that leaves is neither. A provider that starts every stream and cuts it halfway is therefore counted as failing, instead of being reset by its first chunk each time.

## What the client and the log see

| Where | What |
|---|---|
| `X-Gateway-Provider` | The provider that answered. |
| `X-Gateway-Attempts` | How many calls were made, skipped providers not counted. |
| Access log `provider`, `fallback` | The answering provider, and whether it was not the first in the chain. |
| Access log `attempts` | Every step, for example `["mock-openai:http_503", "mock-openai:circuit_open", "mock-anthropic:ok"]`. |
| 502 `upstream_error` and friends | The error of the last provider that actually failed. |
| 503 `all_providers_unavailable` | Every provider was being kept out by its breaker, so no call was made. `Retry-After` says when the first one will be tested. |
| 400 `unsupported_by_provider` | No provider in the chain can express the request. |

## Try it

`make demo` runs the whole story on mock providers: an outage, the retries, the failover, the breaker opening, the recovery and a second outage.

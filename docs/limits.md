# Limits and budgets

Each team can have a limit on requests per minute, a limit on tokens per minute and a dollar budget per day or month. All three are optional, and a team with none is never slowed down and never touches the limiter.

```json
"teams": [{
  "name": "search",
  "limits": { "requests_per_minute": 60, "tokens_per_minute": 40000, "budget_usd": 5, "budget_period": "day" },
  "keys": [ ... ]
}]
```

## Limits on a single key

A team's limits are shared by all its keys, so one busy service can use up everyone's allowance. A key may carry limits of its own, written the same way:

```json
"teams": [{
  "name": "search",
  "limits": { "requests_per_minute": 600, "budget_usd": 50 },
  "keys": [
    { "id": "web", "sha256": "..." },
    { "id": "batch-job", "sha256": "...", "limits": { "requests_per_minute": 60, "budget_usd": 5 } }
  ]
}]
```

`batch-job` may send 60 requests a minute and spend $5 a day, and its requests also count against the team's 600 and $50. A key without limits is held only to its team's. A key's budget needs prices for the same models a team's does: every model the key's team may use. Key ids must be unique within a team, because the counters are kept by id.

A request has to fit in both. The key is asked first, and if the team then refuses, the key's reservation is released completely, request included, so a key that the team keeps turning away does not lose capacity to requests that never ran. When the request ends, both are settled with the same real count ([decision 0017](decisions/0017-key-limits-and-a-usage-ledger.md)).

A refusal says which one it was: `key "batch-job" of team "search" is over its requests per minute limit`, or `team "search" is over ...`. The access log has `limited_by` (`key` or `team`), and `llm_gateway_limited_total` has a `key` label that is empty when the team refused.

## How a request is counted

1. The gateway estimates the request: its prompt (bytes of `messages` and `tools` divided by four) plus the longest answer it allows (`max_completion_tokens`, then `max_tokens`, then `limiter.default_max_output_tokens`). For a budget it prices that at the most expensive target in the model's chain.
2. One atomic step checks the three limits and charges them all, or refuses and charges nothing.
3. The request runs. When it ends, the estimate is replaced by the real count from the provider's usage numbers, and by the price of the target that answered.

The reasons behind each rule, and what they cost, are in [decision 0011](decisions/0011-reserve-then-settle.md). The short version of the edge cases:

| Case | What happens |
|---|---|
| The answer used less than the estimate | The difference is given back. |
| The answer used more | It is charged in full. The token bucket may go below zero, down to minus one bucket, and the team waits for it to refill. |
| The request fails before any answer is delivered | Everything is given back except the request itself. |
| A stream ends without its usage, for example the client left | Charged the prompt estimate plus the bytes delivered divided by four. |
| The estimate is larger than a whole bucket | Charged as one full bucket, and runs when the bucket is full. |
| A budget refuses a request that would have fit | It happens when the worst case does not fit: set `max_tokens` to make the estimate tighter. |

## Token buckets

Requests and tokens are token buckets. A bucket holds one minute's worth of its limit and refills continuously, so a limit of 60 requests a minute lets one more through every second, with no cliff at the top of the minute. A refusal says how long until it would fit, in `Retry-After`.

## Budgets

A budget is counted in millionths of a dollar, from the `price` of each target in the model chain (dollars per million tokens, for the prompt and for the answer). A team with a budget needs a price on every target it can reach; the configuration is refused otherwise. A period is a UTC day or month, and a new one starts from zero. The period is part of the key, so nothing has to be reset.

A refused budget is a 429 `budget_exceeded` with `X-Should-Retry: false` and no `Retry-After`: retrying will not help until the period ends, and the message says when that is.

## What the client sees

| Header | Meaning |
|---|---|
| `X-RateLimit-Limit-Requests`, `X-RateLimit-Remaining-Requests` | The request limit, and what is left after this request. |
| `X-RateLimit-Limit-Tokens`, `X-RateLimit-Remaining-Tokens` | The token limit, and what is left after this request's reservation. |
| `X-Budget-Remaining-Usd` | The budget left after this request's reservation. |
| `X-Budget-Resets` | When the budget period ends, as an RFC 3339 time. |

Only the limits that apply are reported. When a key and its team both limit something, the headers describe whichever has less left of it, because that is the one that will stop the client first. Refusals: 429 `rate_limit_exceeded` and 429 `budget_exceeded`, see [api.md](api.md).

## Where the counters live

Without a `limiter.redis` block they live in this process, which is right for one instance. With one, every instance that uses the same Redis shares them, so a team's or a key's limit holds however many instances there are. The Redis store does the check and the charge in one Lua script, and takes the time from the Redis server so that instances with different clocks still agree. See [decision 0012](decisions/0012-redis-for-shared-limits.md).

### When Redis is down

`limiter.on_redis_error` decides, see [decision 0013](decisions/0013-when-the-limit-store-is-down.md):

| Value | A request meets | The cost |
|---|---|---|
| `local` (default) | A counter in this process | Each instance limits on its own, so the ceiling is up to instances times limit until Redis is back. |
| `allow` | No limit | No protection at all while it lasts. |
| `deny` | 503 `rate_limiter_unavailable` | An outage of every team that has limits. |

The gateway starts even if Redis is down. A failed Redis is left alone for `retry_redis_after` and then one request tries it. The log says `rate limit store unavailable` and `rate limit store is back`.

## Not verified

- Never run against a managed Redis, a Redis Cluster or Redis with TLS. The keys are built for a cluster (the team name is in a hash tag), but that is untested, and the client is configured for a plain address with an optional password.
- The prices in the examples and the demo are made up.
- The token estimate is four bytes a token. It is wrong for other languages and for images, which only changes how much is held back until the real count arrives.

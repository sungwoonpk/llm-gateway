# 0009. Retries are limited by a budget, failover is not

## Decision

Each provider has a retry budget. Every request that reaches it earns `retry_budget_ratio` of a retry (default 0.1), saved up to `retry_budget_max` (default 10), and a retry on the same provider spends one. The budget starts full. Moving on to the next provider in the chain never spends from it.

## Why

- A provider that starts to fail would get every request twice if retries were free. The extra load meant to hide the failure deepens it, and a retry storm can turn a brownout into an outage.
- With a budget, a few failures among many requests are retried, and when failures are common the retries stop by themselves and the breaker and the next provider take over.
- Failover is the way out of an outage. If it were limited to one request in ten, nine in ten would fail while a perfectly good second provider sat idle. It also moves load to a different provider instead of adding to the struggling one.

## Costs

- A burst of failures larger than the saved-up budget goes without retries even when a retry would have worked.
- The allowance is kept per process. With several gateway instances each has its own, which is fine for a safety limit.

## Detail

The allowance is counted in thousandths of a retry. With floating point, adding 0.1 ten times gives 0.9999999999999999, a hair short of one retry after exactly ten requests, and a test caught that.

## Alternatives

- A fixed number of retries per request and nothing else: no protection against a retry storm.
- A budget on every extra attempt, failover included: protects the second provider too, and defeats the purpose of having one.

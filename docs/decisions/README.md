# Decisions

Why the gateway is built the way it is. Each record has the decision, the reasons, the costs and the alternatives.

| Choice | Reason |
|---|---|
| OpenAI chat-completions as the front door | Any SDK works by changing a base URL, and providers become interchangeable. [Decision 0001](0001-openai-compatible-front-door.md) |
| Go, with the proxy, routing and configuration on the standard library | Low overhead, many concurrent streams, little to patch. Redis, Prometheus and OpenTelemetry clients are the dependencies, each with its own decision. [Decision 0002](0002-go-standard-library-json-config.md) |
| Mock providers that can fail on command | A gateway is judged by what it does when a provider is slow, down or cut off. [Decision 0003](0003-mock-first-no-paid-services.md) |
| Fail over only before the first chunk of a stream | After that, switching would splice two answers together. [Decision 0004](0004-first-chunk-before-the-status-line.md) |
| Retry some failures, move on from others, return the client's own mistakes | [Decision 0007](0007-retry-and-failover-policy.md) |
| A circuit breaker and a retry budget per provider | A dead provider costs one fast refusal, and retries cannot become a storm. [0008](0008-circuit-breaker.md), [0009](0009-retry-budget.md) |
| Teams and models reload on SIGHUP, all or nothing, and each request keeps the configuration it started with | Adding a key must not cost the streams that are running. [Decision 0018](0018-reload-teams-and-models-on-sighup.md) |
| Usage kept per key and model alias, and read as a table | A group a caller cannot name cannot be grown by a caller. [Decision 0020](0020-usage-by-model-and-a-table-command.md) |
| Metrics on their own listener, with labels clients cannot grow; traces with a span per try and none of the content | [0014](0014-metrics-and-their-labels.md), [0015](0015-traces-with-opentelemetry.md) |
| Load that keeps its schedule, and overhead measured as a difference from a direct call | A closed loop hides stalls, and a bare number hides the noise. [Decision 0016](0016-open-loop-load-and-overhead-by-difference.md) |
| Reserve an estimate, then settle to the real count | A limit only holds under concurrency if it is charged before the answer exists. [Decision 0011](0011-reserve-then-settle.md) |
| Redis for limits shared between instances, and the operator picks what happens when it is down | [0012](0012-redis-for-shared-limits.md), [0013](0013-when-the-limit-store-is-down.md) |

## Also recorded

- [0005. Team keys are stored as SHA-256 hashes](0005-keys-stored-as-hashes.md)
- [0006. The gateway always asks for the usage chunk, and hides it if the client did not](0006-usage-chunk-is-ours.md)
- [0010. The Anthropic adapter drops what only tunes the answer and refuses what changes its meaning](0010-anthropic-translation-scope.md)
- [0017. Keys have limits of their own, and usage is a ledger](0017-key-limits-and-a-usage-ledger.md)
- [0019. Tool calls are translated, and the mock is as strict about them as the real APIs](0019-tool-calls-through-the-anthropic-adapter.md)

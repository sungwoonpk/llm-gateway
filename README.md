# llm-gateway

One OpenAI-compatible endpoint in front of several LLM providers. When a provider fails, the request moves to the next one in the chain. Teams get their own keys, model lists, rate limits and dollar budgets, streamed answers are relayed chunk by chunk, and every request leaves a log line, metrics and a trace. It is a demo project: everything runs against built-in mock providers, so it needs no account, no API key and no money.

Status: all five milestones of the [roadmap](docs/roadmap.md) are done. Under load, with the first provider taken down for a third of the run, every request was still answered; the gateway adds about 0.3 to 0.4 ms at p50 and about 1 ms at p99 over a call straight to the provider, on a laptop over loopback ([performance.md](docs/performance.md)).

## Why it is built this way

| Choice | Reason |
|---|---|
| OpenAI chat-completions as the front door | Any SDK works by changing a base URL, and providers become interchangeable. [Decision 0001](docs/decisions/0001-openai-compatible-front-door.md) |
| Go, with the proxy, routing and configuration on the standard library | Low overhead, many concurrent streams, little to patch. Redis, Prometheus and OpenTelemetry clients are the dependencies, each with its own decision. [Decision 0002](docs/decisions/0002-go-standard-library-json-config.md) |
| Mock providers that can fail on command | A gateway is judged by what it does when a provider is slow, down or cut off. [Decision 0003](docs/decisions/0003-mock-first-no-paid-services.md) |
| Fail over only before the first chunk of a stream | After that, switching would splice two answers together. [Decision 0004](docs/decisions/0004-first-chunk-before-the-status-line.md) |
| Retry some failures, move on from others, return the client's own mistakes | [Decision 0007](docs/decisions/0007-retry-and-failover-policy.md) |
| A circuit breaker and a retry budget per provider | A dead provider costs one fast refusal, and retries cannot become a storm. [0008](docs/decisions/0008-circuit-breaker.md), [0009](docs/decisions/0009-retry-budget.md) |
| Teams and models reload on SIGHUP, all or nothing, and each request keeps the configuration it started with | Adding a key must not cost the streams that are running. [Decision 0018](docs/decisions/0018-reload-teams-and-models-on-sighup.md) |
| Usage kept per key and model alias, and read as a table | A group a caller cannot name cannot be grown by a caller. [Decision 0020](docs/decisions/0020-usage-by-model-and-a-table-command.md) |
| Metrics on their own listener, with labels clients cannot grow; traces with a span per try and none of the content | [0014](docs/decisions/0014-metrics-and-their-labels.md), [0015](docs/decisions/0015-traces-with-opentelemetry.md) |
| Load that keeps its schedule, and overhead measured as a difference from a direct call | A closed loop hides stalls, and a bare number hides the noise. [Decision 0016](docs/decisions/0016-open-loop-load-and-overhead-by-difference.md) |
| Reserve an estimate, then settle to the real count | A limit only holds under concurrency if it is charged before the answer exists. [Decision 0011](docs/decisions/0011-reserve-then-settle.md) |
| Redis for limits shared between instances, and the operator picks what happens when it is down | [0012](docs/decisions/0012-redis-for-shared-limits.md), [0013](docs/decisions/0013-when-the-limit-store-is-down.md) |

## What it does

- Relays `POST /v1/chat/completions`, plain and streamed, and passes unknown request fields through untouched.
- Gives each model alias a chain of providers. The first answers while it is healthy, the others take over when it is not.
- Speaks the OpenAI protocol (also Ollama and anything that copies it) and the Anthropic Messages API, translated both ways, streams and tool calls included, so that a tool conversation can fail over from one to the other.
- Retries with jittered backoff, honours `Retry-After`, stops calling a provider that keeps failing (or, with `slow_after`, keeps hanging), lets one test request through to see when it is back, and can start the next provider early when a call turns slow (`hedge`).
- Authenticates team keys stored as SHA-256 hashes, with a model allow-list per team.
- Limits each team's requests and tokens per minute and its dollars per day or month, and a single key inside a team on top of that, in memory or through Redis so that several instances share one limit, and answers 429 with the headers OpenAI's clients read.
- Keeps a ledger of what each key used per day and model (requests and how they ended, tokens, dollars): a key reads its own at `GET /v1/usage`, and the operator reads every team, key and model from the metrics listener, or as a table with `llm-gateway usage`.
- Reads its teams, keys, limits and models again on SIGHUP, all or nothing, without dropping a request that is running.
- Translates failures into honest statuses (429, 502, 503, 504, 400) and never leaks provider credentials.
- Logs one JSON line per request: team, model, the provider that answered, every attempt, time to first token, tokens. Never a key or a prompt.
- Serves Prometheus metrics on a listener of its own and exports OpenTelemetry traces (a span for the request, the limit check and every try of a provider, with the trace context passed on to the provider). A Grafana dashboard is provisioned from files.

## Try it

```
make demo
```

That starts two mock providers and the gateway inside one process, and walks through a plain request, a stream, three refusals, an outage with retries and failover, the breaker opening and closing, everything going down, a rate limit and a budget running out. To run them as separate processes:

```
go build -o bin/llm-gateway ./cmd/llm-gateway
bin/llm-gateway keygen -id example                 # prints a key and a hash line
cp examples/gateway.json gateway.json              # paste the hash into it
bin/llm-gateway mock -name mock-openai &                         # :9001
bin/llm-gateway mock -addr 127.0.0.1:9002 -name mock-anthropic & # :9002
bin/llm-gateway serve -config gateway.json                       # the gateway, :8080
```

| To do this | Do this |
|---|---|
| Send a request | `curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $KEY" -d '{"model":"smart","messages":[{"role":"user","content":"hi"}]}'` |
| Take the first provider down | `curl -X PUT localhost:9001/__mock/faults -d '{"error_rate":1,"error_status":503}'` |
| See who answered | Look at the `X-Gateway-Provider` and `X-Gateway-Attempts` headers, or the `attempts` field of the log line |
| Add a fallback, change the retry policy or give a team limits | [docs/configuration.md](docs/configuration.md) |
| Point a model at Ollama | A provider with `base_url` `http://127.0.0.1:11434/v1`, see [examples/gateway.json](examples/gateway.json) |
| See the dashboard (needs Docker) | `make stack-up`, `make traffic`, then <http://127.0.0.1:3000>, see [docs/observability.md](docs/observability.md) |
| Send load, take a provider down and up, and read the success rate | `make loadtest` (output in [docs/performance.md](docs/performance.md)) |
| See who used how much, or what each model cost | `bin/llm-gateway usage -addr 127.0.0.1:9464` (add `-by model`), needs `observability.metrics_listen`, see [docs/usage.md](docs/usage.md) |
| Measure what the gateway adds to a request | `make bench` |
| Do the outage under load on the dashboard (needs Docker) | `make stack-up`, then `make failover`, with <http://127.0.0.1:3000> open |
| Run every check CI runs | `make check` |

## Docs

| Doc | Contents |
|---|---|
| [docs/routing.md](docs/routing.md) | What is retried, what fails over, the breaker, the budget, streams |
| [docs/observability.md](docs/observability.md) | Metrics, traces, the compose stack and the dashboard |
| [docs/performance.md](docs/performance.md) | An outage under load, what the gateway adds to a request at p50 and p99, how it was measured and what was not |
| [docs/limits.md](docs/limits.md) | Requests, tokens and dollars per team and per key, how they are reserved and settled, Redis, and what happens when it is down |
| [docs/usage.md](docs/usage.md) | The usage reports: what is counted, by day and model, a key's report, the operator's report and its table, where the totals are kept and what they are not |
| [docs/architecture.md](docs/architecture.md) | Request flow, packages, streaming, error mapping, the access log |
| [docs/configuration.md](docs/configuration.md) | Every setting |
| [docs/api.md](docs/api.md) | Endpoints, headers, error codes |
| [docs/anthropic-translation.md](docs/anthropic-translation.md) | What survives the translation to the Anthropic API, and what does not |
| [docs/mock-provider.md](docs/mock-provider.md) | The mock and its fault injection |
| [docs/development.md](docs/development.md) | Make targets, CI jobs, how it is tested |
| [docs/roadmap.md](docs/roadmap.md) | Milestones, what is missing, what is unverified |
| [docs/decisions/](docs/decisions/) | Why things are the way they are |

## Honest status

All tests (with the race detector) pass against the mocks, and CI runs the gateway and two mocks as separate processes, takes one provider down and checks that the answer still comes, runs two gateways against a real Redis to check that they share a limit and survive losing it, takes a provider down under load and checks the success rate it measures, and brings up the whole compose stack and checks Prometheus, Grafana and Tempo from outside, including that the dashboard's own success-rate query held through an outage. **Nothing has been run against OpenAI, Anthropic or a real Ollama server.**

# llm-gateway

[![CI](https://github.com/sungwoonpk/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/sungwoonpk/llm-gateway/actions/workflows/ci.yml)
[![CodeQL](https://github.com/sungwoonpk/llm-gateway/actions/workflows/codeql.yml/badge.svg)](https://github.com/sungwoonpk/llm-gateway/actions/workflows/codeql.yml)

**One address for your app to reach several AI providers. If one goes down, requests move to another, and every team stays inside its budget.**

Built with Go, Redis, Prometheus, OpenTelemetry and Grafana. It is a demo project that runs on built-in simulated providers, so trying it needs no account, no API key and no money.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/failover-dark.svg">
  <img src="docs/images/failover-light.svg" alt="Animation: requests go to Provider A, move to Provider B while A is down, and move back when it recovers" width="880">
</picture>

## What it solves

| Problem | What the gateway does |
|---|---|
| An AI provider has an outage and your app stops working | Sends the same request to a backup provider |
| A provider gets slow and users wait | Can also ask the backup and use whichever answers first |
| One team spends the whole AI budget | Limits requests, tokens and dollars for each team and key |
| Every AI vendor has its own API format | Takes the OpenAI format and translates it for Anthropic, streaming and tool calls included |
| Nobody knows where the money went | Records cost by team, key, model and day, with a live dashboard |

## Results

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/outage-dark.svg">
  <img src="docs/images/outage-light.svg" alt="Chart: the backup answers while the primary is down for 5 seconds, and all 750 requests are answered" width="880">
</picture>

| Measured | Result |
|---|---|
| Primary provider failing for 5 seconds, 50 requests a second | 750 of 750 requests answered |
| Primary provider hanging without an answer, slowest request | 10 s, down to 0.28 s with slow-call detection and hedging |
| Delay the gateway adds, at 500 requests a second | 0.3 to 0.4 ms for the median request, about 1 ms at p99 |

Measured on one laptop against simulated providers. How, and what was not measured: [performance.md](docs/performance.md).

## The live dashboard

![Grafana dashboard during an outage: success stays at 100 percent while answers move from one provider to the other and the circuit breaker opens](docs/images/dashboard.png)

A real run of the included stack (`make stack-up`, then `make failover`): the primary provider (yellow) was taken down and the backup (green) took over. 4,800 requests, all answered. The providers and the money are simulated.

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/request-dark.svg">
  <img src="docs/images/request-light.svg" alt="Diagram: a request is checked for its key, limits and budget, then sent to OpenAI or Anthropic, with Redis for shared limits and Grafana for monitoring" width="880">
</picture>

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
| Check the gateway against a real local model (free, needs Ollama) | `scripts/check-ollama.sh` |
| See the dashboard (needs Docker) | `make stack-up`, `make traffic`, then <http://127.0.0.1:3000>, see [docs/observability.md](docs/observability.md) |
| Send load, take a provider down and up, and read the success rate | `make loadtest` (output in [docs/performance.md](docs/performance.md)) |
| See who used how much, or what each model cost | `bin/llm-gateway usage -addr 127.0.0.1:9464` (add `-by model`), needs `observability.metrics_listen`, see [docs/usage.md](docs/usage.md) |
| Measure what the gateway adds to a request | `make bench` |
| Do the outage under load on the dashboard (needs Docker) | `make stack-up`, then `make failover`, with <http://127.0.0.1:3000> open |
| Run every check CI runs | `make check` |

## Docs

| Doc | Contents |
|---|---|
| [docs/features.md](docs/features.md) | Everything the gateway does, in detail |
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
| [docs/decisions/](docs/decisions/README.md) | Why things are the way they are |

## Honest status

Everything is tested against the simulated providers, and CI also runs the gateway as separate processes, against a real Redis, and with the whole monitoring stack ([development.md](docs/development.md)). It has also run against a real model, llama3.2 on Ollama: plain, streamed and tool-call requests, a fallback to it, and the Anthropic translation against Ollama's Anthropic-compatible endpoint ([check-ollama.sh](scripts/check-ollama.sh)). **Nothing has been run against OpenAI's or Anthropic's own services.** What is missing: [roadmap.md](docs/roadmap.md#what-is-not-there-yet).

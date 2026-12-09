# Development

Needs Go 1.26 or newer. The dependencies are a Redis client and miniredis for tests ([0012](decisions/0012-redis-for-shared-limits.md)), the Prometheus client ([0014](decisions/0014-metrics-and-their-labels.md)) and OpenTelemetry ([0015](decisions/0015-traces-with-opentelemetry.md)); `go` downloads them on first use.

| To do this | Run |
|---|---|
| Build the binary into `bin/` | `make build` |
| Run the tests | `make test` |
| Run them with the race detector | `make race` |
| See total coverage | `make cover` |
| Run every check CI runs on the code | `make check` |
| Watch the whole thing work | `make demo` |
| Send load, take a provider down and up, see the success rate | `make loadtest` ([performance.md](performance.md)) |
| Measure what the gateway adds to a request | `make bench` |
| Start the gateway with Redis, Prometheus, Tempo and Grafana (needs Docker) | `make stack-up`, then `make traffic`, then open <http://127.0.0.1:3000>; `make stack-down` removes it |
| Take a provider down under load against that stack | `make failover`, with the dashboard open |

`make lint` and `make vuln` need `staticcheck`, `errcheck`, `gosec` and `govulncheck`: `go install` each of `honnef.co/go/tools/cmd/staticcheck`, `github.com/kisielk/errcheck`, `github.com/securego/gosec/v2/cmd/gosec` and `golang.org/x/vuln/cmd/govulncheck`.

## CI

| Job | What it proves |
|---|---|
| Format, vet, staticcheck and tests | gofmt, `go vet`, staticcheck, errcheck, gosec, the race-detector test run with a real Redis next to it (`LLM_GATEWAY_TEST_REDIS`), a check that the store tests really ran against it, and a coverage floor of 85%. |
| Known vulnerabilities | `govulncheck` on the code and the standard library it uses. |
| Build for each target | The binary builds for Linux (amd64, arm64), macOS (arm64) and Windows (amd64). |
| The demo shows what it claims | `llm-gateway demo` runs and its output shows the outage, the failover, the breaker opening and closing, the 503 when everything is down, a rate limit refusing before a provider is reached, and a budget running out. |
| Separate processes | Two mocks and the gateway start as three processes. A request goes through with a generated key and a wrong key is refused. The first provider is taken down over HTTP: the same request is answered by the second, through the Anthropic translation, for a plain and a streamed request. What was sent so far is read back with `llm-gateway usage` (a row for the key, one for the model, a `none` row for a model the client made up and no row of its own for its name). A team is added to the file and SIGHUP makes its key work on the running gateway, then a broken file is refused and both keys still work. SIGTERM stops the gateway with exit code 0. |
| Two gateways share one limit | `scripts/two-instances.sh` against a real Redis in a service container: two gateway processes share a team's limit of 10 a minute (30 requests alternated between them let 10 through) and the usage of its key (either one reports 30 requests, 10 answered and 20 refused), the Redis container is stopped and both keep serving by their own counters while the usage report is a 503, then it is started and a gateway goes back to it and writes the totals it kept meanwhile. |
| Load test and overhead measurement | `llm-gateway loadtest -self` sends 50 requests a second for 15 seconds, takes the first provider down for the middle third and fails if the success rate of the run or of any phase is below 99%; the output must show the first provider answering, then the second, then the first again. The same with streamed answers. A provider that hangs, with `slow_after` on: the median of the outage must be a normal answer in milliseconds, which it is not without it. The same with `hedge`: the p99 of the outage must be in milliseconds too. A quick `bench` run, which fails above 50 ms of added latency at p99: a limit far above the real figure, there to catch something broken on a shared runner. |
| The compose stack works end to end | `docker compose up` builds the image and starts the gateway, two mocks, Redis, Prometheus, Tempo and Grafana, and `scripts/check-failover.sh` runs first, while nothing else has sent traffic: it takes the first provider down under load and requires the dashboard's own success-rate query (read from Grafana) to stay at 0.99 or above over the run, the second provider to have answered, and the first provider's breaker to have opened. Then `scripts/check-stack.sh` checks it from outside: a request is answered and its trace id echoed, Prometheus scrapes the gateway and has the series, Grafana has the provisioned dashboard and both datasources, every query of the dashboard runs, and Tempo has the trace of the request, with no prompt in it. |
| CodeQL | Static analysis. |

## Testing approach

- Everything runs against `internal/mock`, in process, on random local ports. No test touches the network beyond localhost.
- The server-sent-event parser is also tested against hand-written bodies the mock never produces: CRLF line ends, comments, multi-line data, a missing `[DONE]`, an error event, an oversized event.
- Properties that matter are tested where they can fail: a refused request must not reach the provider (the provider's request counter stays at zero), a stream must arrive incrementally (the first chunk is read long before the last), a client that leaves must cancel the upstream call.
- Time is injected where it matters. The router takes a clock, a sleep and a source of jitter, so a circuit breaker's open period and a backoff are tested without waiting and without flakiness. The gateway tests use the same options.
- A key's limits are tested through the gateway against the counters themselves: a refusal by the team must give back what the key had reserved (checked by asking the limiter for the key's bucket afterwards), both are settled, the headers report the tighter of the two, and the subjects of keys and teams cannot collide. The usage ledger and its two stores share one set of tests, which also run against the real Redis in CI, and the end-to-end tests start `serve` with two instances on one Redis, stop it, and take Redis away and bring it back.
- Hedging is tested in the router with the same controlled timer and providers that wait to be released: the first answer wins and the other call is cancelled, the slow call may still answer first, a failed hedge is not called again when the chain reaches it, a hedge is only started where it can help (not marked, next breaker open, budget spent, attempts used up, last target, same provider), a hedge is free once the breaker is open, the test slot of a half-open breaker is given back in every way a hedge can end, a client leaving ends both calls, and a winning stream is still readable after the call returns while the loser's stream is closed. Through the gateway it is tested against a mock that hangs, for plain and streamed requests, and through `loadtest -hedge`, including that its duplicates stay under a fifth of the traffic.
- `slow_after` is tested in the router with a timer the test controls (a call counted once, not cancelled, not counted again when it ends, cleared by a late answer, a half-open test call that turns slow reopens the breaker, a call that ends in time is never counted, a callback that runs late does nothing), in the gateway against a mock that really hangs, and end to end through `loadtest -slow-after`.
- The load generator is tested against local servers that stall or fail on purpose: the schedule is kept when the server is slower than the whole run, latency is counted from the scheduled moment (a request that was due a second ago and is answered at once has a latency of a second), a stream without `[DONE]` is not an answer, a request the generator cannot hold is reported. The statistics are tested on made-up samples, and `loadtest` and `bench` end to end through `run`, including the exit codes.
- Tests that passed on the first run were checked by breaking the code on purpose, for example by letting a truncated stream look finished, ignoring the team allow-list, treating a 400 as a reason to fail over, or letting a half-open breaker run several tests at once, and confirming a test failed.

## The limiter's tests

The same cases run against every store: the memory store, miniredis (an in-process Redis that runs the Lua scripts), and a real Redis when `LLM_GATEWAY_TEST_REDIS` names one. CI sets it and fails if it is missing. To run against one locally:

```
docker run --rm -p 6379:6379 redis:7 &
LLM_GATEWAY_TEST_REDIS=127.0.0.1:6379 go test ./internal/limiter
```

Time is injected, so refills are tested without waiting: the Redis store takes a clock option that replaces the server's clock, for tests only. Two instances sharing a limit are tested in `cmd/llm-gateway` with two `serve` runs and one miniredis, and across real processes by `scripts/two-instances.sh`. Outside CI the script needs `REDIS_ADDR` and two commands that stop and start that Redis (`REDIS_STOP`, `REDIS_START`); it was first rehearsed against a stand-alone miniredis.

## Tool call tests

- `internal/mock`: both endpoints call a tool with arguments that fit its schema, honour `tool_choice`, answer a result in words, stream the arguments in pieces and cut a stream; the Anthropic endpoint refuses every malformed tool conversation in a table, the main rules were removed one at a time to see that a test fails for each.
- `internal/provider`: the translated body is compared as JSON for tools, every `tool_choice` with and without `parallel_tool_calls`, and a conversation with parallel calls, results, a follow-up user message and a call with no arguments; a table of requests that must be refused without reaching the provider; answers with a call only, text and two calls, and no calls; streams with two calls whose blocks are not numbered like the calls, an empty piece, a call that never gets input, and input for a block that never started; and a round trip through the strict mock.
- `internal/gateway`: a tool conversation fails over from an OpenAI provider to an Anthropic one and goes on with the result, plain and streamed, and tools are counted in the prompt estimate.

## Reload tests

- `internal/config/reload_test.go`: which settings need a restart and how a change is described, including that a key's hash is never in a description.
- Usage by model is tested in the ledger and through the gateway: the same stores (memory, miniredis, a real Redis in CI) keep models apart, a model and a key id that look alike with colons in either are not mixed up, the field names are read back the way they were written and the old layout is ignored; a key's and the operator's report list the models in order and add up to the totals, a refused request is counted under the model it asked for, thirty made-up model names are one group, and the day rows stay one for each key and day. `llm-gateway usage` is tested on exact tables for each `-by`, against a real `serve` (the rows, `-json`, `-team`, a bad day, a team that does not exist), and for every way it can fail.
- `internal/gateway/reload_test.go`: a key added or removed, limits changed with the counters carrying on, a key given limits of its own, models and allow-lists, prices applying to the next request only. A request that is running (slow upstream, slow body) finishes under the configuration it started with, for its route, its limits and the price it is settled at. Reloads during traffic under the race detector, two at once, circuit breakers and usage surviving, and every outcome counted.
- `cmd/llm-gateway`: `reloadConfig` against a real file (valid, broken, needs a restart); on unix a real SIGHUP sent to the test process and the counter read from the metrics listener. The signal tests are in files with a `unix` build constraint because the Windows build has no SIGHUP.

## Observability tests

- Spans are recorded in memory (`tracetest`) and compared: parent and child, the attributes of each, the outcomes of failed tries, the skipped provider as an event. A test sends a prompt and an email address and checks that neither is in any span.
- The `traceparent` the providers receive is compared with the span ids of the tries.
- The OTLP export is tested against a local receiver that decodes the protobuf, including the path, the sampler and an endpoint that is down; `serve` is tested for flushing spans at shutdown.
- Metrics are checked by name, labels and value, for cardinality (twenty made-up model names do not reach the page) and for the Prometheus naming conventions.
- The dashboard is a file, so a test reads it: every query must use metrics and labels the gateway really has, and every metric must have a panel. `TestTheComposeExampleHangsTogether` checks that the ports, hostnames and demo keys in the compose files agree with the gateway's configuration.

## Against a real model

CI has no model, so `scripts/check-ollama.sh` is run by hand. It needs `bin/llm-gateway`, `jq`, and an Ollama with the model pulled (`ollama serve`, `ollama pull llama3.2`). It starts the gateway and a mock that answers 503 to everything, then checks through the gateway, against the real model:

| Check | What it requires |
|---|---|
| A plain request | A 200, text, `X-Gateway-Provider: ollama`, and token counts from the model |
| A streamed request | At least three chunks, ending in `[DONE]` |
| A tool call | A 200. Whether the model calls the tool is its own choice, so a text answer is reported as a note, not a failure |
| A fallback | The first provider (the mock, down) is tried, the model answers |
| The Anthropic protocol | The same model through Ollama's Anthropic-compatible endpoint: a plain request, a stream and a tool call, so that the translation meets a real server. An Ollama without that endpoint is reported as a note |
| The usage report | The requests and the model's completion tokens are in it |

First run, 9 December 2026, Ollama 0.40.21 with llama3.2 on an Apple M3 Pro: every check passed, and the model did call `get_weather` with `{"city":"Seoul"}` over both protocols. What this does not show: OpenAI's or Anthropic's own services, a model that is slow or large, or any load. Token counts are whatever the server reports. Ollama's Anthropic endpoint reported 1 prompt token for a prompt it had just answered over the other protocol, probably because it counts only what it had to evaluate again, so cost figures from a server like that are lower than the real size of the prompt.

## Gotchas

- A test that reads a response only up to the headers can race with the access log line, which is written when the handler returns. Read the body to its end, then wait for the line.
- Anything shared between the handler goroutines and the code that prints (the demo's access log, for example) needs one lock around the writer. The race detector finds this.

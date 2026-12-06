# Development

Needs Go 1.26 or newer. The only dependencies are a Redis client and, for tests, miniredis ([decision 0012](decisions/0012-redis-for-shared-limits.md)); `go` downloads them on first use.

| To do this | Run |
|---|---|
| Build the binary into `bin/` | `make build` |
| Run the tests | `make test` |
| Run them with the race detector | `make race` |
| See total coverage | `make cover` |
| Run every check CI runs on the code | `make check` |
| Watch the whole thing work | `make demo` |

`make lint` and `make vuln` need `staticcheck`, `errcheck`, `gosec` and `govulncheck`: `go install` each of `honnef.co/go/tools/cmd/staticcheck`, `github.com/kisielk/errcheck`, `github.com/securego/gosec/v2/cmd/gosec` and `golang.org/x/vuln/cmd/govulncheck`.

## CI

| Job | What it proves |
|---|---|
| Format, vet, staticcheck and tests | gofmt, `go vet`, staticcheck, errcheck, gosec, the race-detector test run with a real Redis next to it (`LLM_GATEWAY_TEST_REDIS`), a check that the store tests really ran against it, and a coverage floor of 85%. |
| Known vulnerabilities | `govulncheck` on the code and the standard library it uses. |
| Build for each target | The binary builds for Linux (amd64, arm64), macOS (arm64) and Windows (amd64). |
| The demo shows what it claims | `llm-gateway demo` runs and its output shows the outage, the failover, the breaker opening and closing, the 503 when everything is down, a rate limit refusing before a provider is reached, and a budget running out. |
| Separate processes | Two mocks and the gateway start as three processes. A request goes through with a generated key and a wrong key is refused. The first provider is taken down over HTTP: the same request is answered by the second, through the Anthropic translation, for a plain and a streamed request. SIGTERM stops the gateway with exit code 0. |
| Two gateways share one limit | `scripts/two-instances.sh` against a real Redis in a service container: two gateway processes share a team's limit of 10 a minute (30 requests alternated between them let 10 through), the Redis container is stopped and both keep serving by their own counters, then it is started and a gateway goes back to it. |
| CodeQL | Static analysis. |

## Testing approach

- Everything runs against `internal/mock`, in process, on random local ports. No test touches the network beyond localhost.
- The server-sent-event parser is also tested against hand-written bodies the mock never produces: CRLF line ends, comments, multi-line data, a missing `[DONE]`, an error event, an oversized event.
- Properties that matter are tested where they can fail: a refused request must not reach the provider (the provider's request counter stays at zero), a stream must arrive incrementally (the first chunk is read long before the last), a client that leaves must cancel the upstream call.
- Time is injected where it matters. The router takes a clock, a sleep and a source of jitter, so a circuit breaker's open period and a backoff are tested without waiting and without flakiness. The gateway tests use the same options.
- Tests that passed on the first run were checked by breaking the code on purpose, for example by letting a truncated stream look finished, ignoring the team allow-list, treating a 400 as a reason to fail over, or letting a half-open breaker run several tests at once, and confirming a test failed.

## The limiter's tests

The same cases run against every store: the memory store, miniredis (an in-process Redis that runs the Lua scripts), and a real Redis when `LLM_GATEWAY_TEST_REDIS` names one. CI sets it and fails if it is missing. To run against one locally:

```
docker run --rm -p 6379:6379 redis:7 &
LLM_GATEWAY_TEST_REDIS=127.0.0.1:6379 go test ./internal/limiter
```

Time is injected, so refills are tested without waiting: the Redis store takes a clock option that replaces the server's clock, for tests only. Two instances sharing a limit are tested in `cmd/llm-gateway` with two `serve` runs and one miniredis, and across real processes by `scripts/two-instances.sh`. Outside CI the script needs `REDIS_ADDR` and two commands that stop and start that Redis (`REDIS_STOP`, `REDIS_START`); it was first rehearsed against a stand-alone miniredis.

## Gotchas

- A test that reads a response only up to the headers can race with the access log line, which is written when the handler returns. Read the body to its end, then wait for the line.
- Anything shared between the handler goroutines and the code that prints (the demo's access log, for example) needs one lock around the writer. The race detector finds this.

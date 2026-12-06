# Development

Needs Go 1.26 or newer. There are no dependencies to download.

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
| Format, vet, staticcheck and tests | gofmt, `go vet`, staticcheck, errcheck, gosec, the race-detector test run, and a coverage floor of 85%. |
| Known vulnerabilities | `govulncheck` on the code and the standard library it uses. |
| Build for each target | The binary builds for Linux (amd64, arm64), macOS (arm64) and Windows (amd64). |
| The demo shows what it claims | `llm-gateway demo` runs and its summary says what the README says. |
| Separate processes | The mock and the gateway start as two processes, a real request goes through with a generated key, a wrong key is refused, and SIGTERM stops the gateway with exit code 0. |
| CodeQL | Static analysis. |

## Testing approach

- Everything runs against `internal/mock`, in process, on random local ports. No test touches the network beyond localhost.
- The server-sent-event parser is also tested against hand-written bodies the mock never produces: CRLF line ends, comments, multi-line data, a missing `[DONE]`, an error event, an oversized event.
- Properties that matter are tested where they can fail: a refused request must not reach the provider (the provider's request counter stays at zero), a stream must arrive incrementally (the first chunk is read long before the last), a client that leaves must cancel the upstream call.
- Tests that passed on the first run were checked by breaking the code on purpose, for example by letting a truncated stream look finished or by ignoring the team allow-list, and confirming a test failed.

## Gotchas

- A test that reads a response only up to the headers can race with the access log line, which is written when the handler returns. Read the body to its end, then wait for the line.
- Anything shared between the handler goroutines and the code that prints (the demo's access log, for example) needs one lock around the writer. The race detector finds this.

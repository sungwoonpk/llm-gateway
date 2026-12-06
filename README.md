# llm-gateway

One OpenAI-compatible endpoint in front of several LLM providers. Teams get their own keys and model lists, requests are relayed (streamed answers too), and every request leaves one structured log line. It is a demo project: everything runs against a built-in mock provider, so it needs no account, no API key and no money.

Status: milestone 1 of 5. Fallback routing, rate limits and budgets, metrics and a dashboard are on the [roadmap](docs/roadmap.md).

## Why it is built this way

| Choice | Reason |
|---|---|
| OpenAI chat-completions as the front door | Any SDK works by changing a base URL, and providers become interchangeable. [Decision 0001](docs/decisions/0001-openai-compatible-front-door.md) |
| Go, standard library only | Low overhead, many concurrent streams, nothing to patch. [Decision 0002](docs/decisions/0002-go-standard-library-json-config.md) |
| A mock provider that can fail on command | A gateway is judged by what it does when a provider is slow, down or cut off. [Decision 0003](docs/decisions/0003-mock-first-no-paid-services.md) |
| First chunk read before the status line | Honest error codes, and a safe place to fail over later. [Decision 0004](docs/decisions/0004-first-chunk-before-the-status-line.md) |

## What it does

- Relays `POST /v1/chat/completions`, plain and streamed, and passes unknown request fields through untouched.
- Maps model aliases to a provider and the name that provider knows, so clients never see provider names.
- Authenticates team keys stored as SHA-256 hashes, with a model allow-list per team.
- Translates upstream failures into honest statuses (429 with `Retry-After`, 502, 504) and never leaks the gateway's provider credentials.
- Streams chunk by chunk, cancels the upstream call when the client leaves, ends a broken stream without `[DONE]`.
- Logs one JSON line per request: team, model, provider, outcome, time to first token, tokens. Never a key or a prompt.
- Shuts down gracefully, letting running streams finish.

## Try it

```
make demo
```

That starts a mock provider and the gateway inside one process and walks through a plain request, a streamed one, three refusals and a provider outage. To run them as two processes:

```
go build -o bin/llm-gateway ./cmd/llm-gateway
bin/llm-gateway keygen -id example                 # prints a key and a hash line
cp examples/gateway.json gateway.json              # paste the hash into it
bin/llm-gateway mock -name mock-openai &           # the stand-in provider, on :9001
bin/llm-gateway serve -config gateway.json         # the gateway, on :8080
```

| To do this | Do this |
|---|---|
| Send a request | `curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $KEY" -d '{"model":"smart","messages":[{"role":"user","content":"hi"}]}'` |
| Take the mock provider down | `curl -X PUT localhost:9001/__mock/faults -d '{"error_rate":1,"error_status":503}'` |
| Add a team or a key | [docs/configuration.md](docs/configuration.md) |
| Point a model at Ollama | Add a provider with `base_url` `http://127.0.0.1:11434/v1`, see [examples/gateway.json](examples/gateway.json) |
| Run every check CI runs | `make check` |

## Docs

| Doc | Contents |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Request flow, packages, streaming, error mapping, the access log |
| [docs/configuration.md](docs/configuration.md) | Every setting |
| [docs/api.md](docs/api.md) | Endpoints, headers, error codes |
| [docs/mock-provider.md](docs/mock-provider.md) | The mock and its fault injection |
| [docs/development.md](docs/development.md) | Make targets, CI jobs, how it is tested |
| [docs/roadmap.md](docs/roadmap.md) | Milestones, what is missing, what is unverified |
| [docs/decisions/](docs/decisions/) | Why things are the way they are |

## Honest status

All tests (with the race detector) pass against the mock, and CI also runs the gateway and the mock as separate processes. **Nothing has been run against OpenAI, Anthropic or a real Ollama server.** There is one provider per model for now, so a provider outage is an error for the client until milestone 2.

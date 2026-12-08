# Features

What the gateway does, in detail. How each part behaves is in the pages linked from the [README](../README.md#docs).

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

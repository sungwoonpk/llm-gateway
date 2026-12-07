# Configuration

One JSON file, passed with `llm-gateway serve -config FILE`. Unknown fields are errors, because a misspelt setting that is silently ignored is worse than a refusal to start. Every problem in the file is reported at once. A full example is in [examples/gateway.json](../examples/gateway.json); a test keeps it loading.

## Top level

| Field | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:8080` | Address to listen on. Plain HTTP: put a TLS-terminating proxy in front for anything beyond localhost. |
| `max_body_bytes` | `4194304` | Largest request body accepted. Above it: 413. Minimum 1024. |
| `shutdown_timeout` | `20s` | On SIGINT or SIGTERM, how long running requests (streams included) get to finish before they are cut. |
| `routing` | all defaults | How hard to try, see below. |
| `providers` | required | See below. |
| `models` | required | See below. |
| `teams` | required | See below. |

Durations are strings such as `"250ms"` or `"2m"`.

## Changing the file while the gateway runs

Send the process SIGHUP (`kill -HUP <pid>`) and it reads the file again. What a reload can change is the **teams** (their keys, limits and model lists) and the **models** (their chains and prices). Everything else is read when the process starts, because something was built from it: a listening socket, provider clients, the circuit breakers, the connection to Redis, the exporters. These need a restart: `listen`, `max_body_bytes`, `shutdown_timeout`, `routing`, `limiter`, `observability` and `providers`. An API key read from the environment (`api_key_env`) is read at start-up too.

A reload is all or nothing:

- A file that cannot be read or is not valid is refused with its errors in the log, and the gateway goes on with the configuration it has.
- A file that differs from the running configuration in a setting that needs a restart is refused whole, even if it also changes teams. The log names the settings (`needs_restart`) so that nothing is half applied and nothing is silently ignored.
- Otherwise the new teams and models replace the old ones in one step, and the log lists what changed (`team "b" added with 1 keys`, `model "smart" changed (its chain or its prices)`). It names teams, keys and models and never prints a key or its hash.

A request that is already running finishes under the configuration it started with, including its price when its cost is counted. The next request uses the new one. Counters are not reset: a team's minute and budget, the usage totals and the circuit breakers all carry on, so a reload does not hand a team a fresh bucket, a lower limit caps what the bucket can hold from then on, and a key that is removed stops working for new requests but its totals stay in the ledger.

Every attempt is counted by `llm_gateway_config_reloads_total{result}` (`ok`, `invalid`, `needs_restart` or `failed`). The decision and what it costs are [decision 0018](decisions/0018-reload-teams-and-models-on-sighup.md). There is no SIGHUP on Windows, so there the file is read at start-up only. A terminal that closes also sends SIGHUP, which used to end the process and now reloads the file: run the gateway under a service manager or `nohup`, as before.

## routing

| Field | Default | Meaning |
|---|---|---|
| `max_attempts_per_target` | `2` | Calls to one provider before moving on, the first included: 2 is one retry. 1 turns retries off. |
| `max_total_attempts` | `4` | Calls across the whole chain for one request. Bounds how long a request can take to fail. |
| `backoff_initial` | `100ms` | Ceiling of the first wait before a retry. It doubles each time. The wait is a random share of the ceiling. |
| `backoff_max` | `2s` | Largest ceiling. A `Retry-After` above this means move on instead of waiting. |
| `breaker_failures` | `5` | Failures in a row that open a provider's circuit breaker. |
| `breaker_open_for` | `30s` | How long an open breaker keeps the provider out before it lets one test request through. |
| `retry_budget_ratio` | `0.1` | Retries earned by each request to a provider. `0` means retries only from the starting allowance. |
| `retry_budget_max` | `10` | Most retries that can be saved up. At least 1. |

What these do is described in [routing.md](routing.md).

## limiter

Where the per-team counters are kept, and what to do when that store is down. Every field is optional. See [limits.md](limits.md).

| Field | Default | Meaning |
|---|---|---|
| `redis.addr` | none | `host:port`. Without a `redis` block the counters live in this process. |
| `redis.password_env` | none | The environment variable that holds the password, so it is not in this file. |
| `redis.db` | 0 | |
| `redis.key_prefix` | `llm-gateway` | Starts every key, so one Redis can serve several gateways. |
| `redis.timeout` | `50ms` | Bounds the connection and every command, and so the most a request waits for a dead Redis. |
| `on_redis_error` | `local` | `local`, `allow` or `deny`, see [limits.md](limits.md#when-redis-is-down). |
| `retry_redis_after` | `2s` | How long a failed Redis is left alone before one request tries it again. |
| `default_max_output_tokens` | 1024 | The answer length assumed for a request that sets none, when estimating what to reserve. |

## observability

Metrics and traces, both off unless configured. See [observability.md](observability.md).

| Field | Default | Meaning |
|---|---|---|
| `metrics_listen` | none | `host:port` on which `GET /metrics` serves Prometheus metrics. A listener of its own, and the configuration refuses the same address as `listen`: the page names teams and models and is not for clients. It also serves `GET /usage`, the operator's usage report ([usage.md](usage.md)). |
| `tracing.otlp_endpoint` | none | Base URL of an OTLP/HTTP receiver, such as `http://tempo:4318`. Spans are posted to its `/v1/traces`. A `tracing` block without it is refused. |
| `tracing.service_name` | `llm-gateway` | |
| `tracing.sample_ratio` | 1 | Share of new traces kept, 0 to 1. A request that arrives with a trace its caller already decided on follows the caller. |

## providers

| Field | Default | Meaning |
|---|---|---|
| `name` | required | Unique. Models refer to it. |
| `type` | `openai` | `openai`: the OpenAI chat-completions protocol, which Ollama and many others copy. `anthropic`: the Anthropic Messages API, translated to and from the OpenAI protocol ([anthropic-translation.md](anthropic-translation.md)). |
| `base_url` | required | Without `/chat/completions` for `openai`, for example `http://127.0.0.1:11434/v1`. Without `/v1/messages` for `anthropic`, for example `https://api.anthropic.com`. |
| `api_key_env` | none | Name of the environment variable that holds the provider's key. Leave it out for a server that needs none. If it is named and empty, start-up fails. |
| `request_timeout` | `60s` | Whole-call limit for a plain request, and the wait for response headers on a streamed one. |
| `stream_idle_timeout` | `30s` | Longest silence between two chunks of a streamed answer. |
| `slow_after` | off | Optional, shorter than `request_timeout`. A call still waiting for its answer after this long (for a stream, for its first chunk) is counted once as a failure by the circuit breaker, and left running. A provider that hangs then opens the breaker after `slow_after` and not after the whole timeout. Set it above the longest time this provider normally takes, or healthy slow answers will open the breaker: for plain requests that is the whole generation, so it suits streams and short answers best. See [routing.md](routing.md#slow-calls). |
| `hedge` | `false` | Needs `slow_after`. When a call to this provider turns slow, also start a call to the next provider in the chain; the first to answer is used and the other is cancelled. It costs a second call whenever the slow one was only slow, so it is off by default. See [routing.md](routing.md#hedging). |
| `default_max_tokens` | `4096` | Only for `anthropic`: the limit used when the client sets none, because that API requires one. |

Keys are never read from this file, so the file can be committed.

## models

| Field | Meaning |
|---|---|
| `alias` | The name clients send as `model`. Unique. |
| `targets` | The chain, in order: at least one `{"provider": "...", "model": "..."}`, where `provider` is a provider `name` and `model` is the name that provider knows. The same provider may appear twice with different models. The same provider and model twice is refused. A target may carry a `price`: `{"input_per_million_usd": 0.15, "output_per_million_usd": 0.6}`, in dollars per million tokens. It is required for every target a team with a `budget_usd` can reach, and is used for nothing else. |

Clients only ever see aliases, and the model list does not say which providers stand behind them. Moving an alias to another provider or model, or adding a fallback, is a configuration change.

```json
{ "alias": "smart", "targets": [
    { "provider": "openai", "model": "your-openai-model" },
    { "provider": "anthropic", "model": "your-claude-model" } ] }
```

The first target answers while it is healthy. The others are fallbacks.

## teams

| Field | Meaning |
|---|---|
| `name` | Unique. Appears in the access log. |
| `models` | Aliases the team may use. Empty or missing means all of them. |
| `keys` | At least one: `{"id": "...", "sha256": "...", "limits": {...}}`. The id is unique within the team. `limits` is optional and has the same fields as a team's: the key's own requests, tokens and budget, counted separately and on top of the team's. See [limits.md](limits.md#limits-on-a-single-key). |
| `limits` | Optional: `requests_per_minute`, `tokens_per_minute`, `budget_usd` and `budget_period` (`day`, the default, or `month`). Zero or missing means no limit of that kind. See [limits.md](limits.md). |

Only the SHA-256 of a key is stored, as 64 lower-case hex characters. `llm-gateway keygen -id NAME` makes a key and prints that line; give the team the key and paste the line here. A hash that appears twice is refused, and so is a key id that appears twice in one team. Adding, removing or changing a key or a team does not need a restart, see [above](#changing-the-file-while-the-gateway-runs).

A model that does not exist and a model the team may not use get the same 404, so one team's key cannot be used to find out which models exist.

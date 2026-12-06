# Configuration

One JSON file, passed with `llm-gateway serve -config FILE`. Unknown fields are errors, because a misspelt setting that is silently ignored is worse than a refusal to start. Every problem in the file is reported at once. A full example is in [examples/gateway.json](../examples/gateway.json); a test keeps it loading.

## Top level

| Field | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:8080` | Address to listen on. Plain HTTP: put a TLS-terminating proxy in front for anything beyond localhost. |
| `max_body_bytes` | `4194304` | Largest request body accepted. Above it: 413. Minimum 1024. |
| `shutdown_timeout` | `20s` | On SIGINT or SIGTERM, how long running requests (streams included) get to finish before they are cut. |
| `providers` | required | See below. |
| `models` | required | See below. |
| `teams` | required | See below. |

Durations are strings such as `"250ms"` or `"2m"`.

## providers

| Field | Default | Meaning |
|---|---|---|
| `name` | required | Unique. Models refer to it. |
| `type` | `openai` | Only `openai` exists: the OpenAI chat-completions protocol, which Ollama and many others copy. |
| `base_url` | required | Without `/chat/completions`, for example `http://127.0.0.1:11434/v1`. |
| `api_key_env` | none | Name of the environment variable that holds the provider's key. Leave it out for a server that needs none. If it is named and empty, start-up fails. |
| `request_timeout` | `60s` | Whole-call limit for a plain request, and the wait for response headers on a streamed one. |
| `stream_idle_timeout` | `30s` | Longest silence between two chunks of a streamed answer. |

Keys are never read from this file, so the file can be committed.

## models

| Field | Meaning |
|---|---|
| `alias` | The name clients send as `model`. Unique. |
| `provider` | A provider `name`. |
| `model` | The name that provider knows. |

Clients only ever see aliases. Moving an alias to another provider or model is a configuration change.

## teams

| Field | Meaning |
|---|---|
| `name` | Unique. Appears in the access log. |
| `models` | Aliases the team may use. Empty or missing means all of them. |
| `keys` | At least one: `{"id": "...", "sha256": "..."}`. |

Only the SHA-256 of a key is stored, as 64 lower-case hex characters. `llm-gateway keygen -id NAME` makes a key and prints that line; give the team the key and paste the line here. A hash that appears twice is refused. The configuration is read once at start-up: change it, restart.

A model that does not exist and a model the team may not use get the same 404, so one team's key cannot be used to find out which models exist.

# Usage reports

Who used how much: for every key, per UTC day, the requests and how they ended, the tokens and the dollars. It answers without anyone searching logs. The decision behind it, and what it costs, is [decision 0017](decisions/0017-key-limits-and-a-usage-ledger.md).

## What is counted

Every authenticated request to `POST /v1/chat/completions`, when it ends. Requests with an unknown key are not counted, since there is no one to count them for. Reading usage, listing models and health checks are not counted either.

| Field | Meaning |
|---|---|
| `requests` | Every counted request, however it ended. |
| `ok` | Answered with a success, a stream that ran to its end included. |
| `refused` | Turned away by a rate limit or a budget, the key's or the team's. Nothing reached a provider. |
| `failed` | Failed on the gateway's side: every provider failed, a stream broke, or the limit store was down under `deny`. |
| `prompt_tokens`, `completion_tokens` | What the provider that answered reported. A stream cut before its usage arrived is a request with no tokens. |
| `cost_usd` | The tokens at the price written for the target that answered. A target without a price counts as free. Prices are only required for a key or team with a budget, so add them to the targets anyway if the cost should show. |

What is left of `requests` once `ok`, `refused` and `failed` are taken off (a malformed request, an unknown model, a client that left) is the client's own doing.

A request belongs to the UTC day it started in. Days are kept for 62 days.

## A key's own report

```
curl -H "Authorization: Bearer $KEY" "http://127.0.0.1:8080/v1/usage?from=2026-12-01&to=2026-12-06"
```

`from` and `to` are UTC days, both included. Without them the report covers the month so far. A key may ask for at most 31 days at a time, because every call reads from the store and any key can ask. A bad date, a `to` before `from`, or days older than are kept is a 400 with the reason.

The report is the calling key's totals, its team's totals, the same by day, and the limits written in the configuration. It never shows another key of the team. This is the real output of the gateway for a key `batch-job` of team `search` that sent five requests against a limit of three a minute (a team-mate `web` sent three more):

```json
{
  "object": "usage",
  "team": "search",
  "key": "batch-job",
  "from": "2026-12-01",
  "to": "2026-12-06",
  "totals": { "requests": 5, "ok": 3, "refused": 2, "failed": 0, "prompt_tokens": 12, "completion_tokens": 33, "cost_usd": 0.000531 },
  "team_totals": { "requests": 8, "ok": 6, "refused": 2, "failed": 0, "prompt_tokens": 24, "completion_tokens": 66, "cost_usd": 0.001062 },
  "days": [
    { "date": "2026-12-06", "key": { "requests": 5, "...": "..." }, "team": { "requests": 8, "...": "..." } }
  ],
  "limits": {
    "key":  { "requests_per_minute": 3, "tokens_per_minute": 0, "budget_usd": 5, "budget_period": "day" },
    "team": { "requests_per_minute": 600, "tokens_per_minute": 0, "budget_usd": 50, "budget_period": "day" }
  }
}
```

`days` lists only days with traffic, oldest first. `limits.key` is `null` for a key with no limits of its own. Asking for usage does not use up a limit and is not in the usage.

For what is left of a limit right now, the response headers of a request say it: [limits.md](limits.md#what-the-client-sees).

## The operator's report

```
curl "http://127.0.0.1:9464/usage?team=search&from=2026-12-01"
```

Every team and every key, with totals and one row for each key and day. It is on the metrics listener (`observability.metrics_listen`) and has no authentication of its own, because that listener is for the people who run the gateway and clients cannot reach it, as with the metrics page. Without `metrics_listen` there is no operator report. `team` narrows it to one team (a 404 for a name that does not exist), and `from` and `to` may span the whole 62 days.

The shape: `totals`, then `teams`, each with its `totals` and its `keys` (`key`, `configured`, `totals`), then `days` (`date`, `team`, `key`, `usage`). Every configured key is listed even when it used nothing. A key that was taken out of the configuration but still has usage in the range is listed with `"configured": false`. A one-liner for who spent what this month:

```
curl -s http://127.0.0.1:9464/usage | jq -r '.teams[] | .team as $t | .keys[] | [$t, .key, .totals.requests, .totals.cost_usd] | @tsv'
```

## Where the totals are kept

Without `limiter.redis` they are in this process and are gone when it stops. With it they are in the same Redis as the limits, one hash per team and day (`<prefix>:{<team>}:usage:<day>`, expiring after 62 days), so a report from any instance covers all of them.

Recording a request is a map update. A flush once a second writes the totals to the store, and one more is made when the gateway stops normally, so a slow or unreachable Redis never holds a request back. While Redis is away the totals keep adding up in memory and are written when it returns (the log says `could not write usage totals` once and `usage totals are being written again`), and a report meanwhile is a 503 `usage_unavailable`.

## Not verified

- It is a report, not an invoice. It counts what providers reported at the prices in the configuration, and neither has been compared with a provider's own bill, because nothing here has run against a real provider.
- A gateway that is killed loses up to a second of totals. A Redis connection that fails after Redis applied a write can count that write twice.
- A report from one instance can be up to a second behind another instance's latest requests.
- The cost of many keys asking at once was not measured. The range of a key's report is capped to keep it small.
- Redis was only a single plain Redis 7 (and miniredis in the unit tests), as for the limits.

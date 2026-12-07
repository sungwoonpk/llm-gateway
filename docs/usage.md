# Usage reports

Who used how much: for every key, per UTC day and model alias, the requests and how they ended, the tokens and the dollars. It answers without anyone searching logs. The decision behind it, and what it costs, is [decision 0017](decisions/0017-key-limits-and-a-usage-ledger.md), and for the breakdown by model and the table command [decision 0020](decisions/0020-usage-by-model-and-a-table-command.md).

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

A request is also counted under the model alias it resolved to, so a report can say what each model cost. A request that never resolved to an alias (a body that is not a chat request, or a model that is not defined) is counted under `none`. The name the client wrote is never a group of its own: the groups are the aliases of the configuration, so a caller cannot add to their number. A request for a defined alias that the team may not use is counted under that alias, as a request that failed on the client's side.

## A key's own report

```
curl -H "Authorization: Bearer $KEY" "http://127.0.0.1:8080/v1/usage?from=2026-12-01&to=2026-12-06"
```

`from` and `to` are UTC days, both included. Without them the report covers the month so far. A key may ask for at most 31 days at a time, because every call reads from the store and any key can ask. A bad date, a `to` before `from`, or days older than are kept is a 400 with the reason.

The report is the calling key's totals, its team's totals, the same by day, the same by model, and the limits written in the configuration. It never shows another key of the team. This is the real output of the gateway for a key `batch-job` of team `search` that sent five requests (four for `smart`, one for `cheap`) against a limit of three a minute, while a team-mate `web` sent three more (one for `smart`, two for `cheap`):

```json
{
  "object": "usage",
  "team": "search",
  "key": "batch-job",
  "from": "2026-12-01",
  "to": "2026-12-07",
  "totals": { "requests": 5, "ok": 3, "refused": 2, "failed": 0, "prompt_tokens": 3, "completion_tokens": 24, "cost_usd": 0.000171 },
  "team_totals": { "requests": 8, "ok": 6, "refused": 2, "failed": 0, "prompt_tokens": 6, "completion_tokens": 48, "cost_usd": 0.000264 },
  "days": [
    { "date": "2026-12-07", "key": { "requests": 5, "...": "..." }, "team": { "requests": 8, "...": "..." } }
  ],
  "models": [
    { "model": "cheap", "key": { "requests": 1, "ok": 1, "...": "..." }, "team": { "requests": 3, "ok": 3, "...": "..." } },
    { "model": "smart", "key": { "requests": 4, "ok": 2, "refused": 2, "...": "..." }, "team": { "requests": 5, "ok": 3, "refused": 2, "...": "..." } }
  ],
  "limits": {
    "key":  { "requests_per_minute": 3, "tokens_per_minute": 0, "budget_usd": 5, "budget_period": "day" },
    "team": { "requests_per_minute": 600, "tokens_per_minute": 0, "budget_usd": 50, "budget_period": "day" }
  }
}
```

`days` lists only days with traffic, oldest first. `models` lists the models the key's team used in the range, in name order, each with the key's totals and the team's. The key's models add up to its `totals`. `limits.key` is `null` for a key with no limits of its own. Asking for usage does not use up a limit and is not in the usage.

For what is left of a limit right now, the response headers of a request say it: [limits.md](limits.md#what-the-client-sees).

## The operator's report

```
curl "http://127.0.0.1:9464/usage?team=search&from=2026-12-01"
```

Every team and every key, with totals and one row for each key and day. It is on the metrics listener (`observability.metrics_listen`) and has no authentication of its own, because that listener is for the people who run the gateway and clients cannot reach it, as with the metrics page. Without `metrics_listen` there is no operator report. `team` narrows it to one team (a 404 for a name that does not exist), and `from` and `to` may span the whole 62 days.

The shape: `totals`, then `teams`, each with its `totals` and its `keys` (`key`, `configured`, `totals`), then `days` (`date`, `team`, `key`, `usage`: one row for each key and day) and `models` (`team`, `key`, `model`, `usage`: one row for each key and model over the whole range). Every configured key is listed even when it used nothing. A key that was taken out of the configuration but still has usage in the range is listed with `"configured": false`. A one-liner for who spent what this month:

```
curl -s http://127.0.0.1:9464/usage | jq -r '.teams[] | .team as $t | .keys[] | [$t, .key, .totals.requests, .totals.cost_usd] | @tsv'
```

## On the command line

`llm-gateway usage` reads the operator's report from a running gateway and prints it as a table, with a total under it:

```
$ llm-gateway usage -addr 127.0.0.1:9464
Usage 2026-12-01 to 2026-12-07 (UTC days)

TEAM    KEY        REQUESTS  OK  REFUSED  FAILED  PROMPT  COMPLETION       COST
search  batch-job         5   3        2       0       3          24  $0.000171
search  web               3   3        0       0       3          24  $0.000093
------  ---------  --------  --  -------  ------  ------  ----------  ---------
        TOTAL             8   6        2       0       6          48  $0.000264

$ llm-gateway usage -addr 127.0.0.1:9464 -by model
Usage 2026-12-01 to 2026-12-07 (UTC days)

MODEL  REQUESTS  OK  REFUSED  FAILED  PROMPT  COMPLETION       COST
cheap         3   3        0       0       3          24  $0.000015
smart         5   3        2       0       3          24  $0.000249
-----  --------  --  -------  ------  ------  ----------  ---------
TOTAL         8   6        2       0       6          48  $0.000264
```

Both are the real output of the gateway of the example above. `-by` picks the rows: `key` (the default, with a key that was taken out of the configuration marked `(removed)`), `team`, `model` or `day`. `-team`, `-from` and `-to` mean what they do in the report. `-addr` is the metrics listener, `127.0.0.1:9464` unless told, as `host:port` or a URL. `-json` prints the report as the gateway sent it, for `jq`. The command exits with 1 when the gateway cannot be reached or refuses the question (a team that does not exist, a bad day), and says why.

## Where the totals are kept

Without `limiter.redis` they are in this process and are gone when it stops. With it they are in the same Redis as the limits, one hash per team and day (`<prefix>:{<team>}:usage:<day>:by-model`, expiring after 62 days), so a report from any instance covers all of them.

Recording a request is a map update. A flush once a second writes the totals to the store, and one more is made when the gateway stops normally, so a slow or unreachable Redis never holds a request back. While Redis is away the totals keep adding up in memory and are written when it returns (the log says `could not write usage totals` once and `usage totals are being written again`), and a report meanwhile is a 503 `usage_unavailable`.

Both the model alias and the key id may contain colons (an Ollama model is `llama3:8b`), so a counter's name in the hash is `<counter>:<length of the model>:<model>:<key id>`. Totals written before models were kept are in a hash without the `:by-model` ending. They are not read, and expire by themselves.

## Not verified

- There is no breakdown by provider, and nothing finer than a day. A request that fell back to a second provider is counted under its alias, at the price of the target that answered.
- Usage from before the breakdown by model was added is not shown by a gateway that has it, when the totals are in Redis.
- It is a report, not an invoice. It counts what providers reported at the prices in the configuration, and neither has been compared with a provider's own bill, because nothing here has run against a real provider.
- A gateway that is killed loses up to a second of totals. A Redis connection that fails after Redis applied a write can count that write twice.
- A report from one instance can be up to a second behind another instance's latest requests.
- The cost of many keys asking at once was not measured. The range of a key's report is capped to keep it small.
- Redis was only a single plain Redis 7 (and miniredis in the unit tests), as for the limits.

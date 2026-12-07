# 0017. Keys have limits of their own, and usage is a ledger

## Decision

**Limits.** A key may carry the same `limits` a team does (requests and tokens per minute, a dollar budget). They are counted separately from the team's and come on top of them: a request has to fit in both. The key is asked first. If the team then refuses, the key's reservation is released as if it had never been made, including the request it counted. Both are settled with what the request really used. The client is told about whichever limit has less left, and a refusal says whether the key or the team turned it away.

**Counters.** Each scope has its own counters in the limiter and in Redis, under a subject that cannot collide with another: `t/<team>` for a team and `k/<length of the team name>/<team>/<key id>` for a key. Key ids must be unique within a team.

**Usage.** The gateway keeps a ledger of what each key used: requests, how they ended (answered, refused by a limit, failed on the gateway's side), prompt and completion tokens, and cost, per UTC day, for 62 days. A request adds to an in-memory total; a flush once a second writes the totals to a store, in memory or in Redis. A key reads its own usage and its team's total at `GET /v1/usage`. The operator reads everything at `GET /usage` on the metrics listener.

## Why

- A team's limit is shared by all its keys, so one runaway service can use up everyone's allowance. A limit per key is the smallest change that stops that, and it needs no new concept: a key's limits are written like a team's.
- Checking two scopes and charging only if both agree is what keeps a refusal free. Without the release, a key that the team keeps turning away would lose its own capacity to requests that never ran.
- Counters under different subjects, rather than one counter with a flag, let the limiter and both stores stay as they are: they count a subject, and do not know that there are two kinds.
- "Who used how much" is a question about totals, and logs and metrics answer it badly. The log has one line per request and needs searching. The Prometheus counters are by team, model and provider, and adding the key would multiply every series by the number of keys. A ledger holds exactly the totals asked for.
- Recording is a map update and the write to the store is batched and off the request path, so a slow or unreachable Redis never holds a request back. While it is away the totals keep adding up in memory and are written when it returns, because a total that is a sum can be written late.
- The flush is atomic per key and day (a transaction in Redis), so a retry after an error cannot count a part of a total twice.
- The ledger is in Redis when the limiter is, so a report from any instance covers all of them. With the memory store it covers the one process.
- The operator report is on the metrics listener because that is already the listener that clients cannot reach, and it names teams and keys as the metrics page does. A key's own report needs only its key.

## Costs

- The ledger is for reporting, not billing. Cost is the provider's reported tokens times the configured price; a target without a price counts as free; a stream cut before its usage arrived is a request with no tokens. Delivery of a total to Redis is at least once: a connection that fails after Redis applied a transaction but before the answer arrived is retried, and counts that total twice. That needs a failure in a window of microseconds, and it is not guarded against.
- What has not been flushed is lost if the process is killed. A normal shutdown flushes. With a Redis ledger a report can be up to a second behind what other instances have seen.
- Only totals per key and day are kept. There is no breakdown by model or provider (the Prometheus counters have that, by team) and nothing finer than a day. *Amended by [decision 0020](0020-usage-by-model-and-a-table-command.md): totals are now kept per key, model alias and day.*
- A request is assigned to the UTC day it started in.
- Any key can ask for its usage, and every call reads up to 31 days from the store. The range is capped for that reason. Nothing else limits how often a key may ask.
- The key is asked before the team, so a request that both would refuse is reported as the key's. The client sees one reason at a time.
- The limits of two scopes are separate buckets. A key limit larger than its team's is accepted and has no effect while the team's is tighter.

## Alternatives

- One counter per team and key as a pair of numbers inside one Redis script: atomic for both at once, and no release needed. It would have changed the script, the memory store and their shared tests for every limit, to save the release step.
- Per-key limits only, with no team limit on top: simpler, and wrong for the common case where a team has a total and one key must not eat it.
- Usage from the access log: no new state, but a report means searching text, and it only works where the logs are kept and indexed.
- Usage as more Prometheus labels: the key id on `requests_total`, `tokens_total` and `cost_usd_total`. It works with the stack that is already there and costs series for every combination of key, model, provider and status. `limited_total` has the key label, because refusals are the one place where the key is the point.
- A ledger in a relational database: the right place for invoices and the wrong size for this.

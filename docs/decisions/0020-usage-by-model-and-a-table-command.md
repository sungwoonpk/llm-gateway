# 0020. Usage is kept by model alias too, and the operator reads it as a table

## Decision

**By model.** The usage ledger keeps its totals per key, model alias and UTC day, where it kept them per key and day ([decision 0017](0017-key-limits-and-a-usage-ledger.md)). A request is counted under the alias it resolved to, which is always one the configuration defines, and under `none` when it never resolved to one (a body that is not a chat request, a model that is not defined). What a client wrote as a model is never a group.

A key's report gets a `models` list: for each model the team used in the range, the key's totals and the team's. The operator's report gets a `models` list of one row per team, key and model over the range. Its `days` stay one row per key and day, now the sum over models, so what read them before still works.

**Redis.** A counter's name in the day's hash becomes `<counter>:<length of the model>:<model>:<key id>`, in a hash whose name ends in `:by-model`. The model and the key id are both free text, and an Ollama model is called `llama3:8b`, so the length is what tells them apart. The hash from before is not read.

**A table.** `llm-gateway usage` asks a running gateway's metrics listener for the operator's report and prints one row per key (the default), team, model or day, with a total, or the report as sent with `-json`. It is a client of the report and has no access to the ledger of its own.

## Why

- "What did each model cost" is the next question after "who spent", and the Prometheus counters answer it by team and not by key. The model is already known to the gateway for every request, so it costs one more part of the slot.
- The alias, not the upstream model or the provider, is the right group. It is what the client asked for and what the operator wrote in the configuration, so it is bounded by the file and cannot be grown by a caller. A provider is a fact about how the request was served, and a chain that fails over would split one request's story across two groups.
- The length prefix is the smallest encoding that cannot be confused, and it keeps one hash per team and day, so a day's read is still one command per team and day.
- A new hash name leaves old data alone instead of guessing what its fields mean. The fields of the old layout could be read as the new one for some key ids, which would put a total under the wrong model.
- The day rows keep their shape so that `jq` one-liners and anything built on the report keep working. The new information is in a new list.
- A table is what a person reads at a terminal, and it needs no tool beyond the binary, where `jq` is not always there. Reading the report over HTTP, not the ledger, keeps one definition of every number, and works against a gateway on another machine.

## Costs

- The number of slots, and of Redis fields, is multiplied by the number of models a key uses in a day. It is bounded by the configuration (keys times aliases times 62 days), and it was not measured at a large size.
- Totals written before this change are not shown by a gateway that has it, when the ledger is in Redis. A memory ledger starts empty at every start anyway. Nothing here has been released, so this was accepted instead of carrying the old layout.
- A request for an alias the team may not use is counted under that alias, as a client's mistake. It names a model that exists, so it does not widen the groups.
- `none` is also the name of a group in the report, and an alias could be called `none`. The metrics already share that convention.
- There is no breakdown by provider, and nothing finer than a day. A request that fell back is counted under its alias at the price of the target that answered.
- The table has fixed columns, and `-json` is for anything else. It does not show limits.

## Alternatives

- The upstream model name as the group: finer, and it changes when an operator edits a chain, so a report would split one alias into two over time.
- A group for the provider as well: more series for every combination, and the Prometheus counters already have provider labels for the question of where traffic went.
- A key per model in the same hash field (`<counter>:<key>:<model>`): ambiguous with colons in either, which both really contain.
- A second hash per team and day for the models, next to the old one: keeps old data, doubles the reads, and the two could disagree after a partial write.
- Reading the ledger straight from Redis in the command: it would need the same configuration and credentials as the gateway, and a second reader of the layout.

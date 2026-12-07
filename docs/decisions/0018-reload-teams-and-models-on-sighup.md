# 0018. Teams and models are reloaded on SIGHUP, everything else needs a restart

## Decision

Sending the gateway SIGHUP makes it read its configuration file again. The **teams** (keys, limits, model lists) and the **models** (chains, prices) are replaced. Every other setting (`listen`, `max_body_bytes`, `shutdown_timeout`, `routing`, `limiter`, `observability`, `providers`) needs a restart, and a file that differs from the running one in any of them is refused whole, with the names of those settings in the log.

A reload is all or nothing. A file that cannot be read, is not valid, or needs a restart changes nothing. Otherwise everything the gateway derives from teams and models is built into one immutable snapshot and swapped in with one atomic store.

A request takes the snapshot when it starts and keeps it until it ends: its route, its limits and the price its cost is settled at all come from the same configuration. Counters (the limiter's buckets and budgets, the usage ledger, the circuit breakers, the retry budgets) belong to the process, not to the snapshot, and are not touched.

Each attempt is counted by `llm_gateway_config_reloads_total{result}` and logged with what changed, never with a key or a hash.

## Why

- Adding a key for a new team, taking one away after a leak, or raising a limit is what an operator does most often, and a restart for it drops every stream that is running. These are also exactly the settings that hold no resource: nothing was built from them that has to be rebuilt.
- The rest of the file does hold resources: a listening socket, provider clients with their connections, circuit breakers with their history, a Redis connection, exporters. Replacing them in place means deciding what happens to what is in flight on each, and a half-working answer to that is worse than a clear "restart for this".
- Refusing a whole file that touches a restart-only setting, instead of applying the part that can be applied, keeps the file and the process telling the same story. Otherwise a file that says `listen: :9000` next to a running `:8080` is something nobody can see from the outside.
- A snapshot per request is what makes a reload safe under traffic. Without it a request could be authenticated under one configuration and charged under another, or read a model's chain from one and its price from the next. The cost is one pointer load per request and one extra field on the request's record.
- Counters outside the snapshot are what an operator expects: a reload that handed every team a fresh bucket would be a way around a limit, and one that reset the breakers would send traffic back to a provider that is down.
- SIGHUP is the conventional signal for this, needs no new listener and no credential, and an operator who can signal the process can already edit its file.

## Costs

- Nothing watches the file. Someone has to send the signal, and a deployment that writes the file on a schedule has to signal too. A watcher would be a small addition on top of the same `Reload`, but it would try to read files while they are still being written, so it would need a debounce and a rule for an editor's temporary files, and that has not been needed yet.
- A terminal closing also sends SIGHUP. That used to end the process; now it reloads. A gateway run from a terminal was never a service, but the change is real.
- There is no SIGHUP on Windows, so there the file is read at start-up only.
- A provider's API key is read from the environment at start-up with the provider, so a rotated key needs a restart.
- Reloading a changed price applies to the next request. A request that is running is settled at the price it started with, so the ledger and the budgets can disagree with a price list for the length of one request.
- A removed team's counters stay where they are (in the process, or in Redis until their entries expire), and its totals stay in the ledger. They are not used again unless a team with the same name comes back, which then continues from them.

## Alternatives

- Restart on every change: simple, and drops streams in flight.
- Reload everything, including providers and the limiter: needs a story for in-flight requests on a provider that is replaced or removed, and for a limiter that points at another Redis. Not worth it for settings that change a few times a year.
- Apply what can be applied and warn about the rest: the running configuration then matches no file.
- An admin endpoint to post a new configuration: a new credential, a new listener and a second source of truth next to the file.
- Watch the file with inotify or polling: see Costs.

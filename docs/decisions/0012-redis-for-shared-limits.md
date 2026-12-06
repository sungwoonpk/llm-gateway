# 0012. Redis for limits shared between instances, and the first dependencies

## Decision

The counters live behind a small `Store` interface with two implementations: memory, for one process, and Redis, for any number of gateway instances. The Redis store runs one Lua script per admission and one per settlement, takes the time from the Redis server, and uses `github.com/redis/go-redis/v9`. The tests use `github.com/alicebob/miniredis/v2`. This is where [decision 0002](0002-go-standard-library-json-config.md) stops being true: the module now has dependencies, and only for this.

## Why

- A limit that each instance counts alone is a limit multiplied by the number of instances. Sharing the count needs shared state, and Redis is the usual place for it.
- A script is atomic in Redis, so the check and the charge of an admission cannot be interleaved with another instance's.
- The time comes from the Redis server, so instances with clocks that disagree still share one clock for the refill.
- The keys carry the team name in a hash tag, so all of a team's keys sit in one slot, which a Redis Cluster needs for a script that touches several keys.
- Writing a Redis client with the standard library would be about 300 lines of protocol, pooling and error handling that would have to be as good as a library that thousands of services rely on. A mistake there is in the path of every request.
- The same test cases run against the memory store, miniredis and, in CI, a real Redis in a service container. miniredis runs the Lua scripts, so most of the script is tested without a server; the real Redis is the check that it also works on the real thing.

## Costs

- Two direct dependencies and a few indirect ones, which `govulncheck` now has to scan too. Everything else is still the standard library.
- miniredis is a re-implementation of Redis. It is a good test double, and not Redis. That is why CI also runs the real one.
- The gateway needs a Redis for shared limits. Without a `limiter.redis` block it keeps the counters in memory and says so in its start-up log.

## Alternatives

- A hand-written client: no dependency, more code to get wrong.
- A database such as Postgres: heavier, slower, and its locks are not what a rate limit needs.
- A token bucket per instance with the limit divided by the number of instances: no shared state, and wrong whenever the instances are not equally busy.

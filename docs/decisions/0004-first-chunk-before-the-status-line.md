# 0004. Read the first chunk before sending the status line

## Decision

For a streamed request the gateway asks the provider for a stream, then reads the first chunk, and only then sends `200 text/event-stream` to the client.

## Why

- Once a status line is sent it cannot be taken back. If the status line goes out first, a provider that fails at the start (a 503, a connection that is cut, an empty stream) can only be reported as a 200 whose body contains an error, which most clients do not handle well.
- Waiting for the first chunk costs the client nothing it was not already waiting for: the first token takes that long anyway.
- It is the only point at which another provider can still be tried without the client noticing. After the first byte reaches the client, switching provider would splice two different answers together. Fallback routing (a later milestone) retries only before this point, and the documentation says so.

## Status

Milestone 2 built the failover this was preparing for: the router reads the first chunk, retries and moves on to the next provider before it hands the stream to the gateway. See [routing.md](../routing.md).

## Costs

- A stream that fails after its first chunk still ends with an error event and no `[DONE]`. That is the best the protocol allows.
- A provider that sends headers immediately and then goes quiet is handled by `stream_idle_timeout`, not by this.

## Alternatives

- Send the status line immediately: simpler, but loses both honest error codes and any chance of failover.

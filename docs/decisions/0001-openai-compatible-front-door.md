# 0001. The front door speaks the OpenAI chat-completions protocol

## Decision

Clients talk to the gateway in the OpenAI chat-completions format, whatever provider answers behind it. There is one endpoint to learn: `POST /v1/chat/completions`, plain or streamed.

## Why

- Every mainstream SDK and tool can already be pointed at an OpenAI-compatible base URL. Adopting the gateway is a base-URL and key change, with no new client library.
- Ollama and many other servers copy the same protocol, so one adapter (`internal/provider/openai.go`) serves several providers.
- Fallback between providers only works if the client's request does not depend on which provider answers. A single front-door format is what makes providers interchangeable.

## Costs

- A provider with a different wire format (Anthropic, a later milestone) needs a translation layer in both directions, including streams. That is real work, and it is where fallback gets interesting.
- Provider features with no OpenAI equivalent are not reachable through the gateway.

## Alternatives

- One front door per provider format: the gateway would proxy, but could not fail over across formats.
- A new, gateway-specific API: nothing would work with it on day one.

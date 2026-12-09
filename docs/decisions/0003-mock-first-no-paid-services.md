# 0003. Everything runs against a mock provider, and no paid service is needed

## Decision

The tests, the demo and CI use `internal/mock`, a provider stand-in that speaks the OpenAI protocol. No account, no API key and no network access beyond localhost is needed to build, test or demonstrate anything in this repository. Real providers are configuration: the adapter is the same, only the base URL and the key differ.

## Why

- This is a demo project, so nothing may cost money or depend on a key that expires.
- A mock can do what a real provider cannot be asked to do: fail on command. A gateway's value is in how it behaves when a provider is slow, down, rate limiting or cut off mid-answer, and those cases need to be repeatable to be tested.
- Tests that depend on a live service are slow, flaky and cannot run in CI for a public repository without a secret.

## Costs

- A mock proves the gateway handles the protocol as written down. It does not prove a real provider behaves that way.
- **Not verified against the real services.** The OpenAI-compatible adapter has not been run against OpenAI. It has been run against a real Ollama server (see [development.md](../development.md#against-a-real-model)), which is free. Quirks of a real service, such as an extra field or a different error body, would only show up there. The README says so too.

## Alternatives

- Record real responses and replay them: needs a key once, and cannot produce faults.
- Run Ollama in CI: possible and free, but heavy, slow and non-deterministic. It stays an optional manual check.

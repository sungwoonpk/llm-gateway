# 0002. Go, the standard library, and a JSON configuration file

> Amended by [decision 0012](0012-redis-for-shared-limits.md): since milestone 3 there are two dependencies, a Redis client and, for tests, miniredis. Everything else below still holds.

## Decision

The gateway is written in Go and, for the first two milestones, had no third-party dependencies. The configuration is one JSON file, decoded strictly.

## Why

- A proxy lives or dies on per-request overhead and on handling many concurrent streams. Go's `net/http`, goroutines and `context` cancellation fit that, and the overhead can be measured (a later milestone does).
- No dependencies means nothing to patch, nothing in the vulnerability scan but the standard library, and a binary that builds for four targets from one machine.
- JSON can be decoded with `DisallowUnknownFields`, so a misspelt setting is an error at start-up. YAML or TOML would need a dependency for that and a comment syntax this file does not need.

## Costs

- No comments in the configuration file. The documentation carries the explanations.
- Durations are strings, which needs a small custom type.

## Alternatives

- Python with FastAPI: faster to write, but a weaker story for overhead and concurrency, and a larger dependency tree.
- YAML configuration: nicer to read, one more dependency.

# Performance

Two things were measured, both against the mock providers and both on one laptop: what happens to the success rate and the latency when a provider is taken down under load, and what the gateway itself adds to a request. How the numbers are taken, and why that way, is in [decision 0016](decisions/0016-open-loop-load-and-overhead-by-difference.md).

Machine for every number on this page: Apple M3 Pro, 11 cores, macOS, Go 1.27.4, 6 December 2026. The load generator, the gateway and the mock providers share the machine and, for `bench`, one process. These are not production numbers: loopback has no network, no TLS and no real model behind it.

## An outage under load

`llm-gateway loadtest -self -rate 50 -duration 15s` sends 50 requests a second for 15 seconds. After 5 seconds the first provider (`mock-openai`) is made to answer every request with a 503, after 10 seconds it is put back. The gateway has the second provider (`mock-anthropic`, through the Anthropic translation) behind it as the fallback. The latencies are counted from the moment each request was scheduled.

| Phase | Sent | Answered | p50 | p99 | Who answered |
|---|---|---|---|---|---|
| Before the outage (0 to 5 s) | 250 | 100.0% | 53 ms | 62 ms | mock-openai 250 |
| Provider down (5 to 10 s) | 250 | 100.0% | 72 ms | 88 ms | mock-anthropic 249, mock-openai 1 |
| Provider back (10 to 15 s) | 250 | 100.0% | 52 ms | 77 ms | mock-openai 242, mock-anthropic 8 |

Every request was answered. During the outage the second provider took the traffic and the median rose by about 20 ms. Most of that is the difference between the two mocks' configured latencies (40 ms and 60 ms, plus up to 20 ms of jitter each), the rest is the Anthropic translation. The one request that mock-openai still answered in the outage window was already on its way when the provider was switched. The requests right after the switch were answered by the second provider after the first had failed, inside their own request, and once the circuit breaker had seen 5 failures in a row it stopped sending requests to the dead provider at all.

After the provider is back the gateway does not use it again at once: the breaker stays open for 5 seconds and then lets one test request through. The breaker opened at about the time of the switch, and this outage lasted exactly 5 seconds, so the test request was due just as the provider came back, and only 8 requests went to the second provider after the restore.

Streamed answers behave the same (`-stream`): 450 of 450 answered, with the second provider carrying the outage. A stream only counts as answered when it ends with `[DONE]`. That run's outage lasted 3 seconds (the default is a third of the run), so the provider was back for about 2 seconds before the breaker tried it, and 112 of the 150 requests in the last phase still went to the second provider. The breaker's open period is the reason, not the streaming.

### When the provider hangs instead of failing

The same run with `-fault '{"hang":true}'`, a provider that accepts requests and never answers, 45 seconds, down from 10 to 25 seconds:

| Phase | Sent | Answered | p50 | p99 | Who answered |
|---|---|---|---|---|---|
| Before the outage (0 to 10 s) | 500 | 100.0% | 52 ms | 62 ms | mock-openai 500 |
| Provider down (10 to 25 s) | 750 | 100.0% | 10.07 s | 10.08 s | mock-anthropic 749, mock-openai 1 |
| Provider back (25 to 45 s) | 1000 | 100.0% | 56 ms | 81 ms | mock-openai 742, mock-anthropic 258 |

The success rate holds again, and the latency does not: every request sent while the provider hung waited the full 10 s `request_timeout` before the gateway gave up on it and moved to the second provider. The circuit breaker counts a failure when a request fails, and these requests did not fail until the timeout, so the breaker only opened about 10 seconds into the outage, and every request sent in those 10 seconds paid the timeout. A dashboard that only showed the success rate would look healthy through this. The latency panel shows it.

### With `slow_after`

`slow_after` is a setting on a provider ([routing.md](routing.md#slow-calls)): a call that has waited that long for its answer is counted as a failure by the breaker while it is still running. The same 45-second hang, with `-slow-after` on both providers (one run of each, 50 requests a second, 2,250 requests):

| `slow_after` | Outage phase p50 | Outage phase p99 | Whole run p90 | Whole run p99 | Sent to the second provider after the restore |
|---|---|---|---|---|---|
| off | 10.07 s | 10.08 s | 10.08 s | 10.08 s | 258 of 1000 |
| 2 s | 74 ms | 10.08 s | 81 ms | 10.08 s | 309 |
| 500 ms | 74 ms | 10.08 s | 80 ms | 10.07 s | 85 |
| 200 ms | 74 ms | 10.08 s | 79 ms | 84 ms | 39 |

Every request was still answered in every row. What changed is how many waited for the timeout. With `slow_after` off, every request sent in the first 10 seconds of the outage did. With it on, the breaker opens after `slow_after` plus a few calls, later requests skip the provider and are answered by the second one in the usual 74 ms, and the median of the outage is a normal answer. The requests that were already waiting when the breaker opened still wait for their own timeout: that is roughly `slow_after` times 50 a second, plus the five calls it takes to open the breaker, and it is why the p99 of the phase is still 10 s in every row, and why the p99 of the whole run only falls to 84 ms at 200 ms (fewer than 1% of 2,250 requests, which is about 22). A mock provider at 40 to 60 ms is what 200 ms is measured against: for a real model, whose normal time is seconds, `slow_after` has to be set much higher, and then it helps less.

After the restore the provider is used again sooner with a shorter `slow_after`. This is presumably because a test call of the half-open breaker that turns slow reopens the breaker at once instead of holding it half-open for the whole timeout, so tests come more often; it was not measured separately.

### With hedging

`slow_after` leaves the requests that were already waiting with the full timeout. With `hedge` on as well ([routing.md](routing.md#hedging)), a call that turns slow also starts a call to the next provider, and the first to answer is used. The same 45-second hang (one run of each, 2,250 requests, all answered):

| Setting | Outage phase p50 | Outage phase p99 | Whole run p99 | Slowest request |
|---|---|---|---|---|
| `slow_after` 200 ms, no hedge | 74 ms | 10.08 s | 84 ms | 10.08 s |
| `slow_after` 200 ms, `hedge` | 73 ms | 277 ms | 82 ms | 284 ms |
| `slow_after` 2 s, `hedge` | 74 ms | 2.08 s | 2.08 s | 2.09 s |
| `slow_after` 200 ms, `hedge`, streamed | 136 ms | 341 ms | 153 ms | 361 ms |

The slowest request of the run falls from the whole 10 s timeout to a little more than `slow_after` plus a normal answer: the requests that were already waiting when the breaker opened are now answered by the second provider after `slow_after`, not after the timeout. (The streamed run's normal answer is longer, 116 ms against 53 ms, because a stream takes longer to finish.) In that streamed run the providers received 2,266 calls for 2,250 requests: the hedges cost 16 extra calls, because once the breaker had opened nothing was waiting to be hedged any more.

What a hedge costs when nothing is wrong is the other side. One provider, healthy, answering in 40 to 60 ms, with `slow_after` at 50 ms so that about half of its calls count as slow (1,000 requests, one run of each):

| Setting | Calls the provider received | Whole run p50 / p99 |
|---|---|---|
| `slow_after` 50 ms, no hedge | 1,000 | 52 ms / 62 ms |
| `slow_after` 50 ms, `hedge` | 1,095 | 52 ms / 62 ms |

Half of the calls were slow and only 95 were hedged: the retry budget (a tenth of the traffic to the slow provider) is what stopped the rest, which is its job. The hedges bought nothing here, since the second provider was not faster, and they added 9.5% more calls. On a real provider that is 9.5% more money for nothing, which is why hedging is off by default and why `slow_after` has to sit above what the provider normally takes.

## What the gateway adds

`llm-gateway bench` sends the same load, 500 requests a second, to an instant mock provider directly and through the gateway, in three configurations. Each is measured in 3 rounds of 5 seconds (7,500 requests) after 2 seconds of warm-up, with the rounds interleaved. The table is the difference in latency between the gateway and the direct call. The whole command was run twice; both runs are shown, as run 1 / run 2.

Plain requests, time until the whole answer has arrived. The direct call took 650 / 673 µs at p50 and 998 µs / 1.0 ms at p99.

| Through the gateway | Adds at p50 | Adds at p99 |
|---|---|---|
| Bare: authentication, routing, access log | +317 / +362 µs | +988 / +777 µs |
| With limits and a budget (memory store) | +370 / +387 µs | +1.1 ms / +859 µs |
| With limits, metrics, and every request traced | +377 / +413 µs | +1.1 ms / +990 µs |

Streamed requests, time until the first chunk of the answer. The direct call took 552 / 528 µs at p50 and 994 / 923 µs at p99.

| Through the gateway | Adds at p50 | Adds at p99 |
|---|---|---|
| Bare | +239 / +244 µs | +835 / +993 µs |
| With limits and a budget | +262 / +274 µs | +849 / +941 µs |
| With limits, metrics, and every request traced | +254 / +264 µs | +783 / +862 µs |

Time until the last chunk of a stream adds less (+128 to +212 µs at p50, +192 to +599 µs at p99 across the configurations and the two runs), presumably because the gateway's work is mostly done before the first chunk and the rest are copied through.

What to take from it:

- The gateway adds roughly 0.3 to 0.4 ms at p50 and about 1 ms at p99 to a plain request, and about 0.25 ms and 0.8 to 1 ms to the first chunk of a stream. Next to a real model, which takes hundreds of milliseconds to seconds to answer, that is noise.
- Limits and a budget cost about 50 µs more at p50. Adding metrics and tracing every request on top of that cost at most about 30 µs more at p50 and 130 µs at p99 in these two runs, which is less than the noise, so for practical purposes it is not measurable here. Tracing at a sample ratio of 1 is the worst case for tracing.
- The error bar is the spread between rounds and runs, not the third digit. The p99 of one round of 2,500 requests moved by up to 0.8 ms between rounds of the same scenario (the "p99 of each round" column the command prints), and the pooled p99 of the same scenario differed between the two runs by up to 0.4 ms. Differences of 0.1 ms between scenarios mean nothing, and a p99 figure is good to a few tenths of a millisecond at best.
- The overhead includes a second HTTP hop. A direct call is one connection to the mock; a call through the gateway is a connection to the gateway and another from the gateway to the mock. A good part of the p50 figure is that hop.

What was not measured, and what would change the picture:

- Anything on a network: with a real network between the client and the gateway and between the gateway and the provider, the extra hop costs a round trip and TLS, and the gateway's own part becomes smaller in proportion.
- A busy gateway. The whole benchmark process (load generator, three gateways and six mocks) used about 0.8 of a core on average over the run; where the gateway saturates, memory growth over hours and behaviour with thousands of concurrent streams were not tested.
- The Redis limit store. Only the in-memory store is in the table. With Redis, each limited request also waits for a round trip to it and the script it runs; that was not measured.
- Large prompts and answers. The mock's answers are about 24 words and the prompts one line.
- Real providers.

## Reproducing it

| To do this | Run |
|---|---|
| The outage under load, in one process | `make loadtest`, or `llm-gateway loadtest -self -rate 50 -duration 30s` |
| The same with a provider that hangs | `llm-gateway loadtest -self -fault '{"hang":true}' -duration 45s -kill-at 10s -restore-at 25s`, and again with `-slow-after 200ms`, and with `-slow-after 200ms -hedge` |
| The overhead (about two and a half minutes) | `make bench` |
| A quick check that the benchmark works | `llm-gateway bench -quick` |
| The outage under load on the dashboard (needs Docker) | `make stack-up`, then `make failover`, with <http://127.0.0.1:3000> open |
| The load test against a gateway that is already running | `llm-gateway loadtest -url http://127.0.0.1:8080 -key $KEY -kill http://127.0.0.1:9001` |

`-min-success 0.99` makes `loadtest` exit with status 1 when the whole run, or any phase, falls below 99%; `-max-overhead-p99 5ms` does the same for `bench`. CI uses the first with the self-contained test and the second, with a limit of 50 ms, on a quick run: that limit is far above what the gateway adds and is there to catch something broken on a shared runner, not to grade it.

## Not verified

The compose stack has not been run on the machine these numbers come from (Docker was not running). `scripts/check-failover.sh` was rehearsed here against real gateway and mock processes and a stand-in for Prometheus and Grafana that returns canned answers, including the cases where it must fail. Whether the dashboard's success-rate query really stays at 0.99 or above through an outage on a real Prometheus is checked by the compose job in CI, where it passed on its first run (the lowest value over the 10 points of the run was 1, the second provider answered 408 requests, the first provider's breaker opened twice). I read that from the CI log; I have not looked at the Grafana panels themselves, and the `slow_after` rows above were measured only with `loadtest -self`, not on the compose stack.

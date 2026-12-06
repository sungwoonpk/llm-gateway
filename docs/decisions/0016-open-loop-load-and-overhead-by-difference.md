# 0016. Open-loop load, and overhead measured as a difference

## Decision

The load generator (`internal/loadgen`, used by `llm-gateway loadtest` and `llm-gateway bench`) is open-loop. Request *i* is scheduled for *i* / rate after the start, whether or not the earlier ones have been answered, and its latency is counted from that scheduled moment to the end of its response. Every sample is kept, so percentiles are exact (nearest rank), not estimated from a histogram.

The gateway's own overhead is the difference between two distributions measured under the same load on the same machine: the latency of a call straight to an instant mock provider, and of the same call through the gateway. Overhead at p50 is p50 through the gateway minus p50 direct, and likewise for p99. The gateway is measured in three configurations (bare, with limits and a budget, with limits, metrics and every request traced). The rounds are interleaved and their order rotates, each scenario's p99 is shown for every round, and a run fails when any request goes unanswered or the traced scenario exported nothing.

A request counts as answered only with a 2xx and, for a stream, only when the body ends with `data: [DONE]`. A request the generator could not send because too many were in flight is recorded as a failure, not dropped.

## Why

- A closed loop (send, wait for the answer, send again) slows down exactly when the system under test does. A provider that stalls for two seconds then shows up as one slow request instead of the hundred that would really have waited. Measuring from the schedule keeps the stall in the numbers. The same flaw is called coordinated omission.
- Failed requests are left out of the latency percentiles but counted in the success rate. A gateway that refuses everything in a millisecond must not look fast.
- Measuring overhead as a difference cancels what the two paths share: the load generator, the kernel's loopback, the Go HTTP client and the mock. What is left is the gateway: authentication, routing, the limiter, the access log, the metrics and the spans, plus the second HTTP hop. A direct call is one hop; a gateway call is two, and that is part of what a gateway costs.
- The mock answers at once, so the provider's own latency (hundreds of milliseconds to seconds for a real model) does not hide a difference of a fraction of a millisecond.
- Rounds are interleaved and rotated because a machine drifts: thermal state, other processes, the scheduler. Running all of one scenario and then all of the next would put the drift into the difference.
- Showing the p99 of each round is the honest error bar. A p99 from a few thousand requests moves by a few tenths of a millisecond between runs on a laptop, and a table that printed one number would look more certain than it is.
- A p99 needs many samples to mean anything: with 100 requests it is the second slowest one. The numbers in [performance.md](../performance.md) pool three rounds of 2,500 requests (7,500 per scenario and mode, so the p99 is the 75th slowest), and the quick mode of `bench`, which has 200, is only a check that the command works.

## Costs

- The load generator, the gateway and the mock share one machine and, in `bench`, one process. They compete for cores and for the Go scheduler, which adds noise and some cost to everything, the baseline included. A gateway on its own host would add its own CPU time and less contention.
- Loopback has no network latency, no TLS and no packet loss. The overhead measured is the gateway's CPU path, not what a deployment pays on a real network.
- The access log goes to a discarded writer, so its formatting is paid for but not its I/O.
- Spans go to a receiver in the same process that throws them away.
- The open loop needs a cap on requests in flight (default 4096) so that a dead target cannot exhaust memory. A request that hits the cap is reported, and the run says to lower the rate.
- Timer wake-ups on a laptop are not exact, so a request leaves up to about a millisecond after its scheduled moment. That lateness counts against the latency, which is the point of measuring from the schedule, and it is the same for both sides of the difference.

## Alternatives

- Closed loop with a fixed number of workers: simpler and what most quick scripts do, but it hides stalls.
- A histogram (HDR or Prometheus buckets) for percentiles: needed for hours of load, not for tens of thousands of samples. Keeping the samples is simpler and exact.
- A Go benchmark (`testing.B`) of the handler with a recorder: good for allocations and CPU per request, but it skips the second HTTP hop and the network stack, and it reports means, not tails.
- An external tool such as `wrk` or `vegeta`: not installed here and not something a clone of the repository would have. The generator is about 200 lines and tested.

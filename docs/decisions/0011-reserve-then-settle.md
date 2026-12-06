# 0011. Limits reserve an estimate, then settle to the real count

## Decision

A team's limits are checked once, before the request runs, in one atomic step that covers the requests per minute, the tokens per minute and the dollar budget together. The request reserves an estimate: one request, its prompt plus the longest answer it allows, and the cost of that at the most expensive provider in its chain. When the request ends, the reservation is replaced by what it really used, taken from the provider's usage numbers. A refusal is a 429 and charges nothing.

## Why

- The real token count of an answer is only known when the answer is done, and a limit that waits for it would let any number of requests start at once. Reserving first is what makes a limit hold under concurrency.
- Checking and charging in one step is what makes two instances agree. If each limit were a separate read and write, two requests could both read the same remaining count and both pass.
- Settling to the real count keeps the estimate from becoming the price: a request that reserved 1000 tokens and used 50 gives 950 back, so the limit measures what was used and the estimate only has to be safe.
- A token bucket refills continuously, so the rule is a rate, not a window with a cliff at the top of the minute.
- The reservation for the budget assumes the most expensive target in the chain, because which provider will answer is not known yet. The charge at the end uses the price of the target that did answer.

## Rules that follow

- A request that sets no answer limit reserves a configured default (`default_max_output_tokens`, 1024).
- A request whose estimate is bigger than a whole bucket is charged as one full bucket and runs when the bucket is full. Otherwise it could never run.
- An answer longer than estimated is charged in full, and the bucket may go below zero, down to minus one bucket, so the team waits before its next request. The debt is capped so that one runaway request cannot lock a team out for long.
- A request that fails before any answer reaches the client gives everything back, except the request itself.
- When the usage never arrives, for example because the client left in the middle of a stream, the request is charged the prompt estimate plus the bytes delivered divided by four.
- A settlement that cannot be made, because the store went down in between, is logged and dropped, and the estimate stays charged. That errs towards the limit.

## Costs

- A request is refused when its worst case does not fit, even if its real cost would. A budget of $0.00005 refuses a request while about half of it is unspent, if one more worst case does not fit. The demo shows this. A tighter estimate would refuse less, and a client that sets `max_tokens` gets exactly that.
- The estimate of the prompt is bytes divided by four, which is crude, and wrong for other languages and for images. It only decides what is held back for a moment.
- Requests that fail are not refunded their request count. It costs nothing and keeps a failing client from hammering a recovering provider through the gateway.

## Alternatives

- Count only after the answer: simple, and no limit under concurrency.
- Count prompt tokens exactly with a tokenizer: needs a tokenizer per provider, and the answer length is still a guess.
- A fixed window per minute: easier, and allows twice the limit around the boundary.

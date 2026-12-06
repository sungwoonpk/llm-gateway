package gateway

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/limiter"
)

// bytesPerToken is the rule of thumb the estimates use. English text averages about four bytes a token. It does not
// have to be right: it decides how much is held back before an answer exists, and the real count replaces it at the
// end. Too low and a burst gets through that the limit would have stopped; too high and requests wait a little longer
// than they should.
const bytesPerToken = 4

// priceKey identifies a target for pricing.
type priceKey struct{ provider, model string }

// limitsOf turns a team's configuration into what the limiter works with. A budget is held in millionths of a dollar,
// which is exact in a whole number.
func limitsOf(t config.Team) limiter.Limits {
	if t.Limits == nil {
		return limiter.Limits{}
	}
	l := limiter.Limits{
		RequestsPerMinute: t.Limits.RequestsPerMinute,
		TokensPerMinute:   t.Limits.TokensPerMinute,
		BudgetMicros:      int64(math.Round(t.Limits.BudgetUSD * 1e6)),
		Period:            limiter.Period(t.Limits.BudgetPeriod),
	}
	return l
}

// SetLimiter replaces the limiter, which is a memory-only one when the gateway is built. It must be called before
// the gateway serves requests.
func (g *Gateway) SetLimiter(l *limiter.Limiter) { g.limiter = l }

// estimate is what a request is expected to use, worked out before it runs.
type estimate struct {
	prompt int64
	tokens int64 // prompt plus the longest answer the request allows
	cost   int64 // millionths of a dollar, for the most expensive target in the chain
}

func (g *Gateway) estimate(req *chat.Request, rt route, lim limiter.Limits) estimate {
	var e estimate
	if raw, ok := req.Raw("messages"); ok {
		e.prompt = int64(len(raw)+bytesPerToken-1) / bytesPerToken
	}
	out := g.maxOutput(req)
	e.tokens = e.prompt + out
	if lim.BudgetMicros > 0 {
		// Which provider will answer is not known yet, so the reservation assumes the most expensive one.
		for _, t := range rt.targets {
			if p, ok := g.prices[priceKey{t.Name, t.Model}]; ok {
				e.cost = max(e.cost, costOf(p, e.prompt, out))
			}
		}
	}
	return e
}

// maxOutput is the longest answer a request allows, or the configured default when it sets no limit.
func (g *Gateway) maxOutput(req *chat.Request) int64 {
	for _, name := range []string{"max_completion_tokens", "max_tokens"} {
		if raw, ok := req.Raw(name); ok {
			if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return int64(g.cfg.Limiter.DefaultMaxOutputTokens)
}

// costOf is in millionths of a dollar. A price in dollars per million tokens is, as a number, the cost of one token in
// millionths of a dollar, so no scaling is needed. Rounding up means a request is never charged as free.
func costOf(p config.Price, prompt, completion int64) int64 {
	return int64(math.Ceil(float64(prompt)*p.InputPerMillion + float64(completion)*p.OutputPerMillion))
}

// admit asks the limiter for permission and, if it is refused, answers the request. The ticket is nil for a team with
// no limits. When ok is false the response has been written.
func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, in *info, team string, req *chat.Request, rt route) (tk *limiter.Ticket, est estimate, ok bool) {
	lim := g.limits[team]
	if lim.Unlimited() {
		return nil, estimate{}, true
	}
	est = g.estimate(req, rt, lim)
	ctx, span := g.tel.tracer.Start(r.Context(), "limiter.admit")
	tk, d, err := g.limiter.Admit(ctx, team, lim, est.tokens, est.cost)
	span.SetAttributes(attribute.Int64("llm_gateway.limit.reserved_tokens", est.tokens),
		attribute.Bool("llm_gateway.limiter.degraded", g.limiter.Degraded()), attribute.Bool("llm_gateway.limit.allowed", err == nil && d.Allowed))
	if err == nil && !d.Allowed {
		span.SetAttributes(attribute.String("llm_gateway.limit.reason", string(d.Reason)))
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
	if err != nil {
		g.tel.limited(team, "unavailable")
		in.outcome, in.errText = "limiter_unavailable", err.Error()
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "rate_limiter_unavailable", "the rate limit store is unavailable and this gateway is set to refuse requests until it is back")
		return nil, est, false
	}
	setLimitHeaders(w, lim, d)
	if d.Allowed {
		return tk, est, true
	}
	g.tel.limited(team, string(d.Reason))
	switch d.Reason {
	case limiter.ReasonBudget:
		in.outcome = "budget_exceeded"
		// A client that retries a budget refusal gets the same answer until the period ends, so it is told not to.
		w.Header().Set("X-Should-Retry", "false")
		writeError(w, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf(
			"the budget of $%.2f per %s for team %q has no room for this request; it starts again at %s",
			float64(lim.BudgetMicros)/1e6, lim.Period, team, d.BudgetResets.UTC().Format(time.RFC3339)))
	default:
		in.outcome = "rate_limited"
		w.Header().Set("Retry-After", seconds(max(d.RetryAfter, time.Second)))
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", fmt.Sprintf(
			"team %q is over its %s per minute limit; try again in %s", team, d.Reason, d.RetryAfter.Round(time.Second)))
	}
	return nil, est, false
}

// setLimitHeaders tells the client where it stands, in the headers OpenAI's API uses for requests and tokens.
func setLimitHeaders(w http.ResponseWriter, lim limiter.Limits, d limiter.Decision) {
	h := w.Header()
	if lim.RequestsPerMinute > 0 && d.RemainingRequests >= 0 {
		h.Set("X-RateLimit-Limit-Requests", strconv.FormatInt(lim.RequestsPerMinute, 10))
		h.Set("X-RateLimit-Remaining-Requests", strconv.FormatInt(d.RemainingRequests, 10))
	}
	if lim.TokensPerMinute > 0 && d.RemainingTokens >= 0 {
		h.Set("X-RateLimit-Limit-Tokens", strconv.FormatInt(lim.TokensPerMinute, 10))
		h.Set("X-RateLimit-Remaining-Tokens", strconv.FormatInt(d.RemainingTokens, 10))
	}
	if lim.BudgetMicros > 0 && d.BudgetRemaining >= 0 {
		h.Set("X-Budget-Remaining-Usd", strconv.FormatFloat(float64(d.BudgetRemaining)/1e6, 'f', 6, 64))
		h.Set("X-Budget-Resets", d.BudgetResets.UTC().Format(time.RFC3339))
	}
}

// costOf is what a finished request cost in dollars, from the usage the provider reported and the price of the target
// that answered. It is zero when either is missing.
func (g *Gateway) costOf(in *info) float64 {
	if in.usage == nil {
		return 0
	}
	p, ok := g.prices[priceKey{in.provider, in.upstreamModel}]
	if !ok {
		return 0
	}
	return float64(costOf(p, int64(in.usage.PromptTokens), int64(in.usage.CompletionTokens))) / 1e6
}

// settle replaces the reservation with what the request really used. A request that failed before any answer reached
// the client gives everything back.
func (g *Gateway) settle(tk *limiter.Ticket, in *info, est estimate) {
	if tk == nil {
		return
	}
	var prompt, completion int64
	switch {
	case in.usage != nil:
		prompt, completion = int64(in.usage.PromptTokens), int64(in.usage.CompletionTokens)
	case in.outBytes > 0:
		// An answer was delivered but its usage never arrived, for instance because the client left mid-stream.
		prompt, completion = est.prompt, (in.outBytes+bytesPerToken-1)/bytesPerToken
	}
	var cost int64
	if p, ok := g.prices[priceKey{in.provider, in.upstreamModel}]; ok {
		cost = costOf(p, prompt, completion)
	}
	tk.Settle(prompt+completion, cost)
}

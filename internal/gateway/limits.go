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

// limitsOf turns the configured limits of a team or a key into what the limiter works with. A budget is held in
// millionths of a dollar, which is exact in a whole number.
func limitsOf(l *config.Limits) limiter.Limits {
	if l == nil {
		return limiter.Limits{}
	}
	return limiter.Limits{
		RequestsPerMinute: l.RequestsPerMinute,
		TokensPerMinute:   l.TokensPerMinute,
		BudgetMicros:      int64(math.Round(l.BudgetUSD * 1e6)),
		Period:            limiter.Period(l.BudgetPeriod),
	}
}

// scope is one set of limits a request has to fit in: its key's own, and its team's.
type scope struct {
	kind    string // "key" or "team"
	name    string // the key's id, or the team's name
	team    string
	subject string // what the limiter counts this scope under
	lim     limiter.Limits
}

// teamSubject and keySubject name the counters of a team and of one key in the limiter, and in Redis. They start with
// different letters, and a key's subject says how long the team name is, so no team name can make one subject equal
// another: a team called "a/b" cannot share counters with key "b" of team "a".
func teamSubject(team string) string { return "t/" + team }

func keySubject(team, key string) string {
	return "k/" + strconv.Itoa(len(team)) + "/" + team + "/" + key
}

// scopesOf lists the limits that apply to a request, narrowest first. A scope with no limits is left out.
func (s *snapshot) scopesOf(id identity) []scope {
	var scopes []scope
	if l, ok := s.keyLims[id]; ok {
		scopes = append(scopes, scope{kind: "key", name: id.keyID, team: id.team, subject: keySubject(id.team, id.keyID), lim: l})
	}
	if l := s.limits[id.team]; !l.Unlimited() {
		scopes = append(scopes, scope{kind: "team", name: id.team, team: id.team, subject: teamSubject(id.team), lim: l})
	}
	return scopes
}

// who names the scope in a message to the client.
func (sc scope) who() string {
	if sc.kind == "key" {
		return fmt.Sprintf("key %q of team %q", sc.name, sc.team)
	}
	return fmt.Sprintf("team %q", sc.name)
}

// metricKey is the value of the key label of the limited counter: the key's id when a key's own limit refused, and
// empty when the team's did.
func (sc scope) metricKey() string {
	if sc.kind == "key" {
		return sc.name
	}
	return ""
}

// admission is the reservations of one request, one for each scope it was admitted to.
type admission struct{ tickets []*limiter.Ticket }

func (a *admission) settle(tokens, cost int64) {
	for _, tk := range a.tickets {
		tk.Settle(tokens, cost)
	}
}

// release undoes every reservation made so far.
func (a *admission) release() {
	for _, tk := range a.tickets {
		tk.Release()
	}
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

// estimate works out what a request is expected to use. withCost says whether any limit that applies has a budget, so
// that the price is only worked out when it is needed.
func (s *snapshot) estimate(req *chat.Request, rt route, withCost bool) estimate {
	var e estimate
	// The prompt is the messages and the tools offered: the definitions of tools are text the model reads, and an agent
	// can send thousands of tokens of them with every request.
	var size int
	for _, name := range []string{"messages", "tools"} {
		if raw, ok := req.Raw(name); ok {
			size += len(raw)
		}
	}
	e.prompt = int64(size+bytesPerToken-1) / bytesPerToken
	out := s.maxOutput(req)
	e.tokens = e.prompt + out
	if withCost {
		// Which provider will answer is not known yet, so the reservation assumes the most expensive one.
		for _, t := range rt.targets {
			if p, ok := s.prices[priceKey{t.Name, t.Model}]; ok {
				e.cost = max(e.cost, costOf(p, e.prompt, out))
			}
		}
	}
	return e
}

// maxOutput is the longest answer a request allows, or the configured default when it sets no limit.
func (s *snapshot) maxOutput(req *chat.Request) int64 {
	for _, name := range []string{"max_completion_tokens", "max_tokens"} {
		if raw, ok := req.Raw(name); ok {
			if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return int64(s.cfg.Limiter.DefaultMaxOutputTokens)
}

// costOf is in millionths of a dollar. A price in dollars per million tokens is, as a number, the cost of one token in
// millionths of a dollar, so no scaling is needed. Rounding up means a request is never charged as free.
func costOf(p config.Price, prompt, completion int64) int64 {
	return int64(math.Ceil(float64(prompt)*p.InputPerMillion + float64(completion)*p.OutputPerMillion))
}

// admit asks the limiter for permission and, if it is refused, answers the request. A request has to fit in its key's
// own limits, if the key has any, and in its team's. The key is asked first, and when the team then refuses, the key's
// reservation is released as if it had never been made: a request that did not run uses up nothing. The admission is
// nil for a request with no limits at all. When ok is false the response has been written.
func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, in *info, id identity, req *chat.Request, rt route) (adm *admission, est estimate, ok bool) {
	scopes := in.snap.scopesOf(id)
	if len(scopes) == 0 {
		return nil, estimate{}, true
	}
	withCost := false
	for _, sc := range scopes {
		withCost = withCost || sc.lim.BudgetMicros > 0
	}
	est = in.snap.estimate(req, rt, withCost)
	adm = &admission{}
	decisions := make([]limiter.Decision, 0, len(scopes))
	for _, sc := range scopes {
		tk, d, err := g.admitScope(r, sc, est)
		if err != nil {
			adm.release()
			g.tel.limited(sc.team, sc.metricKey(), "unavailable")
			in.outcome, in.errText, in.limitedBy = "limiter_unavailable", err.Error(), sc.kind
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "rate_limiter_unavailable", "the rate limit store is unavailable and this gateway is set to refuse requests until it is back")
			return nil, est, false
		}
		if !d.Allowed {
			adm.release()
			g.refuse(w, in, sc, d)
			return nil, est, false
		}
		adm.tickets = append(adm.tickets, tk)
		decisions = append(decisions, d)
	}
	setLimitHeaders(w, scopes, decisions)
	return adm, est, true
}

// admitScope asks the limiter about one scope, in a span of its own.
func (g *Gateway) admitScope(r *http.Request, sc scope, est estimate) (*limiter.Ticket, limiter.Decision, error) {
	ctx, span := g.tel.tracer.Start(r.Context(), "limiter.admit")
	tk, d, err := g.limiter.Admit(ctx, sc.subject, sc.lim, est.tokens, est.cost)
	span.SetAttributes(attribute.String("llm_gateway.limit.scope", sc.kind), attribute.Int64("llm_gateway.limit.reserved_tokens", est.tokens),
		attribute.Bool("llm_gateway.limiter.degraded", g.limiter.Degraded()), attribute.Bool("llm_gateway.limit.allowed", err == nil && d.Allowed))
	if err == nil && !d.Allowed {
		span.SetAttributes(attribute.String("llm_gateway.limit.reason", string(d.Reason)))
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
	return tk, d, err
}

// refuse answers a request that one scope's limit turned away.
func (g *Gateway) refuse(w http.ResponseWriter, in *info, sc scope, d limiter.Decision) {
	setLimitHeaders(w, []scope{sc}, []limiter.Decision{d})
	g.tel.limited(sc.team, sc.metricKey(), string(d.Reason))
	in.limitedBy = sc.kind
	switch d.Reason {
	case limiter.ReasonBudget:
		in.outcome = "budget_exceeded"
		// A client that retries a budget refusal gets the same answer until the period ends, so it is told not to.
		w.Header().Set("X-Should-Retry", "false")
		writeError(w, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf(
			"the budget of $%.2f per %s for %s has no room for this request; it starts again at %s",
			float64(sc.lim.BudgetMicros)/1e6, sc.lim.Period, sc.who(), d.BudgetResets.UTC().Format(time.RFC3339)))
	default:
		in.outcome = "rate_limited"
		w.Header().Set("Retry-After", seconds(max(d.RetryAfter, time.Second)))
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", fmt.Sprintf(
			"%s is over its %s per minute limit; try again in %s", sc.who(), d.Reason, d.RetryAfter.Round(time.Second)))
	}
}

// setLimitHeaders tells the client where it stands, in the headers OpenAI's API uses for requests and tokens. When
// both a key and its team limit something, the client is told about whichever has less left, because that is the one
// that will stop it first.
func setLimitHeaders(w http.ResponseWriter, scopes []scope, ds []limiter.Decision) {
	h := w.Header()
	// tightest finds the scope with the least left of one kind of limit, among those that have it.
	tightest := func(limit func(limiter.Limits) int64, left func(limiter.Decision) int64) (i int, found bool) {
		for j, sc := range scopes {
			if limit(sc.lim) > 0 && left(ds[j]) >= 0 && (!found || left(ds[j]) < left(ds[i])) {
				i, found = j, true
			}
		}
		return i, found
	}
	if i, ok := tightest(func(l limiter.Limits) int64 { return l.RequestsPerMinute }, func(d limiter.Decision) int64 { return d.RemainingRequests }); ok {
		h.Set("X-RateLimit-Limit-Requests", strconv.FormatInt(scopes[i].lim.RequestsPerMinute, 10))
		h.Set("X-RateLimit-Remaining-Requests", strconv.FormatInt(ds[i].RemainingRequests, 10))
	}
	if i, ok := tightest(func(l limiter.Limits) int64 { return l.TokensPerMinute }, func(d limiter.Decision) int64 { return d.RemainingTokens }); ok {
		h.Set("X-RateLimit-Limit-Tokens", strconv.FormatInt(scopes[i].lim.TokensPerMinute, 10))
		h.Set("X-RateLimit-Remaining-Tokens", strconv.FormatInt(ds[i].RemainingTokens, 10))
	}
	if i, ok := tightest(func(l limiter.Limits) int64 { return l.BudgetMicros }, func(d limiter.Decision) int64 { return d.BudgetRemaining }); ok {
		h.Set("X-Budget-Remaining-Usd", strconv.FormatFloat(float64(ds[i].BudgetRemaining)/1e6, 'f', 6, 64))
		h.Set("X-Budget-Resets", ds[i].BudgetResets.UTC().Format(time.RFC3339))
	}
}

// costMicros is what a finished request cost in millionths of a dollar, from the usage the provider reported and the
// price of the target that answered. It is zero when either is missing.
func (s *snapshot) costMicros(in *info) int64 {
	if in.usage == nil {
		return 0
	}
	p, ok := s.prices[priceKey{in.provider, in.upstreamModel}]
	if !ok {
		return 0
	}
	return costOf(p, int64(in.usage.PromptTokens), int64(in.usage.CompletionTokens))
}

// costOf is that cost in dollars.
func (s *snapshot) costOf(in *info) float64 { return float64(s.costMicros(in)) / 1e6 }

// settle replaces the reservation with what the request really used. A request that failed before any answer reached
// the client gives everything back.
func (g *Gateway) settle(adm *admission, in *info, est estimate) {
	if adm == nil {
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
	if p, ok := in.snap.prices[priceKey{in.provider, in.upstreamModel}]; ok {
		cost = costOf(p, prompt, completion)
	}
	adm.settle(prompt+completion, cost)
}

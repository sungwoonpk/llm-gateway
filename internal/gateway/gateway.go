// Package gateway is the HTTP front door: it authenticates a team's key, resolves the model alias a client asked for
// and relays the request to the provider behind it, streaming the answer back as it arrives.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/limiter"
	"github.com/sungwoonpk/llm-gateway/internal/router"
	"github.com/sungwoonpk/llm-gateway/internal/usage"
)

// route is the chain of providers behind one model alias.
type route struct {
	alias   string
	targets []router.Target
}

type identity struct {
	team  string
	keyID string
}

type team struct {
	allowed map[string]bool // empty means every model
}

// snapshot is everything the gateway derives from the configuration that a reload can replace: the model chains and
// their prices, the teams and their keys and limits. A request takes the current snapshot when it starts and uses that
// one until it ends, so a reload in the middle of a request changes nothing for it.
type snapshot struct {
	cfg     *config.Config
	routes  map[string]route
	keys    map[[sha256.Size]byte]identity
	teams   map[string]team
	limits  map[string]limiter.Limits   // by team name
	keyLims map[identity]limiter.Limits // by team and key id, only for keys that have limits of their own
	prices  map[priceKey]config.Price
}

// buildSnapshot turns a configuration into what requests work with. providers is keyed by provider name and holds every
// provider the configuration uses.
func buildSnapshot(cfg *config.Config, providers map[string]chat.Provider) (*snapshot, error) {
	s := &snapshot{
		cfg:     cfg,
		routes:  map[string]route{},
		keys:    map[[sha256.Size]byte]identity{},
		teams:   map[string]team{},
		limits:  map[string]limiter.Limits{},
		keyLims: map[identity]limiter.Limits{},
		prices:  map[priceKey]config.Price{},
	}
	slowAfter, hedge := map[string]time.Duration{}, map[string]bool{}
	for _, p := range cfg.Providers {
		slowAfter[p.Name], hedge[p.Name] = p.SlowAfter.Duration, p.Hedge
	}
	for _, m := range cfg.Models {
		rt := route{alias: m.Alias}
		for _, t := range m.Targets {
			p, ok := providers[t.Provider]
			if !ok {
				return nil, fmt.Errorf("model %q uses provider %q, which was not built", m.Alias, t.Provider)
			}
			rt.targets = append(rt.targets, router.Target{Provider: p, Name: t.Provider, Model: t.Model, SlowAfter: slowAfter[t.Provider], Hedge: hedge[t.Provider]})
			if t.Price != nil {
				s.prices[priceKey{t.Provider, t.Model}] = *t.Price
			}
		}
		s.routes[m.Alias] = rt
	}
	for _, t := range cfg.Teams {
		allowed := map[string]bool{}
		for _, a := range t.Models {
			allowed[a] = true
		}
		s.teams[t.Name] = team{allowed: allowed}
		s.limits[t.Name] = limitsOf(t.Limits)
		for _, k := range t.Keys {
			raw, err := hex.DecodeString(k.SHA256)
			if err != nil || len(raw) != sha256.Size {
				return nil, fmt.Errorf("team %q key %q: bad sha256", t.Name, k.ID)
			}
			s.keys[[sha256.Size]byte(raw)] = identity{team: t.Name, keyID: k.ID}
			if l := limitsOf(k.Limits); !l.Unlimited() {
				s.keyLims[identity{team: t.Name, keyID: k.ID}] = l
			}
		}
	}
	return s, nil
}

// Gateway is an http.Handler.
type Gateway struct {
	snap      atomic.Pointer[snapshot]
	reloadMu  sync.Mutex // one reload at a time
	providers map[string]chat.Provider
	router    *router.Router
	log       *slog.Logger
	mux       *http.ServeMux

	tel     *telemetry
	limiter *limiter.Limiter
	usage   *usage.Ledger
	now     func() time.Time
}

// New wires the configuration to the providers. providers is keyed by provider name. The options are for the router,
// and exist so that tests can control time and the wait between retries.
func New(cfg *config.Config, providers map[string]chat.Provider, log *slog.Logger, opts ...router.Option) (*Gateway, error) {
	g := &Gateway{
		providers: providers,
		log:       log,
		tel:       newTelemetry(),
		now:       time.Now,
		// Replaced by SetUsage when the totals are shared through Redis.
		usage: usage.New(usage.NewMemory(nil), usage.Options{Log: log}),
		// Replaced by SetLimiter when the counters are shared through Redis.
		limiter: limiter.New(limiter.Options{Log: log}),
	}
	snap, err := buildSnapshot(cfg, providers)
	if err != nil {
		return nil, err
	}
	g.snap.Store(snap)
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	opts = append([]router.Option{router.WithObserver(g.tel), router.OnBreakerChange(func(provider string, from, to router.State) {
		log.Warn("circuit breaker changed", "provider", provider, "from", from.String(), "to", to.String())
		g.tel.breakerChanged(provider, to)
	})}, opts...)
	g.router = router.New(policyOf(cfg.Routing), names, opts...)
	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	g.mux.HandleFunc("GET /v1/models", g.listModels)
	g.mux.HandleFunc("GET /v1/usage", g.keyUsage)
	g.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	return g, nil
}

func policyOf(r config.Routing) router.Policy {
	p := router.Policy{
		MaxAttemptsPerTarget: r.MaxAttemptsPerTarget,
		MaxTotalAttempts:     r.MaxTotalAttempts,
		BackoffInitial:       r.BackoffInitial.Duration,
		BackoffMax:           r.BackoffMax.Duration,
		Breaker:              router.BreakerConfig{FailureThreshold: r.BreakerFailures, OpenFor: r.BreakerOpenFor.Duration},
		RetryBudget:          router.BudgetConfig{Max: r.RetryBudgetMax},
	}
	if r.RetryBudgetRatio != nil {
		p.RetryBudget.Ratio = *r.RetryBudgetRatio
	}
	return p
}

// RestartError is what Reload returns for a configuration that differs from the running one in settings that are only
// read at start-up.
type RestartError struct{ Sections []string }

func (e *RestartError) Error() string {
	return "these settings differ from the running configuration and need a restart to change: " + strings.Join(e.Sections, ", ") +
		"; the configuration in use has not changed"
}

// Reload replaces the teams and the models of a running gateway with those of next, all at once or not at all, and
// returns what changed, one line each. Requests that are already running finish under the configuration they started
// with. Counters (limits, usage, circuit breakers, retry budgets) are not touched: they are kept by team, key and
// provider, and a team or key that is still there keeps what it has used.
//
// Everything else in the configuration is read once at start-up and holds resources made from it. If next differs from
// the running configuration in any of those settings, Reload returns a *RestartError and changes nothing.
func (g *Gateway) Reload(next *config.Config) ([]string, error) {
	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()
	cur := g.snap.Load().cfg
	if sections := cur.RestartSections(next); len(sections) > 0 {
		g.tel.reloaded("needs_restart")
		return nil, &RestartError{Sections: sections}
	}
	snap, err := buildSnapshot(next, g.providers)
	if err != nil {
		g.tel.reloaded("failed")
		return nil, err
	}
	g.snap.Store(snap)
	g.tel.reloaded("ok")
	return cur.Changes(next), nil
}

// RejectReload counts a reload that never reached the gateway because the file could not be read or is not valid.
func (g *Gateway) RejectReload() { g.tel.reloaded("invalid") }

// Router exposes the router, so that a caller such as the demo can look at the state of the circuit breakers.
func (g *Gateway) Router() *router.Router { return g.router }

// HashKey is how a key is stored in the configuration file.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// info is what one request learns about itself on the way through. It is logged once, when the request ends.
type info struct {
	// snap is the configuration this request runs under, taken when it started.
	snap     *snapshot
	id       string
	team     string
	keyID    string
	model    string
	provider string
	// alias is the model alias the request resolved to. Unlike model, which is whatever the client wrote, it is always
	// one the configuration defines, so it is safe to use as a metric label.
	alias string
	// upstreamModel is the name the answering provider knows the model by, which is what its price is listed under.
	upstreamModel string
	// outBytes is how much answer reached the client, for charging a request whose usage never arrived.
	outBytes int64
	attempts []string
	fallback bool
	stream   bool
	outcome  string
	usage    *chat.Usage
	ttft     time.Duration
	errText  string
	// limitedBy is "key" or "team" when one of their limits refused the request.
	limitedBy string
}

type ctxKey struct{}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	began := g.now() // the same moment on the gateway's own clock, which is what decides the day a request belongs to
	in := &info{id: requestID(r), outcome: "ok", snap: g.snap.Load()}
	w.Header().Set("X-Request-Id", in.id)
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	ctx, span := g.tel.begin(r)
	if span != nil {
		if id := traceIDHeader(span); id != "" {
			w.Header().Set("X-Trace-Id", id)
		}
	}
	g.mux.ServeHTTP(rec, r.WithContext(context.WithValue(ctx, ctxKey{}, in)))
	g.tel.end(span, in, rec.status, time.Since(start), in.snap.costOf(in))
	g.recordUsage(r, in, began)

	attrs := []any{
		"request_id", in.id, "method", r.Method, "path", r.URL.Path, "status", rec.status,
		"outcome", in.outcome, "duration_ms", time.Since(start).Milliseconds(),
	}
	if in.team != "" {
		attrs = append(attrs, "team", in.team, "key", in.keyID)
	}
	if in.model != "" {
		attrs = append(attrs, "model", in.model, "stream", in.stream)
	}
	if in.provider != "" {
		attrs = append(attrs, "provider", in.provider)
	}
	if len(in.attempts) > 0 {
		attrs = append(attrs, "attempts", in.attempts, "fallback", in.fallback)
	}
	if in.ttft > 0 {
		attrs = append(attrs, "ttft_ms", in.ttft.Milliseconds())
	}
	if in.usage != nil {
		attrs = append(attrs, "prompt_tokens", in.usage.PromptTokens, "completion_tokens", in.usage.CompletionTokens)
	}
	if in.limitedBy != "" {
		attrs = append(attrs, "limited_by", in.limitedBy)
	}
	if in.errText != "" {
		attrs = append(attrs, "error", in.errText)
	}
	level := slog.LevelInfo
	if rec.status >= 500 {
		level = slog.LevelWarn
	}
	g.log.Log(r.Context(), level, "request", attrs...)
}

func infoOf(r *http.Request) *info { return r.Context().Value(ctxKey{}).(*info) }

// requestID keeps a caller's own id when it is short and plain, so a trace can be followed across systems, and makes
// one otherwise.
func requestID(r *http.Request) string {
	if v := r.Header.Get("X-Request-Id"); v != "" && len(v) <= 64 && plainID(v) {
		return v
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}

func plainID(s string) bool {
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// recorder remembers the status code. Unwrap lets http.ResponseController reach the real writer to flush it.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// authenticate maps "Authorization: Bearer <key>" to a team. The key is hashed first and the hash is looked up, so
// the comparison never touches the key itself and a guess learns nothing from how long the lookup takes.
func (s *snapshot) authenticate(r *http.Request) (identity, bool) {
	h := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || token == "" {
		return identity{}, false
	}
	id, ok := s.keys[sha256.Sum256([]byte(strings.TrimSpace(token)))]
	return id, ok
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	in := infoOf(r)
	id, ok := in.snap.authenticate(r)
	if !ok {
		in.outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required: send it as 'Authorization: Bearer <key>'")
		return
	}
	in.team, in.keyID = id.team, id.keyID

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, in.snap.cfg.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			in.outcome = "too_large"
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("the request body is larger than %d bytes", tooBig.Limit))
			return
		}
		in.outcome = "client_gone"
		return
	}
	req, err := chat.ParseRequest(body)
	if err != nil {
		in.outcome = "bad_request"
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	in.model, in.stream = req.Model, req.Stream

	rt, ok := in.snap.routes[req.Model]
	if ok {
		in.alias = req.Model
	}
	if t := in.snap.teams[id.team]; !ok || (len(t.allowed) > 0 && !t.allowed[req.Model]) {
		// The same answer for a model that does not exist and one this team may not use, so the list of models
		// cannot be probed through another team's key.
		in.outcome = "model_not_found"
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("the model %q does not exist or is not available to this key", req.Model))
		return
	}

	adm, est, ok := g.admit(w, r, in, id, req, rt)
	if !ok {
		return
	}
	defer g.settle(adm, in, est) // runs when the answer is done, whichever way it ended

	if req.Stream {
		g.relayStream(w, r, in, req, rt)
		return
	}
	resp, res, err := g.router.Chat(r.Context(), req, rt.targets)
	g.noteRouting(w, in, res)
	if err != nil {
		g.upstreamFailed(w, r, in, err)
		return
	}
	in.usage, in.outBytes = resp.Usage, int64(len(resp.Body))
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp.Body)
}

// noteRouting records which provider answered and how many tries it took, in the log and in headers the client can
// read. It must run before the first byte of the body is written.
func (g *Gateway) noteRouting(w http.ResponseWriter, in *info, res router.Result) {
	in.attempts, in.fallback = res.AttemptLog(), res.Fallback
	if res.Provider != "" {
		in.provider, in.upstreamModel = res.Provider, res.Model
		w.Header().Set("X-Gateway-Provider", res.Provider)
	}
	if n := res.Calls(); n > 0 {
		w.Header().Set("X-Gateway-Attempts", strconv.Itoa(n))
	}
}

// relayStream forwards a streamed answer. The router has already read the first chunk, and has already moved on to
// another provider if the first one failed to deliver it, so a provider that fails at the start produces either an
// answer from the next one or a real error status. After the first byte reaches the client a failure can only be
// reported inside the stream.
func (g *Gateway) relayStream(w http.ResponseWriter, r *http.Request, in *info, req *chat.Request, rt route) {
	start := time.Now()
	st, res, err := g.router.Stream(r.Context(), req, rt.targets)
	g.noteRouting(w, in, res)
	if err != nil {
		g.upstreamFailed(w, r, in, err)
		return
	}
	defer func() { _ = st.Close() }()

	chunk, err := st.Recv() // the chunk the router read ahead, replayed
	if err != nil {
		g.upstreamFailed(w, r, in, err)
		return
	}
	in.ttft = time.Since(start)

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // tells a reverse proxy in front not to hold the chunks back
	w.WriteHeader(http.StatusOK)

	for {
		if chunk.Usage != nil {
			in.usage = chunk.Usage
		}
		// The usage-only chunk was asked for by the gateway, not by the client, so the client does not get it.
		if !(chunk.UsageOnly && !req.WantsUsage) {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk.Data); err != nil || rc.Flush() != nil {
				in.outcome = "client_gone"
				return
			}
			in.outBytes += int64(len(chunk.Data))
		}
		chunk, err = st.Recv()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			_ = rc.Flush()
			return
		}
		if err != nil {
			if r.Context().Err() != nil {
				in.outcome = "client_gone"
				return
			}
			_, code, msg := classify(err)
			in.outcome, in.errText = "stream_error", err.Error()
			// The status line is gone, so the failure travels as an event, and there is no [DONE]: a client that
			// sees the stream end without one knows the answer is incomplete.
			b, _ := json.Marshal(errorBody(code, msg))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			_ = rc.Flush()
			return
		}
	}
}

// upstreamFailed answers a request whose upstream failed before anything was sent.
func (g *Gateway) upstreamFailed(w http.ResponseWriter, r *http.Request, in *info, err error) {
	if r.Context().Err() != nil {
		in.outcome = "client_gone"
		return
	}
	status, code, msg := classify(err)
	in.outcome, in.errText = "upstream_error", err.Error()
	var ue *chat.UpstreamError
	var ex *router.ExhaustedError
	switch {
	case errors.As(err, &ex) && ex.Last == nil && ex.RetryAfter > 0:
		w.Header().Set("Retry-After", seconds(ex.RetryAfter))
	case errors.As(err, &ue) && ue.RetryAfter > 0 && status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", seconds(ue.RetryAfter))
	}
	writeError(w, status, code, msg)
}

// classify decides what the client is told about an upstream failure. The upstream's own words are passed on when they
// help the client, but its status is not, because most upstream failures are the gateway's problem, not the client's.
func classify(err error) (status int, code, msg string) {
	var un *chat.UnsupportedError
	var ex *router.ExhaustedError
	if errors.As(err, &ex) && ex.Last == nil {
		// No provider failed. Either none could express the request, which is the client's to change, or every
		// provider was being kept out by its circuit breaker, which is nobody's fault and will pass.
		if u := ex.Unsupported(); u != nil {
			return http.StatusBadRequest, "unsupported_by_provider", u.Error()
		}
		return http.StatusServiceUnavailable, "all_providers_unavailable", "every provider for this model is temporarily unavailable"
	}
	if errors.As(err, &un) {
		return http.StatusBadRequest, "unsupported_by_provider", un.Error()
	}
	var ue *chat.UpstreamError
	if errors.As(err, &ue) && ue.Status != 0 {
		text := chat.Message(ue.Body)
		switch {
		case ue.Status == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "upstream_rate_limited", "the provider is rate limiting this gateway: " + text
		case ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden || ue.Status == http.StatusProxyAuthRequired:
			// The client's request was fine. It is the gateway's own credential that the provider refused.
			return http.StatusBadGateway, "upstream_auth_failed", "the provider refused the gateway's credentials"
		case ue.Status >= 400 && ue.Status < 500:
			return ue.Status, "upstream_rejected_request", "the provider rejected the request: " + text
		}
		return http.StatusBadGateway, "upstream_error", fmt.Sprintf("the provider failed with status %d", ue.Status)
	}
	if chat.IsTimeout(err) {
		return http.StatusGatewayTimeout, "upstream_timeout", "the provider did not answer in time"
	}
	return http.StatusBadGateway, "upstream_unreachable", "the provider could not be reached or its answer was cut off"
}

func (g *Gateway) listModels(w http.ResponseWriter, r *http.Request) {
	in := infoOf(r)
	id, ok := in.snap.authenticate(r)
	if !ok {
		in.outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required: send it as 'Authorization: Bearer <key>'")
		return
	}
	in.team, in.keyID = id.team, id.keyID
	t := in.snap.teams[id.team]
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	for alias := range in.snap.routes {
		if len(t.allowed) == 0 || t.allowed[alias] {
			// Which providers stand behind an alias is the operator's business, not the client's.
			data = append(data, model{ID: alias, Object: "model", OwnedBy: "llm-gateway"})
		}
	}
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func errorBody(code, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": errorType(code), "code": code}}
}

func seconds(d time.Duration) string { return strconv.Itoa(int((d + time.Second - 1) / time.Second)) }

func errorType(code string) string {
	switch code {
	case "invalid_api_key":
		return "authentication_error"
	case "invalid_request_error", "request_too_large", "model_not_found", "team_not_found", "unsupported_by_provider":
		return "invalid_request_error"
	case "rate_limit_exceeded":
		return "rate_limit_error"
	case "budget_exceeded":
		return "insufficient_quota"
	}
	return "api_error"
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody(code, msg))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

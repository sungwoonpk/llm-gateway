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
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
)

type route struct {
	alias        string
	providerName string
	provider     chat.Provider
	model        string
}

type identity struct {
	team  string
	keyID string
}

type team struct {
	allowed map[string]bool // empty means every model
}

// Gateway is an http.Handler.
type Gateway struct {
	cfg    *config.Config
	routes map[string]route
	keys   map[[sha256.Size]byte]identity
	teams  map[string]team
	log    *slog.Logger
	mux    *http.ServeMux
}

// New wires the configuration to the providers. providers is keyed by provider name.
func New(cfg *config.Config, providers map[string]chat.Provider, log *slog.Logger) (*Gateway, error) {
	g := &Gateway{
		cfg:    cfg,
		routes: map[string]route{},
		keys:   map[[sha256.Size]byte]identity{},
		teams:  map[string]team{},
		log:    log,
	}
	for _, m := range cfg.Models {
		p, ok := providers[m.Provider]
		if !ok {
			return nil, fmt.Errorf("model %q uses provider %q, which was not built", m.Alias, m.Provider)
		}
		g.routes[m.Alias] = route{alias: m.Alias, providerName: m.Provider, provider: p, model: m.Model}
	}
	for _, t := range cfg.Teams {
		allowed := map[string]bool{}
		for _, a := range t.Models {
			allowed[a] = true
		}
		g.teams[t.Name] = team{allowed: allowed}
		for _, k := range t.Keys {
			raw, err := hex.DecodeString(k.SHA256)
			if err != nil || len(raw) != sha256.Size {
				return nil, fmt.Errorf("team %q key %q: bad sha256", t.Name, k.ID)
			}
			g.keys[[sha256.Size]byte(raw)] = identity{team: t.Name, keyID: k.ID}
		}
	}
	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	g.mux.HandleFunc("GET /v1/models", g.listModels)
	g.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	return g, nil
}

// HashKey is how a key is stored in the configuration file.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// info is what one request learns about itself on the way through. It is logged once, when the request ends.
type info struct {
	id       string
	team     string
	keyID    string
	model    string
	provider string
	stream   bool
	outcome  string
	usage    *chat.Usage
	ttft     time.Duration
	errText  string
}

type ctxKey struct{}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	in := &info{id: requestID(r), outcome: "ok"}
	w.Header().Set("X-Request-Id", in.id)
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	g.mux.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), ctxKey{}, in)))

	attrs := []any{
		"request_id", in.id, "method", r.Method, "path", r.URL.Path, "status", rec.status,
		"outcome", in.outcome, "duration_ms", time.Since(start).Milliseconds(),
	}
	if in.team != "" {
		attrs = append(attrs, "team", in.team, "key", in.keyID)
	}
	if in.model != "" {
		attrs = append(attrs, "model", in.model, "provider", in.provider, "stream", in.stream)
	}
	if in.ttft > 0 {
		attrs = append(attrs, "ttft_ms", in.ttft.Milliseconds())
	}
	if in.usage != nil {
		attrs = append(attrs, "prompt_tokens", in.usage.PromptTokens, "completion_tokens", in.usage.CompletionTokens)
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
func (g *Gateway) authenticate(r *http.Request) (identity, bool) {
	h := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || token == "" {
		return identity{}, false
	}
	id, ok := g.keys[sha256.Sum256([]byte(strings.TrimSpace(token)))]
	return id, ok
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	in := infoOf(r)
	id, ok := g.authenticate(r)
	if !ok {
		in.outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required: send it as 'Authorization: Bearer <key>'")
		return
	}
	in.team, in.keyID = id.team, id.keyID

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.cfg.MaxBodyBytes))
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

	rt, ok := g.routes[req.Model]
	if t := g.teams[id.team]; !ok || (len(t.allowed) > 0 && !t.allowed[req.Model]) {
		// The same answer for a model that does not exist and one this team may not use, so the list of models
		// cannot be probed through another team's key.
		in.outcome = "model_not_found"
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("the model %q does not exist or is not available to this key", req.Model))
		return
	}
	in.provider = rt.providerName
	w.Header().Set("X-Gateway-Provider", rt.providerName)

	if req.Stream {
		g.relayStream(w, r, in, req, rt)
		return
	}
	resp, err := rt.provider.Chat(r.Context(), req, rt.model)
	if err != nil {
		g.upstreamFailed(w, r, in, err)
		return
	}
	in.usage = resp.Usage
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp.Body)
}

// relayStream forwards a streamed answer. It reads the first chunk before it commits to a 200, so that a provider
// that fails at the start produces a real error status, and so that a later milestone can try another provider while
// nothing has been sent yet. After the first byte reaches the client, a failure can only be reported inside the stream.
func (g *Gateway) relayStream(w http.ResponseWriter, r *http.Request, in *info, req *chat.Request, rt route) {
	start := time.Now()
	st, err := rt.provider.Stream(r.Context(), req, rt.model)
	if err != nil {
		g.upstreamFailed(w, r, in, err)
		return
	}
	defer func() { _ = st.Close() }()

	chunk, err := st.Recv()
	if errors.Is(err, io.EOF) {
		err = &chat.UpstreamError{Provider: rt.providerName, Err: errors.New("the stream ended without a single chunk")}
	}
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
	if errors.As(err, &ue) && ue.RetryAfter > 0 && status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", strconv.Itoa(int((ue.RetryAfter+time.Second-1)/time.Second)))
	}
	writeError(w, status, code, msg)
}

// classify decides what the client is told about an upstream failure. The upstream's own words are passed on when they
// help the client, but its status is not, because most upstream failures are the gateway's problem, not the client's.
func classify(err error) (status int, code, msg string) {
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
	id, ok := g.authenticate(r)
	if !ok {
		in.outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required: send it as 'Authorization: Bearer <key>'")
		return
	}
	in.team, in.keyID = id.team, id.keyID
	t := g.teams[id.team]
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	for alias, rt := range g.routes {
		if len(t.allowed) == 0 || t.allowed[alias] {
			data = append(data, model{ID: alias, Object: "model", OwnedBy: rt.providerName})
		}
	}
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func errorBody(code, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": errorType(code), "code": code}}
}

func errorType(code string) string {
	switch code {
	case "invalid_api_key":
		return "authentication_error"
	case "invalid_request_error", "request_too_large", "model_not_found":
		return "invalid_request_error"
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

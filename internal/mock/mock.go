// Package mock is a stand-in for an LLM provider that speaks the OpenAI chat-completions protocol. It exists so that
// everything in this repository, the tests, the demo and CI included, runs with no account and no key. It also does
// what a real provider cannot be asked to do: fail on command, in the exact ways a gateway has to survive.
package mock

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Faults is the failure behaviour of the mock. The zero value is a healthy provider. It can be replaced while the
// mock runs, with PUT /__mock/faults, which is how the demo takes a provider down.
type Faults struct {
	// ErrorRate is the share of requests, between 0 and 1, that fail with ErrorStatus. 1 is a provider that is down.
	ErrorRate float64 `json:"error_rate"`
	// ErrorStatus is the status of a failed request. The default is 500.
	ErrorStatus int `json:"error_status"`
	// RetryAfterSeconds is sent as Retry-After with a failed request when it is above zero.
	RetryAfterSeconds int `json:"retry_after_seconds"`
	// LatencyMs and JitterMs delay every request before the first byte of the answer.
	LatencyMs int `json:"latency_ms"`
	JitterMs  int `json:"jitter_ms"`
	// Hang makes the mock accept a request and never answer it.
	Hang bool `json:"hang"`
	// ChunkDelayMs is the pause between two chunks of a streamed answer.
	ChunkDelayMs int `json:"chunk_delay_ms"`
	// CutStreamAfter closes the connection abruptly after that many content chunks. Zero turns it off.
	CutStreamAfter int `json:"cut_stream_after"`
}

// Options configures a Mock.
type Options struct {
	// Name appears in every reply, so a test or a demo can tell which provider answered.
	Name string
	// APIKey, when set, is required as a bearer token. The gateway's own credential for this provider.
	APIKey string
	// Seed makes the error draws repeatable.
	Seed uint64
	// Faults is the initial failure behaviour.
	Faults Faults
}

// Mock is an http.Handler.
type Mock struct {
	name   string
	apiKey string
	mux    *http.ServeMux

	mu     sync.Mutex
	faults Faults
	rng    *rand.Rand

	requests atomic.Int64
	failed   atomic.Int64
	served   atomic.Int64
	seq      atomic.Int64
}

// New builds a mock provider.
func New(o Options) *Mock {
	if o.Name == "" {
		o.Name = "mock"
	}
	m := &Mock{
		name:   o.Name,
		apiKey: o.APIKey,
		faults: o.Faults,
		rng:    rand.New(rand.NewPCG(o.Seed, o.Seed^0x9e3779b97f4a7c15)), // #nosec G404 -- fault injection, not security
	}
	m.mux = http.NewServeMux()
	m.mux.HandleFunc("POST /v1/chat/completions", m.chat)
	m.mux.HandleFunc("POST /v1/messages", m.messages)
	m.mux.HandleFunc("GET /__mock/faults", m.getFaults)
	m.mux.HandleFunc("PUT /__mock/faults", m.putFaults)
	m.mux.HandleFunc("GET /__mock/stats", m.stats)
	return m
}

func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// SetFaults replaces the failure behaviour.
func (m *Mock) SetFaults(f Faults) {
	m.mu.Lock()
	m.faults = f
	m.mu.Unlock()
}

// Stats counts what the mock has seen.
type Stats struct {
	Requests int64 `json:"requests"` // every chat request that arrived
	Failed   int64 `json:"failed"`   // answered with an injected error
	Served   int64 `json:"served"`   // answered with a reply, complete or cut short
}

func (m *Mock) Stats() Stats {
	return Stats{Requests: m.requests.Load(), Failed: m.failed.Load(), Served: m.served.Load()}
}

func (m *Mock) getFaults(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	f := m.faults
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, f)
}

func (m *Mock) putFaults(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	var f Faults
	if err := dec.Decode(&f); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error(), "invalid_request_error"))
		return
	}
	if f.ErrorRate < 0 || f.ErrorRate > 1 {
		writeJSON(w, http.StatusBadRequest, errorBody("error_rate must be between 0 and 1", "invalid_request_error"))
		return
	}
	m.SetFaults(f)
	writeJSON(w, http.StatusOK, f)
}

func (m *Mock) stats(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, m.Stats()) }

// gate applies the faults that strike before any answer is written: a hang, latency, and an injected error, which is
// written by writeErr so that each protocol reports it in its own shape. It returns the faults in force for the rest
// of the request, and false when the request has already been dealt with.
func (m *Mock) gate(w http.ResponseWriter, r *http.Request, writeErr func(status int, msg string)) (Faults, bool) {
	m.mu.Lock()
	f := m.faults
	fail := f.ErrorRate > 0 && m.rng.Float64() < f.ErrorRate
	jitter := 0
	if f.JitterMs > 0 {
		jitter = m.rng.IntN(f.JitterMs + 1)
	}
	m.mu.Unlock()

	if f.Hang {
		<-r.Context().Done()
		return f, false
	}
	if d := time.Duration(f.LatencyMs+jitter) * time.Millisecond; d > 0 {
		if !sleep(r, d) {
			return f, false
		}
	}
	if fail {
		m.failed.Add(1)
		status := f.ErrorStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if f.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(f.RetryAfterSeconds))
		}
		writeErr(status, fmt.Sprintf("injected failure from %s", m.name))
		return f, false
	}
	return f, true
}

type message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type request struct {
	Model     string    `json:"model"`
	Messages  []message `json:"messages"`
	Stream    bool      `json:"stream"`
	MaxTokens int       `json:"max_tokens"`
	Tools     []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	ToolChoice    json.RawMessage `json:"tool_choice"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func (m *Mock) chat(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	if m.apiKey != "" && r.Header.Get("Authorization") != "Bearer "+m.apiKey {
		writeJSON(w, http.StatusUnauthorized, errorBody("incorrect API key provided", "invalid_request_error"))
		return
	}
	var req request
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid JSON: "+err.Error(), "invalid_request_error"))
		return
	}
	if req.Model == "" || len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, errorBody("model and messages are required", "invalid_request_error"))
		return
	}

	if err := req.validateTools(); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error(), "invalid_request_error"))
		return
	}

	f, proceed := m.gate(w, r, func(status int, msg string) {
		writeJSON(w, status, errorBody(msg, "server_error"))
	})
	if !proceed {
		return
	}

	if tool, ok := req.toolToCall(); ok {
		m.callTool(w, r, f, req, tool)
		return
	}
	words, finish := m.reply(req)
	usage := usageOf(req, len(words))
	id := fmt.Sprintf("chatcmpl-%s-%d", m.name, m.seq.Add(1))
	created := time.Now().Unix()
	m.served.Add(1)

	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": req.Model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": join(words)},
				"finish_reason": finish,
			}},
			"usage": usage,
		})
		return
	}
	m.stream(w, r, f, req, id, created, words, finish, usage)
}

func (m *Mock) stream(w http.ResponseWriter, r *http.Request, f Faults, req request, id string, created int64, words []string, finish string, usage map[string]int) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	chunk := func(delta map[string]any, finishReason any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}},
		}
	}
	send := func(v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	if !send(chunk(map[string]any{"role": "assistant", "content": ""}, nil)) {
		return
	}
	for i, word := range words {
		if f.CutStreamAfter > 0 && i >= f.CutStreamAfter {
			panic(http.ErrAbortHandler) // closes the connection without a clean end, as a crashed upstream would
		}
		if f.ChunkDelayMs > 0 && !sleep(r, time.Duration(f.ChunkDelayMs)*time.Millisecond) {
			return
		}
		text := word
		if i > 0 {
			text = " " + word
		}
		if !send(chunk(map[string]any{"content": text}, nil)) {
			return
		}
	}
	if f.CutStreamAfter > 0 && len(words) >= f.CutStreamAfter {
		panic(http.ErrAbortHandler)
	}
	if !send(chunk(map[string]any{}, finish)) {
		return
	}
	if req.StreamOptions.IncludeUsage {
		last := chunk(nil, nil)
		last["choices"] = []any{}
		last["usage"] = usage
		if !send(last) {
			return
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

// reply builds a short answer that names the provider and quotes the question, and so is different for every prompt.
func (m *Mock) reply(req request) ([]string, string) {
	said := fmt.Sprintf("Mock answer from %s to your question: %s", m.name, lastUserText(req))
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		said = fmt.Sprintf("Mock answer from %s after the tool returned: %s", m.name, textOf(req.Messages[n-1].Content))
	}
	return m.limitWords(req, said)
}

// limitWords cuts an answer to the longest the mock gives, and to max_tokens, and says which of the two it was.
func (m *Mock) limitWords(req request, said string) ([]string, string) {
	words := strings.Fields(said)
	const maxWords = 24
	if len(words) > maxWords {
		words = words[:maxWords]
	}
	finish := "stop"
	if req.MaxTokens > 0 && req.MaxTokens < len(words) {
		words = words[:req.MaxTokens]
		finish = "length"
	}
	return words, finish
}

// usageOf counts words as tokens, which is crude and deterministic: enough to test accounting against.
func usageOf(req request, completion int) map[string]int {
	prompt := 0
	for _, msg := range req.Messages {
		prompt += len(strings.Fields(textOf(msg.Content)))
	}
	return map[string]int{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
}

func lastUserText(req request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			return textOf(req.Messages[i].Content)
		}
	}
	return ""
}

// textOf reads message content in both of its shapes: a string, or a list of typed parts.
func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, p := range parts {
			if p.Type == "text" {
				out = append(out, p.Text)
			}
		}
		return strings.Join(out, " ")
	}
	return ""
}

func join(words []string) string { return strings.Join(words, " ") }

func sleep(r *http.Request, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func errorBody(msg, typ string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": typ}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

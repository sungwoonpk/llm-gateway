package mock

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postMessages(t *testing.T, url, body string, headers ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

const askMessages = `{"model":"claude-x","max_tokens":50,"messages":[{"role":"user","content":"what is a gateway"}]`

func TestMessagesPlain(t *testing.T) {
	m := New(Options{Name: "beta"})
	srv := httptest.NewServer(m)
	defer srv.Close()
	resp := postMessages(t, srv.URL, askMessages+`}`)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var got struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Role    string `json:"role"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      map[string]int `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Type != "message" || got.Role != "assistant" || got.Model != "claude-x" || got.StopReason != "end_turn" || !strings.HasPrefix(got.ID, "msg_") {
		t.Fatalf("%+v", got)
	}
	if len(got.Content) != 1 || got.Content[0].Type != "text" || !strings.Contains(got.Content[0].Text, "beta") || !strings.Contains(got.Content[0].Text, "what is a gateway") {
		t.Fatalf("%+v", got.Content)
	}
	if got.Usage["input_tokens"] != 4 || got.Usage["output_tokens"] == 0 {
		t.Fatalf("usage %v", got.Usage)
	}
	if s := m.Stats(); s.Requests != 1 || s.Served != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestMessagesMaxTokensCutsTheReply(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, `{"model":"m","max_tokens":3,"messages":[{"role":"user","content":"hello there friend"}]}`)
	var got struct {
		StopReason string         `json:"stop_reason"`
		Usage      map[string]int `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.StopReason != "max_tokens" || got.Usage["output_tokens"] != 3 {
		t.Fatalf("%+v", got)
	}
}

func TestMessagesIsStrictLikeTheRealAPI(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	user := `"messages":[{"role":"user","content":"hi"}]`
	cases := map[string]string{
		"no max_tokens":      `{"model":"m",` + user + `}`,
		"zero max_tokens":    `{"model":"m","max_tokens":0,` + user + `}`,
		"no model":           `{"max_tokens":5,` + user + `}`,
		"no messages":        `{"model":"m","max_tokens":5,"messages":[]}`,
		"unknown field":      `{"model":"m","max_tokens":5,"presence_penalty":0.1,` + user + `}`,
		"temperature too hi": `{"model":"m","max_tokens":5,"temperature":1.5,` + user + `}`,
		"system as a role":   `{"model":"m","max_tokens":5,"messages":[{"role":"system","content":"x"},{"role":"user","content":"hi"}]}`,
		"empty text":         `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":""}]}`,
		"empty text block":   `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":""}]}]}`,
		"not json":           `nope`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp := postMessages(t, srv.URL, body)
			if resp.StatusCode != 400 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			var e struct {
				Type  string `json:"type"`
				Error struct{ Type, Message string }
			}
			if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e.Type != "error" || e.Error.Type != "invalid_request_error" || e.Error.Message == "" {
				t.Fatalf("%+v %v", e, err)
			}
		})
	}
	ok := map[string]string{
		"system string": `{"model":"m","max_tokens":5,"system":"be brief",` + user + `}`,
		"system blocks": `{"model":"m","max_tokens":5,"system":[{"type":"text","text":"be brief"}],` + user + `}`,
		"all options":   `{"model":"m","max_tokens":5,"temperature":1,"top_p":0.9,"top_k":5,"stop_sequences":["x"],"metadata":{"user_id":"u"},` + user + `}`,
	}
	for name, body := range ok {
		t.Run(name, func(t *testing.T) {
			if resp := postMessages(t, srv.URL, body); resp.StatusCode != 200 {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, b)
			}
		})
	}
}

func TestMessagesHeaders(t *testing.T) {
	srv := httptest.NewServer(New(Options{APIKey: "secret"}))
	defer srv.Close()
	if resp := postMessages(t, srv.URL, askMessages+`}`); resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	if resp := postMessages(t, srv.URL, askMessages+`}`, "x-api-key", "wrong"); resp.StatusCode != 401 {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
	// The OpenAI-style header is not how this API is authenticated.
	if resp := postMessages(t, srv.URL, askMessages+`}`, "Authorization", "Bearer secret"); resp.StatusCode != 401 {
		t.Fatalf("bearer: %d", resp.StatusCode)
	}
	if resp := postMessages(t, srv.URL, askMessages+`}`, "x-api-key", "secret", "anthropic-version", ""); resp.StatusCode != 400 {
		t.Fatalf("no version: %d", resp.StatusCode)
	}
	if resp := postMessages(t, srv.URL, askMessages+`}`, "x-api-key", "secret"); resp.StatusCode != 200 {
		t.Fatalf("right key: %d", resp.StatusCode)
	}
}

func TestMessagesStreamedEvents(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, askMessages+`,"stream":true}`)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	var names []string
	var text strings.Builder
	sc := bufio.NewScanner(resp.Body)
	var current string
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			current = v
			names = append(names, v)
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			var ev struct {
				Type  string `json:"type"`
				Delta struct {
					Text       string `json:"text"`
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(v), &ev); err != nil || ev.Type != current {
				t.Fatalf("event %q carries %q (%v)", current, v, err)
			}
			text.WriteString(ev.Delta.Text)
		}
	}
	if names[0] != "message_start" || names[1] != "content_block_start" || names[2] != "ping" {
		t.Fatalf("start of the stream: %v", names[:3])
	}
	tail := names[len(names)-3:]
	if strings.Join(tail, ",") != "content_block_stop,message_delta,message_stop" {
		t.Fatalf("end of the stream: %v", tail)
	}
	if !strings.HasPrefix(text.String(), "Mock answer from beta") {
		t.Fatalf("text %q", text.String())
	}
}

func TestMessagesFaults(t *testing.T) {
	m := New(Options{Faults: Faults{ErrorRate: 1, ErrorStatus: 529}})
	srv := httptest.NewServer(m)
	defer srv.Close()
	resp := postMessages(t, srv.URL, askMessages+`}`)
	var e struct {
		Type  string `json:"type"`
		Error struct{ Type, Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || resp.StatusCode != 529 || e.Error.Type != "overloaded_error" || !strings.Contains(e.Error.Message, "injected") {
		t.Fatalf("%d %+v %v", resp.StatusCode, e, err)
	}
	if m.Stats().Failed != 1 {
		t.Fatalf("%+v", m.Stats())
	}
}

func TestMessagesCutStream(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{CutStreamAfter: 2}}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, askMessages+`,"stream":true}`)
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatal("the body should end with a read error")
	}
	if strings.Contains(string(body), "message_stop") {
		t.Fatal("a cut stream must not reach message_stop")
	}
	if n := strings.Count(string(body), "event: content_block_delta"); n != 2 {
		t.Fatalf("%d deltas before the cut", n)
	}
}

package mock

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, url, body string, headers ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

const ask = `{"model":"m","messages":[{"role":"user","content":"what is a gateway"}]`

func TestHealthyNonStreamed(t *testing.T) {
	m := New(Options{Name: "alpha"})
	srv := httptest.NewServer(m)
	defer srv.Close()

	resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var got struct {
		Model   string `json:"model"`
		Choices []struct {
			Message      struct{ Content string } `json:"message"`
			FinishReason string                   `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	text := got.Choices[0].Message.Content
	if got.Model != "m" || !strings.Contains(text, "alpha") || !strings.Contains(text, "what is a gateway") {
		t.Fatalf("unexpected reply: %+v", got)
	}
	if got.Usage["prompt_tokens"] != 4 || got.Usage["completion_tokens"] == 0 ||
		got.Usage["total_tokens"] != got.Usage["prompt_tokens"]+got.Usage["completion_tokens"] {
		t.Fatalf("usage = %v", got.Usage)
	}
	if s := m.Stats(); s.Requests != 1 || s.Served != 1 || s.Failed != 0 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestMaxTokensCutsTheReply(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`,"max_tokens":3}`)
	var got struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Choices[0].FinishReason != "length" || got.Usage["completion_tokens"] != 3 {
		t.Fatalf("%+v", got)
	}
}

func TestContentPartsAreRead(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"parts work"},{"type":"image_url","image_url":{}}]}]}`)
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "parts work") {
		t.Fatalf("%s", b)
	}
}

// events reads a server-sent-event body and returns the data of each event.
func events(t *testing.T, r io.Reader) []string {
	t.Helper()
	var out []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestStreamed(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`,"stream":true,"stream_options":{"include_usage":true}}`)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	ev := events(t, resp.Body)
	if len(ev) < 5 || ev[len(ev)-1] != "[DONE]" {
		t.Fatalf("events: %v", ev)
	}
	var text strings.Builder
	var sawFinish, sawUsage bool
	for _, e := range ev[:len(ev)-1] {
		var c struct {
			Choices []struct {
				Delta        struct{ Content string } `json:"delta"`
				FinishReason *string                  `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]int `json:"usage"`
		}
		if err := json.Unmarshal([]byte(e), &c); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		if len(c.Choices) == 0 {
			sawUsage = c.Usage["total_tokens"] > 0
			continue
		}
		text.WriteString(c.Choices[0].Delta.Content)
		if c.Choices[0].FinishReason != nil {
			sawFinish = true
		}
	}
	if !strings.HasPrefix(text.String(), "Mock answer from alpha") || !sawFinish || !sawUsage {
		t.Fatalf("text=%q finish=%v usage=%v", text.String(), sawFinish, sawUsage)
	}
}

func TestStreamedWithoutUsageHasNoUsageChunk(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`,"stream":true}`)
	for _, e := range events(t, resp.Body) {
		if strings.Contains(e, `"usage"`) {
			t.Fatalf("unexpected usage chunk: %s", e)
		}
	}
}

func TestInjectedErrors(t *testing.T) {
	m := New(Options{Faults: Faults{ErrorRate: 1, ErrorStatus: 429, RetryAfterSeconds: 7}})
	srv := httptest.NewServer(m)
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if s := m.Stats(); s.Failed != 1 || s.Served != 0 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestDefaultErrorStatusIs500(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{ErrorRate: 1}}))
	defer srv.Close()
	if resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`); resp.StatusCode != 500 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestErrorRateIsRepeatableAndRoughlyRight(t *testing.T) {
	count := func(seed uint64) int {
		m := New(Options{Seed: seed, Faults: Faults{ErrorRate: 0.3}})
		srv := httptest.NewServer(m)
		defer srv.Close()
		n := 0
		for i := 0; i < 400; i++ {
			if post(t, srv.URL+"/v1/chat/completions", ask+`}`).StatusCode != 200 {
				n++
			}
		}
		return n
	}
	a, b := count(1), count(1)
	if a != b {
		t.Fatalf("the same seed gave %d then %d failures", a, b)
	}
	if a < 90 || a > 150 {
		t.Fatalf("%d failures out of 400 at a rate of 0.3", a)
	}
}

func TestFaultsCanBeChangedWhileRunning(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	chatURL := srv.URL + "/v1/chat/completions"

	if resp := post(t, chatURL, ask+`}`); resp.StatusCode != 200 {
		t.Fatalf("healthy: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/__mock/faults", strings.NewReader(`{"error_rate":1,"error_status":503}`))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("PUT failed: %v %v", resp, err)
	}
	if resp := post(t, chatURL, ask+`}`); resp.StatusCode != 503 {
		t.Fatalf("down: %d", resp.StatusCode)
	}
	resp, err := http.Get(srv.URL + "/__mock/faults")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var f Faults
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil || f.ErrorRate != 1 || f.ErrorStatus != 503 {
		t.Fatalf("%+v %v", f, err)
	}
}

func TestFaultsEndpointRejectsBadInput(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	for _, body := range []string{`{"error_rate":2}`, `{"error_rate":-1}`, `{"nope":1}`, `x`} {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/__mock/faults", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%s -> %d", body, resp.StatusCode)
		}
	}
}

func TestAPIKeyIsRequiredWhenSet(t *testing.T) {
	srv := httptest.NewServer(New(Options{APIKey: "secret"}))
	defer srv.Close()
	if resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`); resp.StatusCode != 401 {
		t.Fatalf("without a key: %d", resp.StatusCode)
	}
	if resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`, "Authorization", "Bearer wrong"); resp.StatusCode != 401 {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
	if resp := post(t, srv.URL+"/v1/chat/completions", ask+`}`, "Authorization", "Bearer secret"); resp.StatusCode != 200 {
		t.Fatalf("right key: %d", resp.StatusCode)
	}
}

func TestBadRequests(t *testing.T) {
	srv := httptest.NewServer(New(Options{}))
	defer srv.Close()
	for _, body := range []string{`nope`, `{}`, `{"model":"m"}`, `{"model":"m","messages":[]}`} {
		if resp := post(t, srv.URL+"/v1/chat/completions", body); resp.StatusCode != 400 {
			t.Errorf("%s -> %d", body, resp.StatusCode)
		}
	}
}

func TestLatencyDelaysTheAnswer(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{LatencyMs: 80}}))
	defer srv.Close()
	start := time.Now()
	post(t, srv.URL+"/v1/chat/completions", ask+`}`)
	if d := time.Since(start); d < 80*time.Millisecond {
		t.Fatalf("answered after %s", d)
	}
}

func TestHangEndsWhenTheClientGivesUp(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{Hang: true}}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(ask+`}`))
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("expected the client to time out")
	}
}

func TestCutStreamEndsWithoutDone(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{CutStreamAfter: 3}}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`,"stream":true}`)
	var got []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			got = append(got, v)
		}
	}
	if sc.Err() == nil {
		t.Fatal("the body should end with a read error, not cleanly")
	}
	for _, e := range got {
		if e == "[DONE]" {
			t.Fatal("a cut stream must not end with [DONE]")
		}
	}
	if len(got) != 4 { // the role chunk and three content chunks
		t.Fatalf("got %d events: %v", len(got), got)
	}
}

func TestChunkDelaySlowsTheStream(t *testing.T) {
	srv := httptest.NewServer(New(Options{Faults: Faults{ChunkDelayMs: 20}}))
	defer srv.Close()
	start := time.Now()
	resp := post(t, srv.URL+"/v1/chat/completions", ask+`,"max_tokens":5,"stream":true}`)
	events(t, resp.Body)
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Fatalf("five chunks took only %s", d)
	}
}

func TestStatsEndpoint(t *testing.T) {
	m := New(Options{})
	srv := httptest.NewServer(m)
	defer srv.Close()
	post(t, srv.URL+"/v1/chat/completions", ask+`}`)
	resp, err := http.Get(srv.URL + "/__mock/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s Stats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil || s.Requests != 1 || s.Served != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}

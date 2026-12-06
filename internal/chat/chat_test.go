package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseRequestAccepts(t *testing.T) {
	r, err := ParseRequest([]byte(`{"model":"smart","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Model != "smart" || !r.Stream || !r.WantsUsage {
		t.Fatalf("unexpected parse: %+v", r)
	}
}

func TestParseRequestRejects(t *testing.T) {
	cases := map[string]string{
		"not json":          `nope`,
		"array":             `[]`,
		"null":              `null`,
		"no model":          `{"messages":[{"role":"user"}]}`,
		"model not string":  `{"model":3,"messages":[{}]}`,
		"empty model":       `{"model":"","messages":[{}]}`,
		"no messages":       `{"model":"m"}`,
		"empty messages":    `{"model":"m","messages":[]}`,
		"messages not list": `{"model":"m","messages":"hi"}`,
		"stream not bool":   `{"model":"m","messages":[{}],"stream":"yes"}`,
		"options not obj":   `{"model":"m","messages":[{}],"stream_options":3}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseRequest([]byte(body)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestBodyKeepsUnknownFieldsAndSwapsModel(t *testing.T) {
	r, err := ParseRequest([]byte(`{"model":"smart","messages":[{"role":"user","content":"hi"}],"temperature":0.2,"vendor_extension":{"a":[1,2]}}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := r.Body("gpt-real")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["model"]) != `"gpt-real"` {
		t.Fatalf("model = %s", got["model"])
	}
	if string(got["temperature"]) != `0.2` || string(got["vendor_extension"]) != `{"a":[1,2]}` {
		t.Fatalf("unknown fields were not kept: %s", body)
	}
	if _, ok := got["stream_options"]; ok {
		t.Fatal("stream_options must not be added to a non-streamed request")
	}
}

func TestBodyForcesUsageOnStreams(t *testing.T) {
	r, err := ParseRequest([]byte(`{"model":"m","messages":[{}],"stream":true,"stream_options":{"include_usage":false,"other":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.WantsUsage {
		t.Fatal("client did not ask for usage")
	}
	body, err := r.Body("up")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		StreamOptions map[string]json.RawMessage `json:"stream_options"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.StreamOptions["include_usage"]) != "true" || string(got.StreamOptions["other"]) != "1" {
		t.Fatalf("stream_options = %v", got.StreamOptions)
	}
}

func TestBodyDoesNotMutateTheRequest(t *testing.T) {
	r, err := ParseRequest([]byte(`{"model":"smart","messages":[{}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Body("a"); err != nil {
		t.Fatal(err)
	}
	b, err := r.Body("b")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"model":"b"`) || r.Model != "smart" {
		t.Fatalf("request changed: %s / %s", b, r.Model)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestIsTimeout(t *testing.T) {
	yes := []error{
		context.DeadlineExceeded,
		fmt.Errorf("wrapped: %w", ErrStreamIdle),
		&UpstreamError{Err: timeoutErr{}},
	}
	for _, err := range yes {
		if !IsTimeout(err) {
			t.Errorf("%v should be a timeout", err)
		}
	}
	for _, err := range []error{errors.New("boom"), context.Canceled, nil} {
		if IsTimeout(err) {
			t.Errorf("%v should not be a timeout", err)
		}
	}
}

func TestMessage(t *testing.T) {
	if got := Message([]byte(`{"error":{"message":"bad model"}}`)); got != "bad model" {
		t.Fatalf("got %q", got)
	}
	if got := Message([]byte("  plain text ")); got != "plain text" {
		t.Fatalf("got %q", got)
	}
	if got := Message(nil); got != "(empty body)" {
		t.Fatalf("got %q", got)
	}
	if got := Message([]byte(strings.Repeat("x", 500))); len(got) != 200 {
		t.Fatalf("got %d bytes", len(got))
	}
}

func TestUpstreamErrorText(t *testing.T) {
	if got := (&UpstreamError{Provider: "p", Status: 429, Body: []byte(`{"error":{"message":"slow down"}}`)}).Error(); got != "provider p answered 429: slow down" {
		t.Fatal(got)
	}
	if got := (&UpstreamError{Provider: "p", Err: errors.New("refused")}).Error(); got != "provider p: refused" {
		t.Fatal(got)
	}
	if got := (&UpstreamError{Provider: "p"}).Error(); got != "provider p failed" {
		t.Fatal(got)
	}
}

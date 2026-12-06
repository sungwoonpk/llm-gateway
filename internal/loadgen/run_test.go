package loadgen

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func okJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"choices":[{"message":{"content":"hi"}}]}`)
}

func TestTheScheduleIsKeptWhateverTheServerDoes(t *testing.T) {
	var n atomic.Int64
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		time.Sleep(300 * time.Millisecond) // slower than the whole run
		okJSON(w)
	})
	begin := time.Now()
	res, err := Run(context.Background(), Config{URL: srv.URL, Model: "m", Rate: 50, Duration: 400 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	// A closed loop with one worker would have sent two requests. The open loop sends all twenty on time.
	if len(res.Samples) != 20 || n.Load() != 20 {
		t.Fatalf("scheduled %d, server saw %d, want 20", len(res.Samples), n.Load())
	}
	if took := time.Since(begin); took > 1500*time.Millisecond {
		t.Fatalf("took %v: requests were waiting for one another", took)
	}
	for i, s := range res.Samples {
		if want := time.Duration(i) * 20 * time.Millisecond; s.At != want {
			t.Fatalf("request %d scheduled at %v, want %v", i, s.At, want)
		}
		if !s.OK() || s.Latency < 300*time.Millisecond {
			t.Fatalf("%+v", s)
		}
	}
}

func TestLatencyRunsFromTheScheduledMomentNotFromTheSend(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { okJSON(w) })
	cfg := Config{URL: srv.URL, Model: "m", Client: srv.Client()}
	// The request was due a second ago, as if the generator had been stalled. The answer is instant, but the user
	// who should have been served a second ago waited a second.
	start := time.Now().Add(-time.Second)
	s := one(context.Background(), cfg, start, 0, 0)
	if !s.OK() || s.Latency < time.Second {
		t.Fatalf("latency %v, want at least a second", s.Latency)
	}
	if s.TTFB < time.Second {
		t.Fatalf("time to first byte %v is measured from the same moment", s.TTFB)
	}
}

func TestWhatTheGatewaySaysAboutTheAnswerIsKept(t *testing.T) {
	var auth, body atomic.Value
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		b := make([]byte, 400)
		n, _ := r.Body.Read(b)
		body.Store(string(b[:n]))
		w.Header().Set("X-Gateway-Provider", "mock-anthropic")
		w.Header().Set("X-Gateway-Attempts", "3")
		okJSON(w)
	})
	res, err := Run(context.Background(), Config{URL: srv.URL, Key: "k1", Model: "smart", MaxTokens: 20, Rate: 10, Duration: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s := res.Samples[0]
	if s.Provider != "mock-anthropic" || s.Attempts != 3 || s.Status != 200 {
		t.Fatalf("%+v", s)
	}
	if auth.Load() != "Bearer k1" || !strings.Contains(body.Load().(string), `"model":"smart"`) || !strings.Contains(body.Load().(string), `"max_tokens":20`) {
		t.Fatalf("%v %v", auth.Load(), body.Load())
	}
}

func TestErrorStatusesAndDeadServersAreFailures(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) })
	res, _ := Run(context.Background(), Config{URL: srv.URL, Model: "m", Rate: 20, Duration: 200 * time.Millisecond})
	if s := Summarize(res.Samples); s.OK != 0 || s.ByStatus["503"] != 4 {
		t.Fatalf("%+v", s)
	}
	srv.Close()
	res, _ = Run(context.Background(), Config{URL: srv.URL, Model: "m", Rate: 20, Duration: 200 * time.Millisecond})
	s := Summarize(res.Samples)
	if s.OK != 0 || s.ByStatus["error"] != 4 || res.Samples[0].Err == "" || strings.Contains(res.Samples[0].Err, srv.URL) {
		t.Fatalf("%+v %q", s, res.Samples[0].Err)
	}
}

func sse(w http.ResponseWriter, chunks int, done bool, pause time.Duration) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	for range chunks {
		time.Sleep(pause)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		f.Flush()
	}
	if done {
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

func TestAStreamCountsOnlyWhenItEndsWithDone(t *testing.T) {
	complete := serve(t, func(w http.ResponseWriter, r *http.Request) { sse(w, 3, true, 30*time.Millisecond) })
	res, _ := Run(context.Background(), Config{URL: complete.URL, Model: "m", Stream: true, Rate: 10, Duration: 100 * time.Millisecond})
	s := res.Samples[0]
	if !s.OK() || s.TTFB < 25*time.Millisecond || s.Latency < s.TTFB+60*time.Millisecond {
		t.Fatalf("%+v", s)
	}

	cut := serve(t, func(w http.ResponseWriter, r *http.Request) { sse(w, 3, false, 0) })
	res, _ = Run(context.Background(), Config{URL: cut.URL, Model: "m", Stream: true, Rate: 10, Duration: 100 * time.Millisecond})
	if s := res.Samples[0]; s.OK() || s.Status != 200 || !strings.Contains(s.Err, "[DONE]") {
		t.Fatalf("a cut stream must not count as answered: %+v", s)
	}
}

func TestEventsFireOnTimeAndAreMarked(t *testing.T) {
	var firedAt atomic.Int64
	var begin time.Time
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { okJSON(w) })
	cfg := Config{URL: srv.URL, Model: "m", Rate: 20, Duration: 400 * time.Millisecond, Events: []Event{
		{At: 200 * time.Millisecond, Label: "kill", Do: func(context.Context) error {
			firedAt.Store(int64(time.Since(begin)))
			return nil
		}},
		{At: 300 * time.Millisecond, Label: "broken", Do: func(context.Context) error { return errors.New("boom") }},
	}}
	begin = time.Now()
	res, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if at := time.Duration(firedAt.Load()); at < 190*time.Millisecond || at > 320*time.Millisecond {
		t.Fatalf("the event fired at %v, want about 200ms", at)
	}
	if len(res.Markers) != 2 || res.Markers[0] != (Marker{200 * time.Millisecond, "kill"}) {
		t.Fatalf("%+v", res.Markers)
	}
	if len(res.EventErrors) != 1 || res.EventErrors[0] != "broken: boom" {
		t.Fatalf("%v", res.EventErrors)
	}
}

func TestARequestTheGeneratorCannotHoldIsReportedNotHidden(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		okJSON(w)
	})
	res, _ := Run(context.Background(), Config{URL: srv.URL, Model: "m", Rate: 50, Duration: 200 * time.Millisecond, MaxInFlight: 2})
	s := Summarize(res.Samples)
	if len(res.Samples) != 10 || res.Saturated != 8 || s.OK != 2 {
		t.Fatalf("%d samples, %d saturated, %d ok", len(res.Samples), res.Saturated, s.OK)
	}
	if !strings.Contains(res.Samples[5].Err, "too many") {
		t.Fatalf("%+v", res.Samples[5])
	}
}

func TestCancellingEndsTheRunWithWhatWasSent(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { okJSON(w) })
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	begin := time.Now()
	res, err := Run(ctx, Config{URL: srv.URL, Model: "m", Rate: 20, Duration: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) > 2*time.Second || len(res.Samples) < 3 || len(res.Samples) > 8 {
		t.Fatalf("%d samples after %v", len(res.Samples), time.Since(begin))
	}
}

func TestBadConfigurationIsRefused(t *testing.T) {
	ok := Config{URL: "http://x", Model: "m", Rate: 1, Duration: time.Second}
	for name, mut := range map[string]func(*Config){
		"no url":      func(c *Config) { c.URL = "" },
		"no model":    func(c *Config) { c.Model = "" },
		"zero rate":   func(c *Config) { c.Rate = 0 },
		"nan rate":    func(c *Config) { c.Rate = math.NaN() },
		"no duration": func(c *Config) { c.Duration = 0 },
		"late event": func(c *Config) {
			c.Events = []Event{{At: time.Minute, Label: "x", Do: func(context.Context) error { return nil }}}
		},
		"empty event": func(c *Config) { c.Events = []Event{{At: 0, Label: "x"}} },
	} {
		c := ok
		mut(&c)
		if _, err := Run(context.Background(), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

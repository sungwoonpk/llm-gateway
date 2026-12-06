package loadgen

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event is something done to the system during the run, at a fixed time after the start.
type Event struct {
	At    time.Duration
	Label string
	Do    func(ctx context.Context) error
}

// Config describes one run.
type Config struct {
	// URL is the chat completions endpoint. Key is sent as a bearer token when it is not empty.
	URL, Key, Model string
	// Rate is requests per second, Duration how long to keep scheduling them.
	Rate     float64
	Duration time.Duration
	// Stream asks for server-sent events. A stream only counts as answered when it ends with [DONE].
	Stream bool
	// MaxTokens is sent as max_tokens when above zero.
	MaxTokens int
	// MaxInFlight bounds the requests waiting for an answer at once. A request scheduled while the bound is reached is
	// not sent and is recorded as a failure (and counted in Result.Saturated), because a generator that quietly sent
	// fewer would be flattering the system. The default is 4096.
	MaxInFlight int
	// Client sends the requests. The default allows as many idle connections as MaxInFlight.
	Client *http.Client
	Events []Event
}

// Result is everything a run saw.
type Result struct {
	Samples []Sample
	Markers []Marker
	// EventErrors has one line for every Event whose Do returned an error.
	EventErrors []string
	// Span is how long the run was scheduled for. Saturated counts the requests the generator could not send.
	Span      time.Duration
	Saturated int
}

func (c *Config) validate() error {
	switch {
	case c.URL == "":
		return errors.New("loadgen: no URL")
	case c.Model == "":
		return errors.New("loadgen: no model")
	case !(c.Rate > 0):
		return errors.New("loadgen: the rate must be above zero")
	case c.Duration <= 0:
		return errors.New("loadgen: the duration must be above zero")
	}
	for _, e := range c.Events {
		if e.At < 0 || e.At > c.Duration || e.Do == nil {
			return fmt.Errorf("loadgen: event %q is not inside the run or has nothing to do", e.Label)
		}
	}
	return nil
}

// Run sends the load and returns what happened. It returns early, with the samples of the requests scheduled so far,
// when ctx is cancelled.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 4096
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Transport: &http.Transport{
			MaxIdleConns: cfg.MaxInFlight, MaxIdleConnsPerHost: cfg.MaxInFlight, IdleConnTimeout: 30 * time.Second,
		}, Timeout: 60 * time.Second}
	}

	total := int(cfg.Rate * cfg.Duration.Seconds())
	if total < 1 {
		total = 1
	}
	res := &Result{Span: cfg.Duration, Samples: make([]Sample, total)}
	start := time.Now()

	// The events run on their own clock, which is the same clock the requests are scheduled on.
	var evWG sync.WaitGroup
	var evMu sync.Mutex
	for _, e := range cfg.Events {
		res.Markers = append(res.Markers, Marker{At: e.At, Label: e.Label})
		evWG.Add(1)
		go func() {
			defer evWG.Done()
			if !sleepUntil(ctx, start, e.At) {
				return
			}
			if err := e.Do(ctx); err != nil {
				evMu.Lock()
				res.EventErrors = append(res.EventErrors, fmt.Sprintf("%s: %v", e.Label, err))
				evMu.Unlock()
			}
		}()
	}

	sem := make(chan struct{}, cfg.MaxInFlight)
	var wg sync.WaitGroup
	sent := 0
	var saturated int
	for i := 0; i < total; i++ {
		at := time.Duration(float64(i) / cfg.Rate * float64(time.Second))
		if !sleepUntil(ctx, start, at) {
			break
		}
		sent++
		select {
		case sem <- struct{}{}:
		default:
			saturated++
			res.Samples[i] = Sample{At: at, Err: "not sent: too many requests in flight"}
			continue
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			res.Samples[i] = one(ctx, cfg, start, at, i)
		}()
	}
	wg.Wait()
	evWG.Wait()
	res.Samples = res.Samples[:sent]
	res.Saturated = saturated
	return res, nil
}

// sleepUntil waits until offset after start. It returns false when ctx ended first.
func sleepUntil(ctx context.Context, start time.Time, offset time.Duration) bool {
	d := time.Until(start.Add(offset))
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func body(cfg Config, i int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, `{"model":%q,"stream":%t,`, cfg.Model, cfg.Stream)
	if cfg.MaxTokens > 0 {
		fmt.Fprintf(&b, `"max_tokens":%d,`, cfg.MaxTokens)
	}
	fmt.Fprintf(&b, `"messages":[{"role":"user","content":"Load test request number %d"}]}`, i)
	return b.Bytes()
}

// one sends a request and measures it from its scheduled moment.
func one(ctx context.Context, cfg Config, start time.Time, at time.Duration, i int) Sample {
	s := Sample{At: at}
	finish := func(err string) Sample {
		s.Latency = time.Since(start) - at
		s.Err = err
		return s
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body(cfg, i)))
	if err != nil {
		return finish(err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Key != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Key)
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotFirstResponseByte: func() { s.TTFB = time.Since(start) - at },
	}))
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return finish(shorten(err))
	}
	defer func() { _ = resp.Body.Close() }()
	s.Status = resp.StatusCode
	s.Provider = resp.Header.Get("X-Gateway-Provider")
	s.Attempts, _ = strconv.Atoi(resp.Header.Get("X-Gateway-Attempts"))

	if cfg.Stream && resp.StatusCode == http.StatusOK {
		done := false
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == "data: [DONE]" {
				done = true
			}
		}
		switch {
		case sc.Err() != nil:
			return finish(shorten(sc.Err()))
		case !done:
			return finish("stream ended without [DONE]")
		}
		return finish("")
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return finish(shorten(err))
	}
	return finish("")
}

// shorten drops the URL that net/http puts in front of every error, which would make every line of a report alike.
func shorten(err error) string {
	var ue interface{ Unwrap() error }
	msg := err.Error()
	if errors.As(err, &ue) && ue.Unwrap() != nil {
		msg = ue.Unwrap().Error()
	}
	if len(msg) > 80 {
		msg = msg[:80]
	}
	return msg
}

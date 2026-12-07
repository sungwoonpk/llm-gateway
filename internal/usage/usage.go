// Package usage keeps a ledger of what each key has used: how many requests, how they ended, how many tokens and how
// many dollars, by UTC day. It is for answering "who used how much" without searching logs, and it is deliberately
// plain: counts that only ever go up, kept for a fixed number of days.
//
// The numbers are what providers reported and what the configured prices make of them. They are a report for the
// people who run the gateway, not an invoice.
//
// Recording a request costs a map update. A background flush, once a second, writes the totals to a Store, so a slow
// or unreachable Redis never holds a request back, and while it is down the totals simply keep adding up in memory
// until it is back.
package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// Retention is how many days of usage are kept. A month plus a margin, so a month-to-date report always fits.
const Retention = 62

// DayFormat is how a day is written in a report and in the keys of a store.
const DayFormat = "2006-01-02"

// Counts is what a key used in one day, or the sum over several.
type Counts struct {
	// Requests is every authenticated request that reached the chat endpoint, however it ended.
	Requests int64 `json:"requests"`
	// OK is the requests that were answered with a success.
	OK int64 `json:"ok"`
	// Refused is the requests that a limit turned away. Nothing reached a provider.
	Refused int64 `json:"refused"`
	// Failed is the requests that failed on the gateway's side of the line: every provider failed, a stream broke,
	// or the limit store was down. What is left of Requests (bad requests, unknown models, a client that left) is
	// the client's own doing.
	Failed int64 `json:"failed"`
	// PromptTokens and CompletionTokens are what the providers reported. A stream that was cut before its usage
	// arrived counts as a request with no tokens.
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	// CostMicros is the spend in millionths of a dollar, from the price of the target that answered. It is zero for a
	// target without a price.
	CostMicros int64 `json:"-"`
}

// Add returns the sum of two sets of counts.
func (c Counts) Add(o Counts) Counts {
	return Counts{
		Requests: c.Requests + o.Requests, OK: c.OK + o.OK, Refused: c.Refused + o.Refused, Failed: c.Failed + o.Failed,
		PromptTokens: c.PromptTokens + o.PromptTokens, CompletionTokens: c.CompletionTokens + o.CompletionTokens,
		CostMicros: c.CostMicros + o.CostMicros,
	}
}

// IsZero reports whether nothing was counted.
func (c Counts) IsZero() bool { return c == Counts{} }

// MarshalJSON writes the cost in dollars, which is what a person reads, next to the counts.
func (c Counts) MarshalJSON() ([]byte, error) {
	type plain Counts
	return json.Marshal(struct {
		plain
		CostUSD float64 `json:"cost_usd"`
	}{plain(c), float64(c.CostMicros) / 1e6})
}

// Entry is one finished request. Counts says what to add.
type Entry struct {
	Team, Key string
	// Model is the model alias the request resolved to, or empty when it never did (a malformed request, an unknown
	// model). It must be one the configuration defines, never what a client wrote, so that the number of slots is
	// bounded by the configuration and not by a caller.
	Model string
	At    time.Time
	Counts
}

// Slot is what a total is kept for: one key of one team, for one model alias, on one day.
type Slot struct {
	Team, Key string
	Model     string // empty for a request that did not resolve to a model
	Day       string // DayFormat
}

// Row is a total with the slot it belongs to.
type Row struct {
	Slot
	Counts
}

// Store keeps the totals. Add is atomic for one slot. Read returns every slot of the given teams with a day in the
// range, both ends included, and none for a slot with nothing in it.
type Store interface {
	Add(ctx context.Context, s Slot, c Counts) error
	Read(ctx context.Context, teams []string, from, to string) ([]Row, error)
}

// Options configure a Ledger.
type Options struct {
	// FlushEvery is how often the totals reach the store. Zero writes through on every Record, which is right for a
	// store in this process.
	FlushEvery time.Duration
	Now        func() time.Time
	Log        *slog.Logger
}

// Ledger counts requests and keeps the totals in a Store.
type Ledger struct {
	store Store
	every time.Duration
	now   func() time.Time
	log   *slog.Logger

	mu      sync.Mutex
	pending map[Slot]Counts // recorded, not yet in the store
	failing bool            // the last flush failed, which is logged once
	flushMu sync.Mutex      // one flush at a time, so that a total is never written twice
}

// New builds a Ledger over a store.
func New(store Store, o Options) *Ledger {
	l := &Ledger{store: store, every: o.FlushEvery, now: o.Now, log: o.Log, pending: map[Slot]Counts{}}
	if l.now == nil {
		l.now = time.Now
	}
	if l.log == nil {
		l.log = slog.New(slog.DiscardHandler)
	}
	return l
}

// Record adds a finished request to its day's totals.
func (l *Ledger) Record(e Entry) {
	if e.Counts.IsZero() {
		return
	}
	s := Slot{Team: e.Team, Key: e.Key, Model: e.Model, Day: e.At.UTC().Format(DayFormat)}
	l.mu.Lock()
	l.pending[s] = l.pending[s].Add(e.Counts)
	l.mu.Unlock()
	if l.every == 0 {
		_ = l.Flush(context.Background())
	}
}

// Flush writes what has been recorded to the store. A total that could not be written stays where it is and is tried
// again at the next flush, so nothing is lost while the store is away, and the first failure is logged once. It stops
// at the first failure: a store that is down would otherwise be asked once per key.
func (l *Ledger) Flush(ctx context.Context) error {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	batch := l.pending
	l.pending = map[Slot]Counts{}
	l.mu.Unlock()

	slots := make([]Slot, 0, len(batch))
	for s := range batch {
		slots = append(slots, s)
	}
	sort.Slice(slots, func(i, j int) bool { return less(slots[i], slots[j]) })
	for i, s := range slots {
		if err := l.store.Add(ctx, s, batch[s]); err != nil {
			l.mu.Lock()
			for _, rest := range slots[i:] {
				l.pending[rest] = l.pending[rest].Add(batch[rest])
			}
			first := !l.failing
			l.failing = true
			l.mu.Unlock()
			if first {
				l.log.Warn("could not write usage totals; they are kept in memory and tried again", "error", err.Error())
			}
			return err
		}
	}
	l.mu.Lock()
	was := l.failing
	l.failing = false
	l.mu.Unlock()
	if was {
		l.log.Info("usage totals are being written again")
	}
	return nil
}

// Run flushes every FlushEvery until ctx ends, and once more on the way out. With FlushEvery zero it only does the
// last part.
func (l *Ledger) Run(ctx context.Context) {
	if l.every > 0 {
		t := time.NewTicker(l.every)
		defer t.Stop()
	loop:
		for {
			select {
			case <-t.C:
				_ = l.Flush(ctx)
			case <-ctx.Done():
				break loop
			}
		}
	}
	// ctx is over, but the totals are not: give the store a moment.
	fctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = l.Flush(fctx)
}

// Query says what a report covers.
type Query struct {
	Teams    []string
	From, To time.Time // days, both included, in UTC
}

// ErrRange is returned for a query that asks for days the ledger does not keep, or for none.
var ErrRange = fmt.Errorf("usage is kept for the last %d days, and the range must not end before it starts", Retention)

// Report returns the totals of the teams for the days asked, oldest day first. What this instance has recorded and not
// yet flushed is flushed first, so a report that follows a request includes it.
func (l *Ledger) Report(ctx context.Context, q Query) ([]Row, error) {
	from, to := q.From.UTC().Format(DayFormat), q.To.UTC().Format(DayFormat)
	today := l.now().UTC()
	oldest := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(Retention - 1))
	if to < from || from < oldest.Format(DayFormat) {
		return nil, ErrRange
	}
	_ = l.Flush(ctx) // a failure is already logged, and the store may still answer the read
	rows, err := l.store.Read(ctx, q.Teams, from, to)
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool { return less(rows[i].Slot, rows[j].Slot) })
	return rows, nil
}

// less orders slots by day, then team, then key, then model.
func less(a, b Slot) bool {
	if a.Day != b.Day {
		return a.Day < b.Day
	}
	if a.Team != b.Team {
		return a.Team < b.Team
	}
	if a.Key != b.Key {
		return a.Key < b.Key
	}
	return a.Model < b.Model
}

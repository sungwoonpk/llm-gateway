package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var noon = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// flaky is a store that can be told to fail, and counts the calls it got.
type flaky struct {
	inner   Store
	failing atomic.Bool
	adds    atomic.Int64
}

func (f *flaky) Add(ctx context.Context, s Slot, c Counts) error {
	f.adds.Add(1)
	if f.failing.Load() {
		return errors.New("connection refused")
	}
	return f.inner.Add(ctx, s, c)
}

func (f *flaky) Read(ctx context.Context, teams []string, from, to string) ([]Row, error) {
	return f.inner.Read(ctx, teams, from, to)
}

func newLedger(every time.Duration) (*Ledger, *flaky, *bytes.Buffer) {
	f := &flaky{inner: NewMemory(func() time.Time { return noon })}
	var logs bytes.Buffer
	l := New(f, Options{FlushEvery: every, Now: func() time.Time { return noon }, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	return l, f, &logs
}

func entry(team, key string, c Counts) Entry { return Entry{Team: team, Key: key, At: noon, Counts: c} }

func report(t *testing.T, l *Ledger, teams ...string) []Row {
	t.Helper()
	rows, err := l.Report(context.Background(), Query{Teams: teams, From: noon, To: noon})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestWithoutAFlushIntervalARecordIsWrittenAtOnce(t *testing.T) {
	l, f, _ := newLedger(0)
	l.Record(entry("a", "k", Counts{Requests: 1}))
	rows, err := f.Read(context.Background(), []string{"a"}, "2026-12-06", "2026-12-06")
	if err != nil || len(rows) != 1 || rows[0].Requests != 1 {
		t.Fatalf("%+v %v", rows, err)
	}
}

func TestWithAnIntervalARecordWaitsForTheFlushButAReportIncludesIt(t *testing.T) {
	l, f, _ := newLedger(time.Hour)
	l.Record(entry("a", "k", Counts{Requests: 1}))
	l.Record(entry("a", "k", Counts{Requests: 2}))
	if n := f.adds.Load(); n != 0 {
		t.Fatalf("the store was written %d times before any flush", n)
	}
	rows := report(t, l, "a")
	if len(rows) != 1 || rows[0].Requests != 3 {
		t.Fatalf("a report should flush first and count both: %+v", rows)
	}
	if n := f.adds.Load(); n != 1 {
		t.Fatalf("two records of one slot should be one write, got %d", n)
	}
}

func TestAnEntryWithNothingInItIsIgnored(t *testing.T) {
	l, f, _ := newLedger(0)
	l.Record(entry("a", "k", Counts{}))
	if f.adds.Load() != 0 || len(report(t, l, "a")) != 0 {
		t.Fatal("an empty entry should leave no trace")
	}
}

func TestADayIsTheUTCDayOfTheRequest(t *testing.T) {
	l, _, _ := newLedger(0)
	seoul := time.FixedZone("KST", 9*3600)
	// 08:30 on the 7th in Seoul is 23:30 on the 6th in UTC.
	l.Record(Entry{Team: "a", Key: "k", At: time.Date(2026, 12, 7, 8, 30, 0, 0, seoul), Counts: Counts{Requests: 1}})
	if rows := report(t, l, "a"); len(rows) != 1 || rows[0].Day != "2026-12-06" {
		t.Fatalf("%+v", rows)
	}
}

func TestATotalThatCannotBeWrittenIsKeptAndWrittenOnceWhenTheStoreIsBack(t *testing.T) {
	l, f, logs := newLedger(time.Hour)
	f.failing.Store(true)
	l.Record(entry("a", "k1", Counts{Requests: 1}))
	l.Record(entry("a", "k2", Counts{Requests: 10}))
	l.Record(entry("b", "k1", Counts{Requests: 100}))
	if err := l.Flush(context.Background()); err == nil {
		t.Fatal("the flush should report the failure")
	}
	if n := f.adds.Load(); n != 1 {
		t.Fatalf("a store that is down should be asked once, not once per key: %d", n)
	}
	_ = l.Flush(context.Background())
	if strings.Count(logs.String(), "could not write usage totals") != 1 {
		t.Fatalf("the failure should be logged once:\n%s", logs.String())
	}
	l.Record(entry("a", "k1", Counts{Requests: 1000})) // arrives while the store is down

	f.failing.Store(false)
	if err := l.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "being written again") {
		t.Fatalf("the recovery should be logged:\n%s", logs.String())
	}
	got := map[Slot]int64{}
	for _, r := range report(t, l, "a", "b") {
		got[r.Slot] += r.Requests
	}
	want := map[Slot]int64{{"a", "k1", "", "2026-12-06"}: 1001, {"a", "k2", "", "2026-12-06"}: 10, {"b", "k1", "", "2026-12-06"}: 100}
	for s, n := range want {
		if got[s] != n {
			t.Fatalf("%+v = %d, want %d (every total exactly once, none lost)", s, got[s], n)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
}

func TestAFlushThatFailsPartwayKeepsOnlyWhatWasNotWritten(t *testing.T) {
	// The first slot gets through and the second does not. The first must not be written again later.
	f := &failAfter{inner: NewMemory(nil), okCalls: 1}
	l := New(f, Options{FlushEvery: time.Hour, Now: func() time.Time { return noon }})
	l.Record(entry("a", "k1", Counts{Requests: 1}))
	l.Record(entry("a", "k2", Counts{Requests: 10}))
	if err := l.Flush(context.Background()); err == nil {
		t.Fatal("expected a failure")
	}
	f.okCalls = 100
	if err := l.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, r := range report(t, l, "a") {
		got[r.Key] += r.Requests
	}
	if got["k1"] != 1 || got["k2"] != 10 {
		t.Fatalf("%+v", got)
	}
}

type failAfter struct {
	inner   Store
	okCalls int
}

func (f *failAfter) Add(ctx context.Context, s Slot, c Counts) error {
	if f.okCalls <= 0 {
		return errors.New("connection refused")
	}
	f.okCalls--
	return f.inner.Add(ctx, s, c)
}

func (f *failAfter) Read(ctx context.Context, teams []string, from, to string) ([]Row, error) {
	return f.inner.Read(ctx, teams, from, to)
}

func TestARecordNeverWaitsForTheStore(t *testing.T) {
	release := make(chan struct{})
	f := &slowStore{inner: NewMemory(nil), release: release}
	l := New(f, Options{FlushEvery: time.Hour})
	done := make(chan struct{})
	go func() {
		l.Record(entry("a", "k", Counts{Requests: 1}))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Record waited for the store")
	}
	close(release)
}

type slowStore struct {
	inner   Store
	release chan struct{}
}

func (s *slowStore) Add(ctx context.Context, sl Slot, c Counts) error {
	<-s.release
	return s.inner.Add(ctx, sl, c)
}

func (s *slowStore) Read(ctx context.Context, teams []string, from, to string) ([]Row, error) {
	return s.inner.Read(ctx, teams, from, to)
}

func TestRunFlushesOnEveryTickAndOnTheWayOut(t *testing.T) {
	l, f, _ := newLedger(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	l.Record(entry("a", "k", Counts{Requests: 1}))
	deadline := time.Now().Add(2 * time.Second)
	for f.adds.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.adds.Load() == 0 {
		t.Fatal("the ticker never flushed")
	}
	// Recorded just before the end: only the flush on the way out can save it.
	l2, f2, _ := newLedger(time.Hour)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { l2.Run(ctx2); close(done2) }()
	l2.Record(entry("a", "k", Counts{Requests: 5}))
	cancel2()
	<-done2
	if rows, _ := f2.Read(context.Background(), []string{"a"}, "2026-12-06", "2026-12-06"); len(rows) != 1 || rows[0].Requests != 5 {
		t.Fatalf("the last totals were not written on shutdown: %+v", rows)
	}
	cancel()
	<-done
}

func TestRunWithoutAnIntervalOnlyFlushesAtTheEnd(t *testing.T) {
	l, _, _ := newLedger(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	finished := make(chan struct{})
	go func() { l.Run(ctx); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestTheRangeOfAReportIsChecked(t *testing.T) {
	l, _, _ := newLedger(0)
	day := func(back int) time.Time { return noon.AddDate(0, 0, -back) }
	for name, tc := range map[string]struct {
		from, to time.Time
		ok       bool
	}{
		"today":                     {noon, noon, true},
		"the oldest kept day":       {day(Retention - 1), noon, true},
		"one day too old":           {day(Retention), noon, false},
		"ends before it starts":     {day(1), day(2), false},
		"a day in the future":       {noon, noon.AddDate(0, 0, 3), true},
		"an old end before a start": {day(100), day(200), false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := l.Report(context.Background(), Query{Teams: []string{"a"}, From: tc.from, To: tc.to})
			if tc.ok && err != nil {
				t.Fatal(err)
			}
			if !tc.ok && !errors.Is(err, ErrRange) {
				t.Fatalf("error = %v, want ErrRange", err)
			}
		})
	}
}

func TestAReportComesBackOldestDayFirstThenTeamThenKey(t *testing.T) {
	l, _, _ := newLedger(0)
	at := func(back int) time.Time { return noon.AddDate(0, 0, -back) }
	for _, e := range []Entry{
		{Team: "b", Key: "k1", At: at(0), Counts: Counts{Requests: 1}},
		{Team: "a", Key: "k2", At: at(0), Counts: Counts{Requests: 1}},
		{Team: "a", Key: "k1", At: at(0), Counts: Counts{Requests: 1}},
		{Team: "b", Key: "k1", At: at(1), Counts: Counts{Requests: 1}},
	} {
		l.Record(e)
	}
	rows, err := l.Report(context.Background(), Query{Teams: []string{"a", "b"}, From: at(1), To: at(0)})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.Day+" "+r.Team+" "+r.Key)
	}
	want := []string{"2026-12-05 b k1", "2026-12-06 a k1", "2026-12-06 a k2", "2026-12-06 b k1"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", order, want)
	}
}

func TestTheModelIsPartOfWhatAReportIsKeptFor(t *testing.T) {
	l, _, _ := newLedger(0)
	for _, m := range []string{"smart", "", "fast", "smart"} {
		l.Record(Entry{Team: "a", Key: "k", Model: m, At: noon, Counts: Counts{Requests: 1}})
	}
	var got []string
	for _, r := range report(t, l, "a") {
		got = append(got, fmt.Sprintf("%q=%d", r.Model, r.Requests))
	}
	if want := `""=1,"fast"=1,"smart"=2`; strings.Join(got, ",") != want {
		t.Fatalf("got %v, want models in name order with equal ones added up", got)
	}
}

func TestRecordingFromManyRequestsWhileFlushingLosesNothing(t *testing.T) {
	l, _, _ := newLedger(time.Hour)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				l.Record(entry("a", "k", Counts{Requests: 1, CostMicros: 2}))
				_ = l.Flush(context.Background())
			}
		}()
	}
	wg.Wait()
	rows := report(t, l, "a")
	if len(rows) != 1 || rows[0].Requests != 1000 || rows[0].CostMicros != 2000 {
		t.Fatalf("%+v", rows)
	}
}

func TestCountsAreWrittenAsJSONWithTheCostInDollars(t *testing.T) {
	b, err := json.Marshal(Counts{Requests: 3, OK: 2, Refused: 1, PromptTokens: 100, CompletionTokens: 50, CostMicros: 1_234_567})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"requests": 3.0, "ok": 2.0, "refused": 1.0, "failed": 0.0, "prompt_tokens": 100.0, "completion_tokens": 50.0, "cost_usd": 1.234567}
	if len(got) != len(want) {
		t.Fatalf("%s", b)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %v, want %v in %s", k, got[k], v, b)
		}
	}
}

func TestAddAddsEveryField(t *testing.T) {
	a := Counts{1, 2, 3, 4, 5, 6, 7}
	b := Counts{10, 20, 30, 40, 50, 60, 70}
	if got := a.Add(b); got != (Counts{11, 22, 33, 44, 55, 66, 77}) {
		t.Fatalf("%+v", got)
	}
}

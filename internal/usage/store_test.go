package usage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

type backend struct {
	name string
	make func(t *testing.T) Store
}

// backends are the stores that must all behave the same. The real Redis is used when LLM_GATEWAY_TEST_REDIS names one,
// which is what CI does with a service container.
func backends() []backend {
	bs := []backend{
		{"memory", func(*testing.T) Store { return NewMemory(nil) }},
		{"miniredis", func(t *testing.T) Store {
			mr := miniredis.RunT(t)
			r := NewRedis(RedisOptions{Addr: mr.Addr(), Timeout: time.Second})
			t.Cleanup(func() { _ = r.Close() })
			return r
		}},
	}
	if addr := os.Getenv("LLM_GATEWAY_TEST_REDIS"); addr != "" {
		bs = append(bs, backend{"redis", func(t *testing.T) Store {
			var b [6]byte
			_, _ = rand.Read(b[:])
			r := NewRedis(RedisOptions{Addr: addr, Timeout: 2 * time.Second, KeyPrefix: "test-usage-" + hex.EncodeToString(b[:])})
			t.Cleanup(func() { _ = r.Close() })
			return r
		}})
	}
	return bs
}

func TestRealRedisIsUsedInCI(t *testing.T) {
	if os.Getenv("CI") != "" && os.Getenv("LLM_GATEWAY_TEST_REDIS") == "" {
		t.Fatal("CI must run the store tests against a real Redis: set LLM_GATEWAY_TEST_REDIS")
	}
}

func forEachBackend(t *testing.T, f func(t *testing.T, s Store)) {
	t.Helper()
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) { f(t, b.make(t)) })
	}
}

func today() string { return time.Now().UTC().Format(DayFormat) }

func daysAgo(n int) string { return time.Now().UTC().AddDate(0, 0, -n).Format(DayFormat) }

func add(t *testing.T, s Store, team, key, day string, c Counts) {
	t.Helper()
	if err := s.Add(context.Background(), Slot{Team: team, Key: key, Day: day}, c); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, s Store, teams []string, from, to string) map[Slot]Counts {
	t.Helper()
	rows, err := s.Read(context.Background(), teams, from, to)
	if err != nil {
		t.Fatal(err)
	}
	got := map[Slot]Counts{}
	for _, r := range rows {
		if _, dup := got[r.Slot]; dup {
			t.Fatalf("slot %+v came back twice", r.Slot)
		}
		got[r.Slot] = r.Counts
	}
	return got
}

func TestEveryCounterIsKeptAndAddsUp(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		c := Counts{Requests: 7, OK: 4, Refused: 2, Failed: 1, PromptTokens: 1000, CompletionTokens: 250, CostMicros: 4321}
		add(t, s, "a", "k1", today(), c)
		add(t, s, "a", "k1", today(), c)
		got := read(t, s, []string{"a"}, today(), today())
		want := Counts{Requests: 14, OK: 8, Refused: 4, Failed: 2, PromptTokens: 2000, CompletionTokens: 500, CostMicros: 8642}
		if len(got) != 1 || got[Slot{"a", "k1", "", today()}] != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestKeysDaysAndTeamsAreKeptApart(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		add(t, s, "a", "k1", today(), Counts{Requests: 1})
		add(t, s, "a", "k2", today(), Counts{Requests: 2})
		add(t, s, "a", "k1", daysAgo(1), Counts{Requests: 4})
		add(t, s, "b", "k1", today(), Counts{Requests: 8})
		got := read(t, s, []string{"a", "b"}, daysAgo(1), today())
		want := map[Slot]Counts{
			{"a", "k1", "", today()}:    {Requests: 1},
			{"a", "k2", "", today()}:    {Requests: 2},
			{"a", "k1", "", daysAgo(1)}: {Requests: 4},
			{"b", "k1", "", today()}:    {Requests: 8},
		}
		if len(got) != len(want) {
			t.Fatalf("got %+v", got)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%+v = %+v, want %+v", k, got[k], v)
			}
		}
		if only := read(t, s, []string{"b"}, daysAgo(1), today()); len(only) != 1 {
			t.Fatalf("asking for team b returned %+v", only)
		}
		if none := read(t, s, nil, daysAgo(1), today()); len(none) != 0 {
			t.Fatalf("asking for no team returned %+v", none)
		}
	})
}

func TestTheRangeIncludesBothEndsAndNothingOutside(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		for i := range 5 {
			add(t, s, "a", "k", daysAgo(i), Counts{Requests: 1})
		}
		got := read(t, s, []string{"a"}, daysAgo(3), daysAgo(1))
		if len(got) != 3 {
			t.Fatalf("days 3 to 1 ago should be three days, got %+v", got)
		}
		for _, d := range []string{daysAgo(3), daysAgo(2), daysAgo(1)} {
			if _, ok := got[Slot{"a", "k", "", d}]; !ok {
				t.Fatalf("%s is missing", d)
			}
		}
		if one := read(t, s, []string{"a"}, today(), today()); len(one) != 1 {
			t.Fatalf("a one-day range: %+v", one)
		}
	})
}

func TestKeyIdsMayContainAnything(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		ids := []string{"ci:bot", "a b", "ü", "requests:ok", ":", "a|b", "{x}"}
		for i, id := range ids {
			add(t, s, "a", id, today(), Counts{Requests: int64(i + 1), OK: 1})
		}
		got := read(t, s, []string{"a"}, today(), today())
		if len(got) != len(ids) {
			t.Fatalf("got %d slots, want %d: %+v", len(got), len(ids), got)
		}
		for i, id := range ids {
			if c := got[Slot{"a", id, "", today()}]; c.Requests != int64(i+1) || c.OK != 1 {
				t.Fatalf("key %q came back as %+v", id, c)
			}
		}
	})
}

func TestAddingNothingLeavesNoRow(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		add(t, s, "a", "k", today(), Counts{})
		if got := read(t, s, []string{"a"}, today(), today()); len(got) != 0 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestConcurrentAddsAreNotLost(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		var wg sync.WaitGroup
		for range 40 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.Add(context.Background(), Slot{"a", "k", "", today()}, Counts{Requests: 1, CostMicros: 3}); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if c := read(t, s, []string{"a"}, today(), today())[Slot{"a", "k", "", today()}]; c.Requests != 40 || c.CostMicros != 120 {
			t.Fatalf("%+v", c)
		}
	})
}

func TestAMemoryStoreForgetsDaysPastRetention(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m := NewMemory(func() time.Time { return now })
	old := now.AddDate(0, 0, -Retention-1).Format(DayFormat)
	kept := now.AddDate(0, 0, -Retention+1).Format(DayFormat)
	add(t, m, "a", "k", old, Counts{Requests: 1})
	add(t, m, "a", "k", kept, Counts{Requests: 1})
	now = now.Add(2 * time.Minute) // the next write is allowed to sweep
	add(t, m, "a", "k", now.Format(DayFormat), Counts{Requests: 1})
	got := read(t, m, []string{"a"}, "2000-01-01", "2100-01-01")
	if _, ok := got[Slot{"a", "k", "", old}]; ok {
		t.Fatal("a day past retention should be forgotten")
	}
	if len(got) != 2 {
		t.Fatalf("the recent days should stay: %+v", got)
	}
}

func TestARedisDayExpiresAfterRetention(t *testing.T) {
	mr := miniredis.RunT(t)
	r := NewRedis(RedisOptions{Addr: mr.Addr(), Timeout: time.Second, KeyPrefix: "p"})
	t.Cleanup(func() { _ = r.Close() })
	day := time.Now().UTC().AddDate(0, 0, -3)
	add(t, r, "team", "k", day.Format(DayFormat), Counts{Requests: 1})
	ttl := mr.TTL("p:{team}:usage:" + day.Format(DayFormat) + ":by-model")
	if ttl <= 0 {
		t.Fatalf("the hash has no expiry: %v", ttl)
	}
	// Counted from the day itself, not from the time of writing, so that a late flush cannot keep a day alive for longer.
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	want := time.Until(start.AddDate(0, 0, Retention+1))
	if ttl > want+time.Minute || ttl < want-time.Minute {
		t.Fatalf("ttl %v, want about %v", ttl, want)
	}
}

func addModel(t *testing.T, s Store, team, key, model string, c Counts) {
	t.Helper()
	if err := s.Add(context.Background(), Slot{Team: team, Key: key, Model: model, Day: today()}, c); err != nil {
		t.Fatal(err)
	}
}

func TestModelsOfOneKeyAreKeptApart(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		addModel(t, s, "a", "k", "fast", Counts{Requests: 1})
		addModel(t, s, "a", "k", "smart", Counts{Requests: 2})
		addModel(t, s, "a", "k", "", Counts{Requests: 4}) // a request that never resolved to a model
		addModel(t, s, "a", "k", "fast", Counts{Requests: 8})
		got := read(t, s, []string{"a"}, today(), today())
		want := map[Slot]Counts{
			{"a", "k", "fast", today()}:  {Requests: 9},
			{"a", "k", "smart", today()}: {Requests: 2},
			{"a", "k", "", today()}:      {Requests: 4},
		}
		if len(got) != len(want) {
			t.Fatalf("got %+v", got)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%+v = %+v, want %+v", k, got[k], v)
			}
		}
	})
}

// A model alias and a key id may both contain colons, and where one ends and the other starts must not be a guess.
func TestAModelAndAKeyThatLookAlikeAreNotMixedUp(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store) {
		pairs := []struct{ model, key string }{
			{"llama3:8b", "ci"}, {"llama3", "8b:ci"}, {"llama3", "8b"}, {"", "llama3:8b"}, {"llama3:8b", ""},
			{"1:x", "y"}, {"1", "x:y"}, {"a:", ":b"}, {"a", "::b"}, {"ü", "ü"}, {"requests", "requests:1:x"},
		}
		for i, p := range pairs {
			addModel(t, s, "a", p.key, p.model, Counts{Requests: int64(i + 1)})
		}
		got := read(t, s, []string{"a"}, today(), today())
		if len(got) != len(pairs) {
			t.Fatalf("got %d slots, want %d: %+v", len(got), len(pairs), got)
		}
		for i, p := range pairs {
			if c := got[Slot{"a", p.key, p.model, today()}]; c.Requests != int64(i+1) {
				t.Fatalf("model %q key %q came back as %+v", p.model, p.key, c)
			}
		}
	})
}

func TestAFieldIsReadBackTheWayItWasWritten(t *testing.T) {
	for _, s := range []Slot{{"t", "k", "m", "d"}, {"t", "", "", "d"}, {"t", "a:b", "c:d", "d"}, {"t", "1:x", "", "d"}, {"t", "ü", "ü", "d"}} {
		counter, model, key, ok := unfield(field("prompt_tokens", s))
		if !ok || counter != "prompt_tokens" || model != s.Model || key != s.Key {
			t.Fatalf("%+v came back as %q %q %q %v", s, counter, model, key, ok)
		}
	}
	// Names that are not ours, among them the layout of the version that did not keep the model, are left alone.
	for _, f := range []string{"", "requests", "requests:key", "requests:x:key", "requests:-1:key", "requests:5:ab:key", "requests:2:abkey", "requests:99999999999999999999:a:b"} {
		if _, _, _, ok := unfield(f); ok {
			t.Fatalf("%q should not be read as a field", f)
		}
	}
}

func TestTotalsWrittenWithoutAModelAreNotShown(t *testing.T) {
	mr := miniredis.RunT(t)
	r := NewRedis(RedisOptions{Addr: mr.Addr(), Timeout: time.Second, KeyPrefix: "p"})
	t.Cleanup(func() { _ = r.Close() })
	// What the version before this one wrote: a hash without ":by-model" and fields of "<counter>:<key>".
	mr.HSet("p:{a}:usage:"+today(), "requests:k", "5")
	if got := read(t, r, []string{"a"}, today(), today()); len(got) != 0 {
		t.Fatalf("the old layout was read: %+v", got)
	}
	addModel(t, r, "a", "k", "fast", Counts{Requests: 1})
	if got := read(t, r, []string{"a"}, today(), today()); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}

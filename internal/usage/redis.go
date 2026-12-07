package usage

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is a Store shared by every gateway instance that uses the same Redis, so that a report from any of them covers
// all of them. A day of a team is one hash, "<prefix>:{<team>}:usage:<day>:by-model", whose fields are
// "<counter>:<length of the model>:<model>:<key id>" and whose values only ever go up (HINCRBY). The hash expires after
// Retention days, so nothing needs cleaning up.
//
// Both the model alias and the key id are free text (an Ollama model is called "llama3:8b"), so the model is written
// with its length and the key id is whatever follows it. Totals written by a version that did not keep the model are in
// a hash without the ":by-model" ending, which is not read: they are left to expire.
type Redis struct {
	client *redis.Client
	prefix string
	wait   time.Duration
}

// RedisOptions configure NewRedis.
type RedisOptions struct {
	Addr      string
	Password  string
	DB        int
	KeyPrefix string
	// Timeout bounds the connection and each command.
	Timeout time.Duration
}

// NewRedis connects lazily, like the limiter's store: the gateway must start when Redis is down.
func NewRedis(o RedisOptions) *Redis {
	if o.KeyPrefix == "" {
		o.KeyPrefix = "llm-gateway"
	}
	if o.Timeout <= 0 {
		o.Timeout = 50 * time.Millisecond
	}
	c := redis.NewClient(&redis.Options{
		Addr: o.Addr, Password: o.Password, DB: o.DB,
		DialTimeout: o.Timeout, ReadTimeout: o.Timeout, WriteTimeout: o.Timeout,
		MaxRetries: -1,
	})
	return &Redis{client: c, prefix: o.KeyPrefix, wait: o.Timeout}
}

// Close releases the connections.
func (r *Redis) Close() error { return r.client.Close() }

func (r *Redis) hash(team, day string) string {
	return r.prefix + ":{" + team + "}:usage:" + day + ":by-model"
}

// field is the name of one counter of one slot in the day's hash.
func field(counter string, s Slot) string {
	return counter + ":" + strconv.Itoa(len(s.Model)) + ":" + s.Model + ":" + s.Key
}

// unfield is field the other way round. It reports false for a name that is not one of ours.
func unfield(f string) (counter, model, key string, ok bool) {
	counter, rest, found := strings.Cut(f, ":")
	if !found {
		return "", "", "", false
	}
	size, rest, found := strings.Cut(rest, ":")
	n, err := strconv.Atoi(size)
	if !found || err != nil || n < 0 || len(rest) < n+1 || rest[n] != ':' {
		return "", "", "", false
	}
	return counter, rest[:n], rest[n+1:], true
}

// The counters, in the order they are written. No counter name contains a colon, so the first one ends the name.
var counters = []struct {
	name string
	get  func(*Counts) *int64
}{
	{"requests", func(c *Counts) *int64 { return &c.Requests }},
	{"ok", func(c *Counts) *int64 { return &c.OK }},
	{"refused", func(c *Counts) *int64 { return &c.Refused }},
	{"failed", func(c *Counts) *int64 { return &c.Failed }},
	{"prompt_tokens", func(c *Counts) *int64 { return &c.PromptTokens }},
	{"completion_tokens", func(c *Counts) *int64 { return &c.CompletionTokens }},
	{"cost_micros", func(c *Counts) *int64 { return &c.CostMicros }},
}

func (r *Redis) Add(ctx context.Context, s Slot, c Counts) error {
	ctx, cancel := context.WithTimeout(ctx, 4*r.wait)
	defer cancel()
	day, err := time.Parse(DayFormat, s.Day)
	if err != nil {
		return fmt.Errorf("usage: bad day %q: %w", s.Day, err)
	}
	key := r.hash(s.Team, s.Day)
	// MULTI/EXEC: either every counter of this slot is added or none is, so a retry after an error cannot double
	// count a part of it.
	_, err = r.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, ct := range counters {
			if n := *ct.get(&c); n != 0 {
				p.HIncrBy(ctx, key, field(ct.name, s), n)
			}
		}
		p.ExpireAt(ctx, key, day.AddDate(0, 0, Retention+1))
		return nil
	})
	return err
}

func (r *Redis) Read(ctx context.Context, teams []string, from, to string) ([]Row, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*r.wait)
	defer cancel()
	start, err1 := time.Parse(DayFormat, from)
	end, err2 := time.Parse(DayFormat, to)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("usage: bad range %q to %q", from, to)
	}
	type ask struct {
		team, day string
		cmd       *redis.MapStringStringCmd
	}
	var asks []ask
	pipe := r.client.Pipeline()
	for _, team := range teams {
		for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
			day := d.Format(DayFormat)
			asks = append(asks, ask{team, day, pipe.HGetAll(ctx, r.hash(team, day))})
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	var rows []Row
	for _, a := range asks {
		type who struct{ key, model string }
		byKey := map[who]*Counts{}
		for f, v := range a.cmd.Val() {
			name, model, key, ok := unfield(f)
			if !ok {
				continue
			}
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("usage: %s of key %q and model %q on %s is %q, not a number", name, key, model, a.day, v)
			}
			c := byKey[who{key, model}]
			if c == nil {
				c = &Counts{}
				byKey[who{key, model}] = c
			}
			for _, ct := range counters {
				if ct.name == name {
					*ct.get(c) = n
				}
			}
		}
		for w, c := range byKey {
			if !c.IsZero() {
				rows = append(rows, Row{Slot: Slot{Team: a.team, Key: w.key, Model: w.model, Day: a.day}, Counts: *c})
			}
		}
	}
	return rows, nil
}

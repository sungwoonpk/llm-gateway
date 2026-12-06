package limiter

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Both scripts run inside Redis, which executes one script at a time, so the check and the charge of an admission
// cannot be interleaved with another instance's. The time comes from ARGV[1] when a test supplies it, and from the
// Redis server's clock otherwise, so that instances whose own clocks disagree still share one clock.
const luaCommon = `
local function now_ms()
  if ARGV[1] ~= '' then return tonumber(ARGV[1]) end
  local t = redis.call('TIME')
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end

-- the content of a bucket at 'now', refilled but not stored
local function level(key, limit, now)
  local d = redis.call('HMGET', key, 't', 'ts')
  local have = tonumber(d[1])
  if have == nil then return limit end
  local elapsed = now - tonumber(d[2])
  if elapsed < 0 then elapsed = 0 end
  have = have + elapsed * limit / 60000
  if have > limit then have = limit end
  return have
end

local function store(key, have, now)
  redis.call('HSET', key, 't', string.format('%.6f', have), 'ts', string.format('%d', now))
  redis.call('PEXPIRE', key, 120000)
end

local function retry_ms(need, have, limit)
  return math.ceil((need - have) * 60000 / limit)
end

local function remaining(limit, have)
  if limit == 0 then return -1 end
  return math.floor(have)
end
`

// KEYS: requests bucket, tokens bucket, budget counter.
// ARGV: now, requests/min, tokens/min, tokens to reserve, budget, cost to reserve, budget expiry (unix seconds).
// Returns: allowed (1 or 0), reason (0 none, 1 requests, 2 tokens, 3 budget), retry in ms, remaining requests,
// remaining tokens, remaining budget.
const luaAdmit = luaCommon + `
local now = now_ms()
local rpm = tonumber(ARGV[2])
local tpm = tonumber(ARGV[3])
local tokens = tonumber(ARGV[4])
local budget = tonumber(ARGV[5])
local cost = tonumber(ARGV[6])

local have_req, have_tok = 0, 0
local need_tok = math.min(tokens, tpm)

if rpm > 0 then
  have_req = level(KEYS[1], rpm, now)
  if have_req < 1 then
    return {0, 1, retry_ms(1, have_req, rpm), math.floor(have_req), -1, -1}
  end
end
if tpm > 0 then
  have_tok = level(KEYS[2], tpm, now)
  if have_tok < need_tok then
    return {0, 2, retry_ms(need_tok, have_tok, tpm), remaining(rpm, have_req), math.floor(have_tok), -1}
  end
end
local spent = 0
if budget > 0 then
  spent = tonumber(redis.call('GET', KEYS[3]) or '0')
  if spent + cost > budget then
    return {0, 3, 0, remaining(rpm, have_req), remaining(tpm, have_tok), math.max(0, budget - spent)}
  end
end

local rem_req, rem_tok, rem_budget = -1, -1, -1
if rpm > 0 then
  store(KEYS[1], have_req - 1, now)
  rem_req = math.floor(have_req - 1)
end
if tpm > 0 then
  store(KEYS[2], have_tok - need_tok, now)
  rem_tok = math.floor(have_tok - need_tok)
end
if budget > 0 then
  spent = redis.call('INCRBY', KEYS[3], cost)
  redis.call('EXPIREAT', KEYS[3], tonumber(ARGV[7]))
  rem_budget = budget - spent
end
return {1, 0, 0, rem_req, rem_tok, rem_budget}
`

// KEYS: tokens bucket, budget counter, requests bucket.
// ARGV: now, tokens/min, tokens reserved, tokens used, budget, cost reserved, cost used, budget expiry, requests/min,
// release (1 to give the request back too).
const luaSettle = luaCommon + `
local now = now_ms()
local tpm = tonumber(ARGV[2])
local budget = tonumber(ARGV[5])
local rpm = tonumber(ARGV[9])

if rpm > 0 and ARGV[10] == '1' then
  -- a bucket that is already full stays full: level never reports more than a bucket holds
  store(KEYS[3], level(KEYS[3], rpm, now) + 1, now)
end

if tpm > 0 then
  local reserved = math.min(tonumber(ARGV[3]), tpm)
  local have = level(KEYS[1], tpm, now) + reserved - tonumber(ARGV[4])
  if have > tpm then have = tpm end
  if have < -tpm then have = -tpm end
  store(KEYS[1], have, now)
end
if budget > 0 then
  local delta = tonumber(ARGV[7]) - tonumber(ARGV[6])
  if delta ~= 0 then
    local v = redis.call('INCRBY', KEYS[2], delta)
    if v < 0 then redis.call('INCRBY', KEYS[2], -v) end
    redis.call('EXPIREAT', KEYS[2], tonumber(ARGV[8]))
  end
end
return 1
`

// RedisOptions configure NewRedis.
type RedisOptions struct {
	Addr     string
	Password string
	DB       int
	// KeyPrefix starts every key, so that several gateways, or a gateway and something else, can share one Redis.
	KeyPrefix string
	// Timeout bounds the connection and each command. It is also the most a request can wait for a dead Redis.
	Timeout time.Duration
	// Clock replaces the Redis server's clock, for tests. Leave it nil in production.
	Clock func() time.Time
}

// Redis is a Store shared between gateway instances.
type Redis struct {
	client *redis.Client
	prefix string
	clock  func() time.Time
	admit  *redis.Script
	settle *redis.Script
	wait   time.Duration
}

// NewRedis connects lazily: it does not fail when Redis is down, because the gateway must start and keep serving
// under its policy for exactly that case.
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
		MaxRetries: -1, // a failure is reported at once and left to the policy
	})
	return &Redis{
		client: c, prefix: o.KeyPrefix, clock: o.Clock, wait: o.Timeout,
		admit: redis.NewScript(luaAdmit), settle: redis.NewScript(luaSettle),
	}
}

// Close releases the connections.
func (r *Redis) Close() error { return r.client.Close() }

// Ping checks that Redis answers.
func (r *Redis) Ping(ctx context.Context) error { return r.client.Ping(ctx).Err() }

// key puts the team name in a hash tag, so that all of a team's keys live in one slot, which a Redis Cluster needs
// for a script that touches several of them.
func (r *Redis) key(team, kind string) string { return r.prefix + ":{" + team + "}:" + kind }

func (r *Redis) nowArg() string {
	if r.clock == nil {
		return ""
	}
	return strconv.FormatInt(r.clock().UnixMilli(), 10)
}

func (r *Redis) Admit(ctx context.Context, a Admission) (Decision, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*r.wait)
	defer cancel()
	lim := a.Limits
	res, err := r.admit.Run(ctx, r.client,
		[]string{r.key(a.Team, "rpm"), r.key(a.Team, "tpm"), r.key(a.Team, "budget:"+a.PeriodKey)},
		r.nowArg(), lim.RequestsPerMinute, lim.TokensPerMinute, a.Tokens, lim.BudgetMicros, a.Cost, a.PeriodEnd.Add(time.Hour).Unix(),
	).Slice()
	if err != nil {
		return Decision{}, err
	}
	if len(res) != 6 {
		return Decision{}, fmt.Errorf("the admit script returned %d values, want 6", len(res))
	}
	n := make([]int64, 6)
	for i, v := range res {
		x, ok := v.(int64)
		if !ok {
			return Decision{}, fmt.Errorf("the admit script returned %T at %d, want an integer", v, i)
		}
		n[i] = x
	}
	d := Decision{
		Allowed:           n[0] == 1,
		RetryAfter:        time.Duration(n[2]) * time.Millisecond,
		RemainingRequests: n[3], RemainingTokens: n[4], BudgetRemaining: n[5],
	}
	switch n[1] {
	case 1:
		d.Reason = ReasonRequests
	case 2:
		d.Reason = ReasonTokens
	case 3:
		d.Reason = ReasonBudget
	}
	if lim.BudgetMicros > 0 && (d.Allowed || d.Reason == ReasonBudget) {
		d.BudgetResets = a.PeriodEnd
	}
	return d, nil
}

func (r *Redis) Settle(ctx context.Context, s Settlement) error {
	ctx, cancel := context.WithTimeout(ctx, 2*r.wait)
	defer cancel()
	lim := s.Limits
	release := 0
	if s.Release {
		release = 1
	}
	return r.settle.Run(ctx, r.client,
		[]string{r.key(s.Team, "tpm"), r.key(s.Team, "budget:"+s.PeriodKey), r.key(s.Team, "rpm")},
		r.nowArg(), lim.TokensPerMinute, s.ReservedTokens, s.ActualTokens, lim.BudgetMicros, s.ReservedCost, s.ActualCost, s.PeriodEnd.Add(time.Hour).Unix(),
		lim.RequestsPerMinute, release,
	).Err()
}

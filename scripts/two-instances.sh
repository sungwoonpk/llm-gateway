#!/bin/sh
# Starts two gateways against one Redis and checks that they share a team's limit and the usage of its key, then takes
# Redis away and brings it back to check what the gateways do meanwhile. It is the test that the unit tests cannot be: separate processes, a real
# network and a real Redis.
#
# Needs ./llm-gateway built in the current directory, a Redis at $REDIS_ADDR, and two commands that stop and start that
# Redis: $REDIS_STOP and $REDIS_START (CI uses docker stop and docker start on the service container).
set -eu

: "${REDIS_ADDR:?set REDIS_ADDR to host:port of a Redis}"
: "${REDIS_STOP:?set REDIS_STOP to a command that stops that Redis}"
: "${REDIS_START:?set REDIS_START to a command that starts it again}"

work=$(mktemp -d)
pids=""
cleanup() {
  for p in $pids; do kill "$p" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT
fail() { echo "FAILED: $*"; for f in "$work"/*.log; do echo "--- $f"; cat "$f"; done; exit 1; }

./llm-gateway keygen -id ci > "$work/keygen.txt"
key=$(grep -o 'lgw-[0-9a-f]*' "$work/keygen.txt" | head -1)
hash=$(grep -o '"sha256": "[0-9a-f]*"' "$work/keygen.txt" | grep -o '[0-9a-f]\{64\}')
prefix="ci-$$-$(date +%s)"

config() { # port
  cat > "$work/gateway-$1.json" <<JSON
{
  "listen": "127.0.0.1:$1",
  "limiter": {
    "redis": {"addr": "$REDIS_ADDR", "key_prefix": "$prefix", "timeout": "200ms"},
    "on_redis_error": "local",
    "retry_redis_after": "1s"
  },
  "providers": [{"name": "mock", "base_url": "http://127.0.0.1:9101/v1"}],
  "models": [{"alias": "smart", "targets": [{"provider": "mock", "model": "m"}]}],
  "teams": [{"name": "ci", "limits": {"requests_per_minute": 10}, "keys": [{"id": "ci", "sha256": "$hash"}]}]
}
JSON
}
config 8101
config 8102

./llm-gateway mock -addr 127.0.0.1:9101 -name mock 2> "$work/mock.log" &
pids="$pids $!"
./llm-gateway serve -config "$work/gateway-8101.json" 2> "$work/gateway-8101.log" &
pids="$pids $!"
./llm-gateway serve -config "$work/gateway-8102.json" 2> "$work/gateway-8102.log" &
pids="$pids $!"
for port in 8101 8102; do
  i=0
  until curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; do
    i=$((i + 1)); [ "$i" -lt 30 ] || fail "the gateway on $port did not start"
    sleep 1
  done
done

ask() { # port -> prints the status code
  curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$1/v1/chat/completions" \
    -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
    -d '{"model":"smart","messages":[{"role":"user","content":"hello from CI"}]}'
}

# 1. Thirty requests, alternating between the instances, against a limit of ten a minute. Each instance alone would let
# ten through, so twenty would mean they do not share the count. One more than ten is allowed for a refill on the way.
ok=0; refused=0
for n in $(seq 1 30); do
  port=8101; [ $((n % 2)) -eq 0 ] && port=8102
  case $(ask $port) in
    200) ok=$((ok + 1)) ;;
    429) refused=$((refused + 1)) ;;
    *) fail "unexpected status" ;;
  esac
done
echo "two instances, limit 10 a minute: $ok served, $refused refused"
[ "$ok" -ge 10 ] && [ "$ok" -le 11 ] || fail "expected 10 served across both instances, got $ok"

# 1b. The usage ledger is in the same Redis, so either instance reports what both of them served. The totals are written
# once a second, so ask until they are there.
usage() { # port -> prints "requests ok refused" for the key, or "unavailable"
  curl -fsS -H "Authorization: Bearer $key" "http://127.0.0.1:$1/v1/usage" 2>/dev/null |
    python3 -c 'import json,sys; t=json.load(sys.stdin)["totals"]; print(t["requests"], t["ok"], t["refused"])' 2>/dev/null ||
    echo unavailable
}
for port in 8101 8102; do
  i=0
  until [ "$(usage $port)" = "30 $ok $refused" ]; do
    i=$((i + 1)); [ "$i" -lt 40 ] || fail "the usage report of $port says '$(usage $port)', want '30 $ok $refused': the instances do not share one ledger"
    sleep 0.5
  done
done
echo "both instances report the same usage: 30 requests, $ok ok, $refused refused"

# 2. Redis goes away. Both gateways keep answering, each by its own counter, and say so in their logs.
sh -c "$REDIS_STOP"
echo "redis stopped"
local_ok=0
for n in $(seq 1 6); do
  [ "$(ask 8101)" = "200" ] && local_ok=$((local_ok + 1))
done
echo "without redis, instance 1 served $local_ok of 6 by its own counter"
[ "$local_ok" -eq 6 ] || fail "the gateway stopped serving when Redis went away"
[ "$(ask 8102)" = "200" ] || fail "the second gateway stopped serving when Redis went away"
grep -q 'rate limit store unavailable' "$work/gateway-8101.log" || fail "the outage is not in the log"
# The usage report cannot be read without Redis, and says so, while requests are served as before.
code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $key" http://127.0.0.1:8101/v1/usage)
[ "$code" = "503" ] || fail "the usage report should be a 503 while Redis is away, got $code"
i=0
until grep -q 'could not write usage totals' "$work/gateway-8101.log"; do
  i=$((i + 1)); [ "$i" -lt 20 ] || fail "the failed usage writes are not in the log"
  sleep 0.5
done

# 3. Redis comes back, and the gateways go back to it.
sh -c "$REDIS_START"
echo "redis started"
i=0
until grep -q 'rate limit store is back' "$work/gateway-8101.log"; do
  i=$((i + 1)); [ "$i" -lt 40 ] || fail "the gateway never went back to Redis"
  ask 8101 >/dev/null
  sleep 0.5
done
echo "the gateway is using Redis again"

# 3b. The totals that were counted in memory while Redis was away are written when it is back.
i=0
until grep -q 'usage totals are being written again' "$work/gateway-8101.log"; do
  i=$((i + 1)); [ "$i" -lt 40 ] || fail "the usage totals were never written again"
  sleep 0.5
done
i=0
until [ "$(usage 8101 | cut -d' ' -f1)" != "unavailable" ] && [ "$(usage 8101 | cut -d' ' -f1)" -ge 7 ] 2>/dev/null; do
  i=$((i + 1)); [ "$i" -lt 40 ] || fail "the usage report did not come back with the requests of the outage (it says '$(usage 8101)')"
  sleep 0.5
done
echo "the usage report is back: $(usage 8101)"

# 4. A clean stop.
for p in $pids; do kill -TERM "$p" 2>/dev/null || true; done
wait || true
pids=""
grep -q '"msg":"stopped"' "$work/gateway-8101.log" || fail "no clean stop"
echo "ok"

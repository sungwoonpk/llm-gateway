#!/bin/sh
# Takes the first provider of a running examples/compose stack down while a load is running, and checks from outside
# that the success rate the dashboard shows held, that the second provider took the traffic, and that the circuit
# breaker opened. Run it right after `docker compose up`, before anything else has sent traffic: it reads counters
# that start from zero, and the dashboard's one-minute window should have nothing else in it.
#
#   scripts/check-failover.sh [seconds]
set -eu

seconds=${1:-45}
bin=${LLM_GATEWAY_BIN:-bin/llm-gateway}
gateway=${GATEWAY_URL:-http://127.0.0.1:8080}
mock=${MOCK_URL:-http://127.0.0.1:9001}
prometheus=${PROMETHEUS_URL:-http://127.0.0.1:9090}
grafana=${GRAFANA_URL:-http://127.0.0.1:3000}
key=lgw-compose-demo-key

fail() { echo "FAILED: $*"; exit 1; }
wait_for() { # description, command...
  desc=$1; shift
  i=0
  until "$@" >/dev/null 2>&1; do
    i=$((i + 1)); [ "$i" -lt 60 ] || fail "$desc"
    sleep 2
  done
  echo "ok: $desc"
}
command -v jq >/dev/null || fail "jq is needed to read the answers of Prometheus and Grafana"
[ -x "$bin" ] || fail "$bin is not built (make build)"

wait_for "the gateway answers" curl -fsS "$gateway/healthz"
wait_for "the mock provider answers" curl -fsS "$mock/__mock/faults"
wait_for "prometheus is up" curl -fsS "$prometheus/-/ready"
wait_for "grafana is up" curl -fsS "$grafana/api/health"

# The panel the dashboard shows its success rate in, taken from Grafana, so that it is the dashboard's own query that
# is checked and not a copy of it.
expr=$(curl -fsS "$grafana/api/dashboards/uid/llm-gateway" | jq -r '.dashboard.panels[] | select(.title == "Answered successfully") | .targets[0].expr')
[ -n "$expr" ] || fail "the dashboard has no panel called 'Answered successfully'"
echo "the dashboard's query: $expr"

start=$(date +%s)
# The load generator exits with 1 when the success rate of the run, or of any phase of it, falls below 99%.
"$bin" loadtest -url "$gateway" -key "$key" -model smart -kill "$mock" -rate 20 -duration "${seconds}s" -bucket 5s -min-success 0.99 \
  || fail "the load generator saw requests fail while the provider was down"
echo "ok: the load generator saw at least 99% of the requests answered in every phase"

# Prometheus scrapes every 5 seconds and the dashboard's window is a minute, so give it a moment, then ask it the way
# Grafana does, over the time of the run.
sleep 12
end=$(date +%s)
curl -fsS -u admin:admin -G "$grafana/api/datasources/proxy/uid/prometheus/api/v1/query_range" \
  --data-urlencode "query=$expr" --data-urlencode "start=$start" --data-urlencode "end=$end" --data-urlencode "step=5" > range.json
points=$(jq '[.data.result[0].values[][1] | select(. != "NaN" and . != "+Inf") | tonumber] | length' range.json)
lowest=$(jq '[.data.result[0].values[][1] | select(. != "NaN" and . != "+Inf") | tonumber] | min' range.json)
[ "${points:-0}" -ge 5 ] || fail "the dashboard's success rate has only ${points:-0} points over the run (see range.json)"
awk -v low="$lowest" 'BEGIN { exit !(low >= 0.99) }' || fail "the dashboard's success rate dropped to $lowest during the run (see range.json)"
echo "ok: the dashboard's success rate stayed at or above 0.99 over $points points (lowest $lowest)"

# The counters start from zero in a fresh stack, so their values are the totals of the run.
value() { # promql -> the value, or 0 when there is no series
  curl -fsS -G "$prometheus/api/v1/query" --data-urlencode "query=$1" | jq -r '.data.result[0].value[1] // "0"'
}
positive() { awk -v v="$1" 'BEGIN { exit !(v > 0) }'; }
second=$(value 'sum(llm_gateway_requests_total{provider="mock-anthropic",status="200"})')
positive "$second" || fail "the second provider answered nothing, so there was no failover"
echo "ok: the second provider answered $second requests"
fallbacks=$(value 'sum(llm_gateway_fallbacks_total)')
positive "$fallbacks" || fail "no request was counted as a fallback"
echo "ok: $fallbacks requests were counted as fallbacks"
opened=$(value 'sum(llm_gateway_circuit_breaker_transitions_total{provider="mock-openai",to="open"})')
positive "$opened" || fail "the circuit breaker of the first provider never opened"
echo "ok: the circuit breaker of the first provider opened $opened time(s)"
echo "failover ok"

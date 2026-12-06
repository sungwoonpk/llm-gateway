#!/bin/sh
# Checks a running examples/compose stack from the outside: the gateway answers, Prometheus scrapes it, Grafana has the
# provisioned dashboard and both datasources, and Tempo has the trace of a request the gateway just served.
#
#   scripts/check-stack.sh
set -eu

gateway=${GATEWAY_URL:-http://127.0.0.1:8080}
prometheus=${PROMETHEUS_URL:-http://127.0.0.1:9090}
grafana=${GRAFANA_URL:-http://127.0.0.1:3000}
tempo=${TEMPO_URL:-http://127.0.0.1:3200}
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

wait_for "the gateway answers" curl -fsS "$gateway/healthz"
wait_for "grafana is up" curl -fsS "$grafana/api/health"
wait_for "tempo is ready" curl -fsS "$tempo/ready"

# A request with a trace context of our own, so that the trace can be looked up by an id we chose.
trace=4bf92f3577b34da6a3ce929d0e0e4736
code=$(curl -s -D headers.txt -o answer.json -w '%{http_code}' "$gateway/v1/chat/completions" \
  -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
  -H "traceparent: 00-$trace-00f067aa0ba902b7-01" \
  -d '{"model":"smart","messages":[{"role":"user","content":"hello from the stack check"}]}')
[ "$code" = "200" ] || { cat answer.json; fail "the gateway answered $code"; }
grep -qi "^x-trace-id: $trace" headers.txt || fail "X-Trace-Id does not echo the caller's trace"
echo "ok: a request through the stack was answered, in trace $trace"

# Some traffic for the metrics, including a refusal and an unknown model.
sh "$(dirname "$0")/send-traffic.sh" 8 "$gateway" >/dev/null

has_series() { # promql
  curl -fsS -G "$prometheus/api/v1/query" --data-urlencode "query=$1" | grep -q '"result":\[{'
}
wait_for "prometheus scrapes the gateway" has_series 'up{job="llm-gateway"} == 1'
wait_for "requests are counted" has_series 'llm_gateway_requests_total{status="200"}'
wait_for "tokens are counted" has_series 'llm_gateway_tokens_total{direction="completion"}'
wait_for "cost is counted" has_series 'llm_gateway_cost_usd_total'
wait_for "latency is a histogram" has_series 'histogram_quantile(0.99, sum by (le) (rate(llm_gateway_request_duration_seconds_bucket[1m])))'
wait_for "breakers are reported" has_series 'llm_gateway_circuit_breaker_state{provider="mock-openai"} == 0'

# Grafana: provisioned from files, nothing clicked.
wait_for "the dashboard is provisioned" sh -c "curl -fsS '$grafana/api/dashboards/uid/llm-gateway' | grep -q '\"title\":\"LLM Gateway\"'"
# Grafana's health endpoint is not implemented for the Tempo datasource, so Tempo is checked below by asking for a trace
# through Grafana's own proxy to it.
wait_for "grafana reaches the prometheus datasource" sh -c "curl -fsS -u admin:admin '$grafana/api/datasources/uid/prometheus/health' | grep -q '\"status\":\"OK\"'"
# Every panel's first query, asked through Grafana's own datasource proxy, must succeed (an empty result is fine).
command -v jq >/dev/null || fail "jq is needed to read the dashboard"
queries=$(curl -fsS "$grafana/api/dashboards/uid/llm-gateway" | jq -r '.dashboard.panels[].targets[]?.expr' | sort -u)
[ -n "$queries" ] || fail "no queries found in the dashboard"
echo "$queries" | while IFS= read -r q; do
  curl -fsS -u admin:admin -G "$grafana/api/datasources/proxy/uid/prometheus/api/v1/query" --data-urlencode "query=$q" | grep -q '"status":"success"' \
    || fail "grafana's Prometheus could not run: $q"
done
echo "ok: every query of the dashboard runs"

# Tempo: the trace of our request, with the request span, the limiter check and the provider call, and no prompt.
has_trace() { curl -fsS "$tempo/api/traces/$trace" > trace.json && grep -q 'provider.call' trace.json; }
wait_for "tempo has the trace" has_trace
grep -q 'POST /v1/chat/completions' trace.json || fail "the request span is not in the trace"
grep -q 'limiter.admit' trace.json || fail "the limiter span is not in the trace"
if grep -q 'hello from the stack check' trace.json || grep -q "$key" trace.json; then fail "the trace contains the prompt or the key"; fi
echo "ok: the trace is in tempo, without the prompt"
wait_for "grafana reaches tempo through its datasource and finds the trace" sh -c "curl -fsS -u admin:admin '$grafana/api/datasources/proxy/uid/tempo/api/traces/$trace' | grep -q provider.call"
echo "stack ok"

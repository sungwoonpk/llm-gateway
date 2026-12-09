#!/bin/sh
# Sends requests through the gateway to a real model served by Ollama, which is free and runs on this machine: a plain
# request, a streamed one, a tool call, a fallback from a provider that is down to the model, and the usage report. It
# is the check that the mock providers cannot be: a real model, real tokens, a real stream.
#
# Needs bin/llm-gateway built, jq, and a running Ollama with the model pulled (ollama serve; ollama pull llama3.2).
# Not part of CI: the runner has no model. Run it by hand:
#
#   scripts/check-ollama.sh
set -eu

bin=${LLM_GATEWAY_BIN:-bin/llm-gateway}
ollama=${OLLAMA_URL:-http://127.0.0.1:11434}
model=${OLLAMA_MODEL:-llama3.2}
gw=127.0.0.1:18080
metrics=127.0.0.1:19464
mock=127.0.0.1:19001

work=$(mktemp -d)
pids=""
cleanup() {
  for p in $pids; do kill "$p" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT
fail() { echo "FAILED: $*"; for f in "$work"/*.log; do [ -f "$f" ] && { echo "--- $f"; tail -20 "$f"; }; done; exit 1; }

command -v jq >/dev/null || fail "jq is needed to read the answers"
[ -x "$bin" ] || fail "$bin is not built (make build)"
curl -fsS "$ollama/api/tags" > "$work/tags.json" 2>/dev/null || fail "no Ollama at $ollama (start it with: ollama serve)"
jq -e --arg m "$model" '.models[] | select(.name | startswith($m))' "$work/tags.json" >/dev/null \
  || fail "Ollama does not have $model (ollama pull $model)"
echo "ok: Ollama is up and has $model"

"$bin" keygen -id ollama-check > "$work/keygen.txt"
key=$(grep -o 'lgw-[0-9a-f]*' "$work/keygen.txt" | head -1)
hash=$(grep -o '"sha256": "[0-9a-f]*"' "$work/keygen.txt" | grep -o '[0-9a-f]\{64\}')

# "local" is the model alone. "backup" has a provider that answers 503 to everything in front of the model.
# "anthropic-style" reaches the same model through Ollama's own Anthropic-compatible endpoint, so that the translation
# to the Anthropic Messages API meets a real server (not Anthropic's).
cat > "$work/gateway.json" <<JSON
{
  "listen": "$gw",
  "observability": {"metrics_listen": "$metrics"},
  "providers": [
    {"name": "down", "base_url": "http://$mock/v1"},
    {"name": "ollama", "base_url": "$ollama/v1", "request_timeout": "180s"},
    {"name": "ollama-anthropic", "type": "anthropic", "base_url": "$ollama", "request_timeout": "180s"}
  ],
  "models": [
    {"alias": "local", "targets": [{"provider": "ollama", "model": "$model"}]},
    {"alias": "anthropic-style", "targets": [{"provider": "ollama-anthropic", "model": "$model"}]},
    {"alias": "backup", "targets": [{"provider": "down", "model": "m"}, {"provider": "ollama", "model": "$model"}]}
  ],
  "teams": [{"name": "check", "keys": [{"id": "ollama-check", "sha256": "$hash"}]}]
}
JSON

"$bin" mock -addr "$mock" -name down -faults '{"error_rate":1,"error_status":503}' 2> "$work/mock.log" &
pids="$pids $!"
"$bin" serve -config "$work/gateway.json" 2> "$work/gateway.log" &
pids="$pids $!"
i=0
until curl -fsS "http://$gw/healthz" >/dev/null 2>&1; do
  i=$((i + 1)); [ "$i" -lt 30 ] || fail "the gateway did not start"
  sleep 1
done

ask() { # body -> the answer in $work/answer.json, the headers in $work/headers.txt
  curl -sS --max-time 240 -D "$work/headers.txt" -o "$work/answer.json" "http://$gw/v1/chat/completions" \
    -H "Authorization: Bearer $key" -H 'Content-Type: application/json' -d "$1"
}
header() { grep -i "^$1:" "$work/headers.txt" | tr -d '\r' | cut -d' ' -f2-; }

# 1. A plain request. The first one also makes Ollama load the model, which can take a while.
ask '{"model":"local","temperature":0,"max_tokens":24,"messages":[{"role":"user","content":"Reply with the single word: pong"}]}'
grep -q ' 200' "$work/headers.txt" || fail "plain request: $(head -1 "$work/headers.txt") $(cat "$work/answer.json")"
text=$(jq -r '.choices[0].message.content' "$work/answer.json")
[ -n "$text" ] || fail "plain request: the answer has no text"
[ "$(header x-gateway-provider)" = ollama ] || fail "plain request: answered by $(header x-gateway-provider)"
jq -e '.usage.completion_tokens > 0 and .usage.prompt_tokens > 0' "$work/answer.json" >/dev/null || fail "plain request: no token counts"
echo "ok: plain request, the model said: $text ($(jq -r '.usage.prompt_tokens' "$work/answer.json") prompt and $(jq -r '.usage.completion_tokens' "$work/answer.json") completion tokens)"

# 2. A streamed request.
curl -sS -N --max-time 240 -o "$work/stream.txt" -w '%{time_starttransfer}' "http://$gw/v1/chat/completions" \
  -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
  -d '{"model":"local","stream":true,"max_tokens":40,"messages":[{"role":"user","content":"Count from one to five in words."}]}' > "$work/ttfb.txt"
tail -2 "$work/stream.txt" | grep -q '\[DONE\]' || fail "stream: it did not end with [DONE]"
chunks=$(grep -c '^data: {' "$work/stream.txt")
[ "$chunks" -ge 3 ] || fail "stream: only $chunks chunks"
streamed=$(grep '^data: {' "$work/stream.txt" | sed 's/^data: //' | jq -r '.choices[0].delta.content // empty' | tr -d '\n')
echo "ok: stream of $chunks chunks, first byte after $(cat "$work/ttfb.txt") s, the model said: $streamed"

# 3. A tool call. The model decides whether to call the tool, so a miss is reported, not failed.
ask '{"model":"local","temperature":0,"messages":[{"role":"user","content":"What is the weather in Seoul right now? Use the tool."}],"tools":[{"type":"function","function":{"name":"get_weather","description":"Current weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}'
grep -q ' 200' "$work/headers.txt" || fail "tool call: $(head -1 "$work/headers.txt") $(cat "$work/answer.json")"
if jq -e '.choices[0].message.tool_calls[0].function.name == "get_weather"' "$work/answer.json" >/dev/null; then
  echo "ok: the model called get_weather with $(jq -c '.choices[0].message.tool_calls[0].function.arguments' "$work/answer.json")"
else
  echo "note: the model answered in text and did not call the tool: $(jq -r '.choices[0].message.content' "$work/answer.json" | head -c 100)"
fi

# 4. The first provider answers 503 to everything, so the model has to take the request.
ask '{"model":"backup","temperature":0,"max_tokens":24,"messages":[{"role":"user","content":"Reply with the single word: pong"}]}'
grep -q ' 200' "$work/headers.txt" || fail "fallback: $(head -1 "$work/headers.txt") $(cat "$work/answer.json")"
[ "$(header x-gateway-provider)" = ollama ] || fail "fallback: answered by $(header x-gateway-provider)"
echo "ok: fallback from a provider that is down, answered by ollama after $(header x-gateway-attempts) calls"

# 5. The same model through the Anthropic protocol: the gateway translates the request to the Messages API and the answer
# back, for a plain request, a stream and a tool call.
ask '{"model":"anthropic-style","temperature":0,"max_tokens":24,"messages":[{"role":"user","content":"Reply with the single word: pong"}]}'
if grep -q ' 404' "$work/headers.txt" || grep -q 'not_found' "$work/answer.json"; then
  echo "note: this Ollama has no Anthropic-compatible endpoint, so the translation was not tried: $(head -c 120 "$work/answer.json")"
else
  grep -q ' 200' "$work/headers.txt" || fail "anthropic protocol, plain: $(head -1 "$work/headers.txt") $(cat "$work/answer.json")"
  [ "$(header x-gateway-provider)" = ollama-anthropic ] || fail "anthropic protocol: answered by $(header x-gateway-provider)"
  echo "ok: through the Anthropic protocol, plain: $(jq -r '.choices[0].message.content' "$work/answer.json") ($(jq -r '.usage.prompt_tokens' "$work/answer.json") prompt and $(jq -r '.usage.completion_tokens' "$work/answer.json") completion tokens)"
  curl -sS -N --max-time 240 -o "$work/stream.txt" "http://$gw/v1/chat/completions" \
    -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
    -d '{"model":"anthropic-style","stream":true,"max_tokens":40,"messages":[{"role":"user","content":"Count from one to five in words."}]}'
  tail -2 "$work/stream.txt" | grep -q '\[DONE\]' || fail "anthropic protocol, stream: it did not end with [DONE]: $(tail -c 300 "$work/stream.txt")"
  streamed=$(grep '^data: {' "$work/stream.txt" | sed 's/^data: //' | jq -r '.choices[0].delta.content // empty' | tr -d '\n')
  [ -n "$streamed" ] || fail "anthropic protocol, stream: no text"
  echo "ok: through the Anthropic protocol, stream: $streamed"
  ask '{"model":"anthropic-style","temperature":0,"messages":[{"role":"user","content":"What is the weather in Seoul right now? Use the tool."}],"tools":[{"type":"function","function":{"name":"get_weather","description":"Current weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}'
  grep -q ' 200' "$work/headers.txt" || fail "anthropic protocol, tool call: $(head -1 "$work/headers.txt") $(cat "$work/answer.json")"
  if jq -e '.choices[0].message.tool_calls[0].function.name == "get_weather"' "$work/answer.json" >/dev/null; then
    echo "ok: through the Anthropic protocol, the model called get_weather with $(jq -c '.choices[0].message.tool_calls[0].function.arguments' "$work/answer.json")"
  else
    echo "note: through the Anthropic protocol the model answered in text: $(jq -r '.choices[0].message.content' "$work/answer.json" | head -c 100)"
  fi
fi

# 6. The usage report has what the model really used.
"$bin" usage -addr "$metrics" -json > "$work/usage.json" || fail "usage report"
jq -e '.totals.requests >= 4 and .totals.completion_tokens > 0' "$work/usage.json" >/dev/null || fail "usage: $(cat "$work/usage.json")"
echo "ok: the usage report counts $(jq -r '.totals.requests' "$work/usage.json") requests and $(jq -r '.totals.completion_tokens' "$work/usage.json") completion tokens"
"$bin" usage -addr "$metrics" -by model

echo "ollama ok"

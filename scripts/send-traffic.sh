#!/bin/sh
# Sends a steady mix of requests to the gateway from examples/compose, so that the dashboard has something to show:
# plain and streamed requests, two teams, and now and then a request for a model that does not exist.
#
#   scripts/send-traffic.sh [seconds] [gateway-url]
set -eu

seconds=${1:-60}
url=${2:-http://127.0.0.1:8080}
search=lgw-compose-demo-key
interns=lgw-compose-interns-key

ask() { # key model stream
  curl -s -o /dev/null -w '%{http_code}' "$url/v1/chat/completions" \
    -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
    -d "{\"model\":\"$2\",\"stream\":$3,\"max_tokens\":60,\"messages\":[{\"role\":\"user\",\"content\":\"Tell me about request number $n\"}]}"
}

end=$(( $(date +%s) + seconds ))
n=0
ok=0; limited=0; failed=0
while [ "$(date +%s)" -lt "$end" ]; do
  n=$((n + 1))
  case $((n % 10)) in
    0) code=$(ask $interns cheap false) ;;
    1) code=$(ask $search smart true) ;;
    2) code=$(ask $search nope false) ;;
    *) code=$(ask $search smart false) ;;
  esac
  case $code in
    200) ok=$((ok + 1)) ;;
    429) limited=$((limited + 1)) ;;
    *) failed=$((failed + 1)) ;;
  esac
  sleep 0.1
done
echo "sent $n requests: $ok answered, $limited refused by a limit, $failed other (the unknown model counts here)"

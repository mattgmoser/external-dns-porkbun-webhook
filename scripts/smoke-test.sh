#!/usr/bin/env bash
set -euo pipefail

# Start the webhook and check what the Helm chart relies on: it runs without
# reaching Porkbun, answers its probes, offers the configured scope to
# ExternalDNS and stops cleanly. The credentials are dummies and the proxy leads
# nowhere, so nothing is ever sent to Porkbun.

usage() {
  echo "usage: $0 <binary> | --image <image reference>" >&2
  exit 2
}

api="127.0.0.1:${SMOKE_API_PORT:-18888}"
ops="127.0.0.1:${SMOKE_OPS_PORT:-18080}"
settings=(
  PORKBUN_API_KEY=dummy
  PORKBUN_SECRET_API_KEY=dummy
  PORKBUN_DOMAIN=example.com
  DOMAIN_FILTER=apps.example.com
  HTTPS_PROXY=http://127.0.0.1:9
)
work="$(mktemp -d)"
pid=''
container=''
cleanup() {
  if [[ -n "$pid" ]]; then kill -KILL "$pid" 2>/dev/null || true; fi
  if [[ -n "$container" ]]; then docker rm --force "$container" >/dev/null 2>&1 || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

show_log() {
  if [[ -n "$container" ]]; then docker logs "$container" >&2 || true; else cat "$work/log" >&2; fi
}
fail() {
  echo "smoke test: $1" >&2
  show_log
  exit 1
}

if [[ $# -eq 1 && "$1" != --* ]]; then
  env "${settings[@]}" WEBHOOK_LISTEN="$api" OPS_LISTEN="$ops" "$1" > "$work/log" 2>&1 &
  pid=$!
elif [[ $# -eq 2 && "$1" == --image ]]; then
  # The same restrictions as in the chart.
  options=(--detach --read-only --cap-drop ALL --security-opt no-new-privileges --memory 96m
    --publish "$api:8888" --publish "$ops:8080" --env WEBHOOK_LISTEN=0.0.0.0:8888)
  for setting in "${settings[@]}"; do options+=(--env "$setting"); done
  container="$(docker run "${options[@]}" "$2")"
else
  usage
fi

# status URL: the HTTP status, or 000 when nothing answers.
status() { curl --silent --output "$work/body" --max-time 5 --write-out '%{http_code}' "$1" || true; }

# The two servers start independently, so wait until both answer.
for _ in $(seq 1 50); do
  if [[ "$(status "http://$ops/healthz")" == 200 && "$(status "http://$api/")" == 200 ]]; then break; fi
  sleep 0.2
done
[[ "$(status "http://$ops/healthz")" == 200 ]] || fail '/healthz never answered 200'
[[ "$(status "http://$ops/readyz")" == 503 ]] || fail '/readyz must be 503 while Porkbun is unreachable'
[[ "$(status "http://$ops/metrics")" == 200 ]] || fail '/metrics did not answer 200'
grep -Fxq 'edns_porkbun_ready 0' "$work/body" || fail '/metrics does not report edns_porkbun_ready 0'

[[ "$(status "http://$api/")" == 200 ]] || fail 'the provider API did not answer 200'
[[ "$(jq -c '.include' "$work/body")" == '["apps.example.com"]' ]] ||
  fail "ExternalDNS would be offered the wrong scope: $(cat "$work/body")"

if [[ -n "$container" ]]; then
  docker stop --time 20 "$container" >/dev/null
  code="$(docker inspect --format '{{.State.ExitCode}}' "$container")"
else
  kill -TERM "$pid"
  code=0
  wait "$pid" || code=$?
  pid=''
fi
[[ "$code" == 0 ]] || fail "exit code $code after SIGTERM, want 0"
echo 'smoke test: passed'

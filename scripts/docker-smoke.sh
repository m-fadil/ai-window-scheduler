#!/usr/bin/env bash
# Run after docker build -t ai-window-scheduler:local . Requires Compose v2 and jq.
set -euo pipefail
cd "$(dirname "$0")/.."
command -v jq >/dev/null
project="awsched-smoke-$$-$RANDOM-$RANDOM"

# Inherit the image's health command, but shorten the interval for this test.
compose() {
  docker compose --env-file /dev/null -p "$project" -f compose.yaml -f - "$@" <<'YAML'
services:
  scheduler:
    network_mode: none
    restart: "no"
    healthcheck:
      interval: 1s
YAML
}

cleanup() {
  if (( $? != 0 )); then
    compose logs scheduler >&2 || true
  fi
  compose down --volumes
}
trap cleanup EXIT

cli() {
  compose exec -T scheduler awsched "$@"
}

start() {
  compose up -d --no-build --force-recreate --wait --wait-timeout 30
  docker inspect "$(compose ps -q scheduler)" | jq -e '
    .[0] | .Config.User == "1000:1000" and .HostConfig.NetworkMode == "none"
      and .State.Health.Status == "healthy"'
  cli healthcheck
  cli status --json | jq -e '.daemon == "running" and .accounts == []'
}

start
[[ $(cli --version) == 'awsched dev' ]]
cli config set --times 02:17 --tz UTC
cli config show --json | jq -e '.restart_required and .stored.times == "02:17" and .active.times != "02:17"'
# Recreate rather than just restarting: only the named volume should survive.
start
cli config show --json | jq -e '
  .restart_required == false and .active == .stored and .active.times == "02:17" and .active.tz == "UTC"'

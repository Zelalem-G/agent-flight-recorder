#!/usr/bin/env bash
# Runs the demo and checks what it promises. CI runs this; so can you.
# It starts and ends with "down -v", which deletes the demo's own recording.
set -euo pipefail
cd "$(dirname "$0")"

out="$(mktemp -d)"
finish() {
  code=$?
  if [ "$code" != 0 ]; then echo "FAILED. Logs:"; docker compose logs || true; fi
  docker compose down -v
  rm -r "$out"
  exit "$code"
}
trap finish EXIT
if [ -n "${GITHUB_ACTIONS:-}" ]; then
  trap 'echo "::error::check.sh, line $LINENO: $BASH_COMMAND"' ERR # shown on the run's page
fi
docker compose down -v
# On its own, because "run" prints the build to the same place as the agent's answer.
docker compose build
docker volume ls -q | sort > "$out/volumes"

echo "== record"
docker compose run --rm -T agent | tee "$out/live"
docker compose down # keeps the volume, and lets record end its session
docker volume ls -q | sort > "$out/volumes-after"

echo "== replay, offline"
docker compose run --rm -T agent-offline | tee "$out/offline"
docker compose stop replay
docker compose logs replay | tee "$out/log"

echo "== checks"
grep -q '^tool: get_weather(.*"temperature_c": 26.9' "$out/live"
grep -q '^answer: .*26.9' "$out/live"
diff "$out/live" "$out/offline"
echo "ok: both agents printed the same lines"

test "$(comm -13 "$out/volumes" "$out/volumes-after")" = afr-demo_afr-data
echo "ok: recording left one volume, afr-demo_afr-data"

grep -Eq 'hits: +4$' "$out/log"
grep -Eq 'misses: +0$' "$out/log"
grep -Eq 'unused: +0 of 4 recordings$' "$out/log"
test "$(docker inspect -f '{{.State.ExitCode}}' "$(docker compose ps -aq replay)")" = 0
echo "ok: 4 hits, 0 misses, exit code 0"

# The same attempt from both networks. It has to work from the normal one, or
# its failure on the offline one would prove nothing.
connect='import socket; socket.create_connection(("1.1.1.1", 443), 10)'
docker compose run --rm -T --no-deps --entrypoint python agent -c "$connect"
echo "ok: the default network reaches the internet"
if docker compose run --rm -T --no-deps --entrypoint python agent-offline -c "$connect" 2>"$out/error"; then
  echo "the offline network reached the internet"
  exit 1
fi
grep -q 'Network is unreachable' "$out/error"
echo "ok: the offline network does not (Network is unreachable)"

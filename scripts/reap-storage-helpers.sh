#!/bin/bash
# Removes leaked storage-measurement helper containers (obiente-storage-*) that
# never started. Works in small batches and backs off when the Docker API is
# slow, so the cleanup itself cannot overload the daemon.
#
# Tunables (environment): MIN_AGE_SEC, BATCH, MAX (0 = no limit), SLOW_MS, ABORT_MS.
set -u

MIN_AGE_SEC=${MIN_AGE_SEC:-900}
BATCH=${BATCH:-15}
MAX=${MAX:-0}
SLOW_MS=${SLOW_MS:-3000}
ABORT_MS=${ABORT_MS:-10000}

now=$(date +%s)

# Time a trivial exec in a long-lived container. This is the same code path
# container health checks use, so it is the latency that matters.
probe() {
  local c s e
  c=$(docker ps -q --filter name=obiente_redis | head -1)
  [ -z "$c" ] && { echo 0; return; }
  s=$(date +%s%3N)
  timeout 20 docker exec "$c" true >/dev/null 2>&1
  e=$(date +%s%3N)
  echo $((e - s))
}

mapfile -t ids < <(docker ps -aq --filter status=created --filter name=obiente-storage-)

removed=0
batch=()
for id in "${ids[@]}"; do
  created=$(docker inspect "$id" --format '{{.Created}}' 2>/dev/null) || continue
  age=$((now - $(date -d "$created" +%s)))
  [ "$age" -lt "$MIN_AGE_SEC" ] && continue
  batch+=("$id")
  if [ "${#batch[@]}" -ge "$BATCH" ]; then
    docker rm "${batch[@]}" >/dev/null 2>&1
    removed=$((removed + ${#batch[@]}))
    batch=()
    ms=$(probe)
    if [ "$ms" -ge "$ABORT_MS" ]; then
      echo "abort: docker exec took ${ms}ms after $removed removals"
      exit 2
    fi
    if [ "$ms" -ge "$SLOW_MS" ]; then sleep 30; else sleep 2; fi
    if [ "$MAX" -gt 0 ] && [ "$removed" -ge "$MAX" ]; then break; fi
  fi
done

if [ "${#batch[@]}" -gt 0 ]; then
  docker rm "${batch[@]}" >/dev/null 2>&1
  removed=$((removed + ${#batch[@]}))
fi

echo "removed $removed leaked helper containers"

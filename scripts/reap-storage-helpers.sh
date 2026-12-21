#!/bin/bash
# Removes leaked storage-measurement helper containers (obiente-storage-*):
# ones that never started or have exited, and ones left running by a
# measurement that timed out while the daemon was stalled. Works in small
# batches and backs off when the Docker API is slow, so the cleanup itself
# cannot overload the daemon.
#
# A helper that is not running is removed once it is MIN_AGE_SEC old. A running
# one may be a measurement in progress, so it has to be RUNNING_MIN_AGE_SEC old.
#
# Tunables (environment): MIN_AGE_SEC, RUNNING_MIN_AGE_SEC, BATCH, MAX (0 = no
# limit), SLOW_MS, ABORT_MS.
set -u

MIN_AGE_SEC=${MIN_AGE_SEC:-900}
RUNNING_MIN_AGE_SEC=${RUNNING_MIN_AGE_SEC:-3600}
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

mapfile -t ids < <(docker ps -aq --filter name=obiente-storage-)

removed=0
batch=()
for id in "${ids[@]}"; do
  info=$(docker inspect "$id" --format '{{.Created}} {{.State.Status}}' 2>/dev/null) || continue
  created=${info%% *}
  state=${info#* }
  age=$((now - $(date -d "$created" +%s)))
  case "$state" in
    created|exited|dead) required=$MIN_AGE_SEC ;;
    *) required=$RUNNING_MIN_AGE_SEC; [ "$required" -lt "$MIN_AGE_SEC" ] && required=$MIN_AGE_SEC ;;
  esac
  [ "$age" -lt "$required" ] && continue
  batch+=("$id")
  if [ "${#batch[@]}" -ge "$BATCH" ]; then
    docker rm -f "${batch[@]}" >/dev/null 2>&1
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
  docker rm -f "${batch[@]}" >/dev/null 2>&1
  removed=$((removed + ${#batch[@]}))
fi

echo "removed $removed leaked helper containers"

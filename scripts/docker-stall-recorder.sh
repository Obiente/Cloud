#!/bin/bash
# Watches Docker control-plane latency and records diagnostics when it stalls.
#
# Container health checks are `docker exec` calls. When the daemon cannot start
# an exec for several minutes, every health check on the node fails at once and
# Swarm restarts healthy containers. The journal rotates too quickly to explain
# such an event afterwards, so this captures the evidence while it happens.
#
# Runs as a long-lived systemd service (see install-node-safeguards.sh).
set -u

INTERVAL_SEC=${INTERVAL_SEC:-20}
PROBE_TIMEOUT_SEC=${PROBE_TIMEOUT_SEC:-25}
STALL_MS=${STALL_MS:-8000}
MIN_GAP_SEC=${MIN_GAP_SEC:-120}
OUT_DIR=${OUT_DIR:-/var/log/docker-stall}
KEEP=${KEEP:-60}
PROBE_FILTER=${PROBE_FILTER:-name=obiente_redis}

mkdir -p "$OUT_DIR"
last_capture=0

capture() {
  local ms=$1 dir dpid cpid
  dir="$OUT_DIR/$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$dir"
  echo "probe_latency_ms=$ms" > "$dir/summary.txt"
  date -u >> "$dir/summary.txt"
  uptime >> "$dir/summary.txt"

  for f in cpu io memory; do echo "$f: $(tr '\n' ' ' < /proc/pressure/$f)"; done > "$dir/pressure.txt" 2>&1
  free -m > "$dir/free.txt" 2>&1
  cat /proc/diskstats > "$dir/diskstats.txt" 2>&1
  top -b -n 1 -w 200 | head -60 > "$dir/top.txt" 2>&1
  ps -eo pid,ppid,stat,etimes,pcpu,rss,wchan:32,args --sort=-etimes \
    | grep -E 'runc|containerd|dockerd|docker ' | grep -v grep | head -200 > "$dir/runtime-procs.txt" 2>&1

  # Both daemons dump goroutine stacks on SIGUSR1 without interrupting work.
  dpid=$(pidof dockerd) && kill -USR1 "$dpid" 2>/dev/null
  cpid=$(pidof containerd) && kill -USR1 "$cpid" 2>/dev/null
  sleep 3
  cp -p /run/docker/goroutine-stacks-*.log "$dir/" 2>/dev/null && rm -f /run/docker/goroutine-stacks-*.log
  cp -p /tmp/containerd.*.stacks.log "$dir/" 2>/dev/null && rm -f /tmp/containerd.*.stacks.log

  {
    echo "containers_total=$(timeout 30 docker ps -aq 2>/dev/null | wc -l)"
    echo "containers_running=$(timeout 30 docker ps -q 2>/dev/null | wc -l)"
    echo "containers_created=$(timeout 30 docker ps -aq --filter status=created 2>/dev/null | wc -l)"
    echo "shims=$(pgrep -fc containerd-shim)"
    echo "netns=$(ls /run/docker/netns 2>/dev/null | wc -l)"
    ls -la /var/lib/containerd/io.containerd.metadata.v1.bolt/meta.db 2>/dev/null
  } > "$dir/counts.txt" 2>&1

  journalctl --since "-5 min" --no-pager -o short-iso 2>/dev/null \
    | grep -v 'hugetlb' | tail -3000 > "$dir/journal-tail.txt"

  # Unhealthy containers and their last probe outputs.
  timeout 30 docker ps --filter health=unhealthy --format '{{.Names}} {{.Status}}' > "$dir/unhealthy.txt" 2>&1

  logger -t docker-stall-recorder "docker probe latency ${ms}ms, diagnostics saved to $dir"

  # Keep the newest $KEEP captures.
  ls -1dt "$OUT_DIR"/*/ 2>/dev/null | tail -n +$((KEEP + 1)) | xargs -r rm -rf
}

while true; do
  # The probe is the container list plus an exec into the probe container. Both
  # are timed, so a list that hangs counts as a stall, while a node that simply
  # has no probe container answers quickly and is measured on the list alone.
  s=$(date +%s%3N)
  c=$(timeout "$PROBE_TIMEOUT_SEC" docker ps -q --filter "$PROBE_FILTER" 2>/dev/null | head -1)
  if [ -n "$c" ]; then
    timeout "$PROBE_TIMEOUT_SEC" docker exec "$c" true >/dev/null 2>&1
  fi
  e=$(date +%s%3N)
  ms=$((e - s))

  now=$(date +%s)
  if [ "$ms" -ge "$STALL_MS" ] && [ $((now - last_capture)) -ge "$MIN_GAP_SEC" ]; then
    capture "$ms"
    last_capture=$now
  fi
  sleep "$INTERVAL_SEC"
done

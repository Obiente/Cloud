#!/bin/bash
# Stops containers that keep running after Swarm gave up on their task.
#
# When the Docker API stalls, Swarm can time out stopping a task, mark it shut
# down and start a replacement, while the old container lives on. Such a
# container is no longer behind the service's load balancer, but it still runs
# the application: background jobs, queue consumers and bots run twice.
#
# A container is only stopped when its task has been shut down for GRACE_SEC,
# so a task that is still being stopped normally is left alone.
#
# Task state can only be read on a Swarm manager. On any other node, and
# whenever a task cannot be read for a reason other than Swarm having forgotten
# it, the container is left alone.
#
# Usage: reap-orphan-tasks.sh [--apply]   (without --apply it only reports)
# Tunables (environment): GRACE_SEC, STOP_TIMEOUT, MAX (0 = no limit).
set -u

GRACE_SEC=${GRACE_SEC:-900}
STOP_TIMEOUT=${STOP_TIMEOUT:-30}
MAX=${MAX:-25}
APPLY=0
[ "${1:-}" = "--apply" ] && APPLY=1

if [ "$(docker info --format '{{.Swarm.ControlAvailable}}' 2>/dev/null)" != "true" ]; then
  echo "this node is not a Swarm manager, so task state cannot be read; nothing checked"
  exit 0
fi

errors=$(mktemp)
trap 'rm -f "$errors"' EXIT

now=$(date +%s)
found=0
stopped=0

while read -r id; do
  [ -z "$id" ] && continue
  task=$(docker inspect "$id" --format '{{index .Config.Labels "com.docker.swarm.task.id"}}' 2>/dev/null) || continue
  [ -z "$task" ] && continue
  name=$(docker inspect "$id" --format '{{.Name}}' 2>/dev/null)

  if state=$(docker inspect --type task "$task" --format '{{.DesiredState}} {{.Status.Timestamp.Unix}}' 2>"$errors"); then
    desired=${state%% *}
    [ "$desired" = "running" ] && continue
    # ready/accepted/... are tasks that are still on their way up.
    case "$desired" in shutdown|remove) ;; *) continue ;; esac
    since=${state#* }
    case "$since" in ''|*[!0-9]*) continue ;; esac
  else
    # Only a task Swarm has verifiably forgotten counts as missing; then the
    # container's age stands in for the time of the shutdown. Any other failure
    # says nothing about the task.
    # Docker words this differently across versions.
    grep -Eqi "task $task not found|no such task: $task" "$errors" || continue
    desired=missing
    since=$(date -d "$(docker inspect "$id" --format '{{.State.StartedAt}}' 2>/dev/null)" +%s 2>/dev/null) || continue
  fi
  [ $((now - since)) -lt "$GRACE_SEC" ] && continue

  found=$((found + 1))
  if [ "$APPLY" -ne 1 ]; then
    echo "orphan: ${name#/} (task $desired for $((now - since))s)"
    continue
  fi
  if docker stop -t "$STOP_TIMEOUT" "$id" >/dev/null 2>&1; then
    stopped=$((stopped + 1))
    echo "stopped ${name#/} (task $desired for $((now - since))s)"
  else
    echo "could not stop ${name#/}"
  fi
  if [ "$MAX" -gt 0 ] && [ "$stopped" -ge "$MAX" ]; then break; fi
  sleep 2
done < <(docker ps -q --filter label=com.docker.swarm.task.id)

if [ "$APPLY" -eq 1 ]; then
  echo "stopped $stopped of $found orphaned task containers"
else
  echo "found $found orphaned task containers (run with --apply to stop them)"
fi

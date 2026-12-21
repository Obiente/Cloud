#!/bin/bash
# Restarts services whose running container has lost its overlay network address.
#
# After a Docker control-plane stall a task container can keep running while its
# endpoint on an overlay network is gone. Swarm still reports the task as
# running with its old address, the health check inside the container still
# passes, and nothing restarts it, but no other container can reach it: the
# reverse proxy answers 502 for the service until someone forces an update.
#
# The check runs on every node, because a container can only be inspected on
# the node it runs on. A manager restarts the affected service with a forced
# update. A worker cannot update services, so it kills the affected container
# and leaves it to Swarm to start a replacement task; the kill makes the task
# end with a failure, which every restart condition except "none" acts on.
#
# An endpoint counts as lost when an attached network has no address, or, on a
# manager, when a network the task is meant to be on is missing from the
# container altogether. A worker cannot read the task and only sees the former.
#
# A container counts only when it has been up for MIN_AGE_SEC and, where task
# state can be read, its task is still meant to run. When more than
# MAX_SERVICES are affected at once nothing is restarted, because that points
# at the node and needs a person.
#
# Usage: repair-lost-endpoints.sh [--apply]   (without --apply it only reports)
# Tunables (environment): MIN_AGE_SEC, MAX_SERVICES.
set -u

MIN_AGE_SEC=${MIN_AGE_SEC:-300}
MAX_SERVICES=${MAX_SERVICES:-5}
APPLY=0
[ "${1:-}" = "--apply" ] && APPLY=1

manager=0
[ "$(docker info --format '{{.Swarm.ControlAvailable}}' 2>/dev/null)" = "true" ] && manager=1

now=$(date +%s)
services=()
containers=()

while read -r id; do
  [ -z "$id" ] && continue
  info=$(docker inspect "$id" --format '{{.State.StartedAt}}|{{index .Config.Labels "com.docker.swarm.service.name"}}|{{index .Config.Labels "com.docker.swarm.task.id"}}|{{range $name, $net := .NetworkSettings.Networks}}{{$name}}={{$net.IPAddress}};{{end}}' 2>/dev/null) || continue
  IFS='|' read -r started service task networks <<<"$info"
  [ -z "$service" ] && continue

  started_at=$(date -d "$started" +%s 2>/dev/null) || continue
  [ $((now - started_at)) -lt "$MIN_AGE_SEC" ] && continue

  lost=""
  present=" "
  IFS=';' read -ra attached <<<"$networks"
  for entry in "${attached[@]}"; do
    [ -z "$entry" ] && continue
    network=${entry%%=*}
    address=${entry#*=}
    present="$present$network "
    # Host and none networking never carry an address.
    case "$network" in host|none) continue ;; esac
    case "$address" in ''|'invalid IP'|'<nil>') lost="$lost $network" ;; esac
  done

  # A container whose task was shut down is the orphan reaper's business. Only
  # a manager can read the task; a worker goes by the container alone.
  if [ "$manager" -eq 1 ]; then
    state=$(docker inspect --type task "$task" --format '{{.DesiredState}}|{{range .NetworksAttachments}}{{.Network.Spec.Name}};{{end}}' 2>/dev/null) || continue
    [ "${state%%|*}" = "running" ] || continue
    # Docker can drop a lost endpoint from the container's list entirely.
    IFS=';' read -ra expected <<<"${state#*|}"
    for network in "${expected[@]}"; do
      [ -z "$network" ] && continue
      case "$network" in host|none) continue ;; esac
      case "$present" in *" $network "*) ;; *) lost="$lost $network(missing)" ;; esac
    done
  fi
  [ -z "$lost" ] && continue

  echo "lost endpoint: $service (container ${id:0:12}, no address on$lost)"
  containers+=("$service $id")
  case " ${services[*]:-} " in *" $service "*) ;; *) services+=("$service") ;; esac
done < <(docker ps -q --filter label=com.docker.swarm.task.id)

count=${#services[@]}
if [ "$count" -eq 0 ]; then
  echo "no running task container has lost a network address"
  exit 0
fi
if [ "$APPLY" -ne 1 ]; then
  echo "found $count affected services (run with --apply to restart them)"
  exit 0
fi
if [ "$count" -gt "$MAX_SERVICES" ]; then
  echo "refusing to restart $count services at once (limit $MAX_SERVICES); check the node" >&2
  exit 1
fi

failed=0
if [ "$manager" -eq 1 ]; then
  for service in "${services[@]}"; do
    if docker service update --force --detach --quiet "$service" >/dev/null 2>&1; then
      echo "restarted $service"
    else
      echo "could not restart $service" >&2
      failed=1
    fi
    sleep 5
  done
else
  for entry in "${containers[@]}"; do
    service=${entry%% *}
    id=${entry#* }
    if docker kill "$id" >/dev/null 2>&1; then
      echo "killed container ${id:0:12} of $service so Swarm replaces its task"
    else
      echo "could not kill container ${id:0:12} of $service" >&2
      failed=1
    fi
    sleep 5
  done
fi
exit "$failed"

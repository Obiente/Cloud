#!/bin/bash
# Installs host-level safeguards on a Swarm node. Idempotent; run as root.
#
#   1. Journal retention large enough to investigate an incident the next day.
#   2. docker-stall-recorder: captures diagnostics when the Docker API stalls.
#   3. Hourly reaper for leaked storage-measurement helper containers.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
JOURNAL_MAX_USE=${JOURNAL_MAX_USE:-4G}

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root" >&2
  exit 1
fi

install -m 755 "$SCRIPT_DIR/docker-stall-recorder.sh" /usr/local/sbin/docker-stall-recorder
install -m 755 "$SCRIPT_DIR/reap-storage-helpers.sh" /usr/local/sbin/obiente-reap-helpers

mkdir -p /etc/systemd/journald.conf.d
cat > /etc/systemd/journald.conf.d/00-size-cap.conf <<EOF
[Journal]
SystemMaxUse=$JOURNAL_MAX_USE
SystemKeepFree=4G
MaxRetentionSec=1month
EOF

cat > /etc/systemd/system/docker-stall-recorder.service <<'EOF'
[Unit]
Description=Record diagnostics when the Docker control plane stalls
After=docker.service
Wants=docker.service

[Service]
ExecStart=/usr/local/sbin/docker-stall-recorder
Restart=always
RestartSec=10
Nice=-5
CPUQuota=20%
MemoryMax=256M

[Install]
WantedBy=multi-user.target
EOF

cat > /etc/systemd/system/obiente-reap-helpers.service <<'EOF'
[Unit]
Description=Remove leaked storage-measurement helper containers
After=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/obiente-reap-helpers
EOF

cat > /etc/systemd/system/obiente-reap-helpers.timer <<'EOF'
[Unit]
Description=Hourly cleanup of leaked storage-measurement helper containers

[Timer]
OnCalendar=hourly
RandomizedDelaySec=300
Persistent=true

[Install]
WantedBy=timers.target
EOF

systemctl daemon-reload
systemctl restart systemd-journald
systemctl enable --now docker-stall-recorder.service
systemctl restart docker-stall-recorder.service
systemctl enable --now obiente-reap-helpers.timer

echo "installed: journal cap $JOURNAL_MAX_USE, docker-stall-recorder, obiente-reap-helpers.timer"

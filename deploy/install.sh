#!/usr/bin/env bash
# Install acd, acvmm, acctl and the systemd units on this host. Safe to
# re-run: existing config, keys and tunnel token are kept, and so are running
# sandboxes (acd detaches from them and the new processes adopt them).
#
# acd runs as the unprivileged user agentcomp; acvmm, the only root part,
# runs the VMs and their network for it.
#
# Usage (from the repo, after `make build image`): sudo deploy/install.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ETC=/etc/agent-comp
DATA=/var/lib/agent-comp
USER_=agentcomp

[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
for f in bin/acd bin/acvmm bin/acctl; do
  [ -x "$REPO_ROOT/$f" ] || { echo "missing $f (make build)" >&2; exit 1; }
done
for f in $DATA/images/vmlinux $DATA/images/base.ext4; do
  [ -f "$f" ] || { echo "missing $f (make image)" >&2; exit 1; }
done

if ! id "$USER_" >/dev/null 2>&1; then
  useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$USER_"
  echo "created user $USER_"
fi

install -d -m 0755 "$ETC"
install -d -m 0711 "$DATA"
if [ ! -f "$ETC/acd.yaml" ]; then
  install -m 0644 "$REPO_ROOT/deploy/acd.example.yaml" "$ETC/acd.yaml"
  echo "installed $ETC/acd.yaml"
fi
if [ ! -f "$ETC/api-keys" ]; then
  install -m 0640 -g "$USER_" /dev/null "$ETC/api-keys"
  echo "created empty $ETC/api-keys; add keys with: sudo acctl keygen -append $ETC/api-keys NAME"
fi

# Stop acd first: it detaches from its sandboxes and leaves their VMs
# running, and the state it writes must be in place before the files change
# hands.
systemctl stop acd.service 2>/dev/null || true

install -m 0755 "$REPO_ROOT/bin/acd" "$REPO_ROOT/bin/acvmm" "$REPO_ROOT/bin/acctl" /usr/local/bin/

# acd reads the API keys through its group and owns its own state; acvmm
# shares the saved-VM directories with it (it sets their group on start).
chgrp "$USER_" "$ETC/api-keys"
chmod 0640 "$ETC/api-keys"
for d in state; do
  install -d -m 0750 -o "$USER_" -g "$USER_" "$DATA/$d"
  chown -R "$USER_:$USER_" "$DATA/$d"
done
# Metadata files acd writes next to saved VMs. The VM files themselves stay
# root's: acvmm reads them, and one is a link to a shared image.
for d in snapshots checkpoints golden; do
  [ -d "$DATA/$d" ] || continue
  find "$DATA/$d" -name meta.json -exec chown "$USER_:$USER_" {} +
  find "$DATA/$d" -mindepth 1 -type d -exec chown "root:$USER_" {} + -exec chmod 0770 {} +
done

install -m 0644 "$REPO_ROOT/deploy/acvmm.service" /etc/systemd/system/acvmm.service
install -m 0644 "$REPO_ROOT/deploy/acd.service" /etc/systemd/system/acd.service
tunnel_changed=0
cmp -s "$REPO_ROOT/deploy/agent-comp-tunnel.service" /etc/systemd/system/agent-comp-tunnel.service || tunnel_changed=1
install -m 0644 "$REPO_ROOT/deploy/agent-comp-tunnel.service" /etc/systemd/system/agent-comp-tunnel.service
systemctl daemon-reload
systemctl enable acvmm.service acd.service >/dev/null
# acvmm adopts the VMs acd left running, then acd adopts them from acvmm.
systemctl restart acvmm.service
systemctl start acd.service

if [ -f "$ETC/tunnel-token" ]; then
  chmod 0600 "$ETC/tunnel-token"
  systemctl enable agent-comp-tunnel.service >/dev/null
  # A tunnel restart drops every client connection for a few seconds;
  # only restart it when its unit changed or it is not running.
  if ! systemctl is-active --quiet agent-comp-tunnel.service || [ "$tunnel_changed" = 1 ]; then
    systemctl restart agent-comp-tunnel.service
  fi
else
  echo "no $ETC/tunnel-token yet; see docs/DEPLOY.md to create the tunnel"
fi

for _ in $(seq 1 100); do
  curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break
  sleep 0.2
done
systemctl --no-pager --lines=0 status acvmm.service acd.service
curl -fsS http://127.0.0.1:8080/healthz && echo

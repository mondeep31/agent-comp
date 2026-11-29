#!/usr/bin/env bash
# Install acd, acvmm, acctl and the systemd units on this host. Safe to
# re-run: existing config, keys and tunnel token are kept, and so are running
# sandboxes (acd detaches from them and the new processes adopt them).
#
# acd runs as the unprivileged user agentcomp; acvmm, the only root part,
# runs the VMs and their network for it.
#
# Usage (from the repo, after `make build image`): sudo deploy/install.sh
#
# INSTANCE=NAME installs a second, separate instance next to the service,
# for release checks: units acd-NAME and acvmm-NAME, binaries in
# /usr/local/lib/agent-comp/NAME, config /etc/agent-comp/NAME/acd.yaml (which
# must exist and give the instance its own port, data_dir under
# /var/lib/agent-comp/instances/NAME, socket under /run, uid range, cgroup
# and network instance), and no tunnel. The service is not touched.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
USER_=agentcomp
INSTANCE="${INSTANCE:-}"
if [ -n "$INSTANCE" ]; then
  case "$INSTANCE" in *[!a-z0-9]* | "") echo "INSTANCE must be lowercase letters and digits" >&2; exit 1 ;; esac
  ETC=/etc/agent-comp/$INSTANCE
  DATA=/var/lib/agent-comp/instances/$INSTANCE
  BINDIR=/usr/local/lib/agent-comp/$INSTANCE
  SUFFIX=-$INSTANCE
else
  ETC=/etc/agent-comp
  DATA=/var/lib/agent-comp
  BINDIR=/usr/local/bin
  SUFFIX=
fi
ACD=acd$SUFFIX.service
ACVMM=acvmm$SUFFIX.service

[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
for f in bin/acd bin/acvmm bin/acctl; do
  [ -x "$REPO_ROOT/$f" ] || { echo "missing $f (make build)" >&2; exit 1; }
done
for f in /var/lib/agent-comp/images/vmlinux /var/lib/agent-comp/images/base.ext4; do
  [ -f "$f" ] || { echo "missing $f (make image)" >&2; exit 1; }
done
if [ -n "$INSTANCE" ] && [ ! -f "$ETC/acd.yaml" ]; then
  echo "missing $ETC/acd.yaml for instance $INSTANCE" >&2
  exit 1
fi

if ! id "$USER_" >/dev/null 2>&1; then
  useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$USER_"
  echo "created user $USER_"
fi

install -d -m 0755 "$ETC"
install -d -m 0711 /var/lib/agent-comp
[ -z "$INSTANCE" ] || install -d -m 0711 /var/lib/agent-comp/instances "$DATA"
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
systemctl stop "$ACD" 2>/dev/null || true

install -d -m 0755 "$BINDIR"
install -m 0755 "$REPO_ROOT/bin/acd" "$REPO_ROOT/bin/acvmm" "$REPO_ROOT/bin/acctl" "$BINDIR/"

# acd reads the API keys through its group and owns its own state; acvmm
# shares the saved-VM directories with it (it sets their group on start).
chgrp "$USER_" "$ETC/api-keys"
chmod 0640 "$ETC/api-keys"
for d in state audit; do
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

# unit FILE: the shipped unit, renamed for an instance.
unit() {
  sed -e "s#/etc/agent-comp/acd.yaml#$ETC/acd.yaml#g" \
    -e "s#/usr/local/bin/#$BINDIR/#g" \
    -e "s#acvmm\.service#$ACVMM#g" \
    -e "s#^Description=\(.*\)#Description=\1${INSTANCE:+ [$INSTANCE]}#" \
    "$REPO_ROOT/deploy/$1"
}
unit acvmm.service >"/etc/systemd/system/$ACVMM"
unit acd.service >"/etc/systemd/system/$ACD"
chmod 0644 "/etc/systemd/system/$ACVMM" "/etc/systemd/system/$ACD"
tunnel_changed=0
if [ -z "$INSTANCE" ]; then
  cmp -s "$REPO_ROOT/deploy/agent-comp-tunnel.service" /etc/systemd/system/agent-comp-tunnel.service || tunnel_changed=1
  install -m 0644 "$REPO_ROOT/deploy/agent-comp-tunnel.service" /etc/systemd/system/agent-comp-tunnel.service
fi
systemctl daemon-reload
systemctl enable "$ACVMM" "$ACD" >/dev/null
# acvmm adopts the VMs acd left running, then acd adopts them from acvmm.
systemctl restart "$ACVMM"
systemctl start "$ACD"

if [ -z "$INSTANCE" ]; then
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
fi

listen=$(sed -n 's/^listen:[[:space:]]*\([^[:space:]#]*\).*/\1/p' "$ETC/acd.yaml" | head -1)
listen=${listen:-127.0.0.1:8080}
for _ in $(seq 1 150); do
  curl -fsS "http://$listen/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
systemctl --no-pager --lines=0 status "$ACVMM" "$ACD"
curl -fsS "http://$listen/healthz" && echo

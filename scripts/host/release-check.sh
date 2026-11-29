#!/usr/bin/env bash
# Check a release bundle on this host the way it will really run: installed
# with deploy/install.sh, under the shipped systemd units, as a separate
# instance ("rc") next to the live service, which is not touched.
#
# Every release is tagged only after this passes on its bundle.
#
# Usage: sudo scripts/host/release-check.sh agent-comp-vX.Y.Z-linux-amd64.tar.gz
# Optional: KEEP=1 leaves the instance installed for inspection;
# DESKTOP_IMAGE=path checks a new desktop image (default: the installed one).
set -uo pipefail

TARBALL="${1:?usage: release-check.sh BUNDLE.tar.gz}"
NAME=rc
PORT=18700
ETC=/etc/agent-comp/$NAME
DATA=/var/lib/agent-comp/instances/$NAME
SOCK=/run/agent-comp-$NAME/vmm.sock
BINDIR=/usr/local/lib/agent-comp/$NAME
ACD=acd-$NAME.service
ACVMM=acvmm-$NAME.service
IMAGES=/var/lib/agent-comp/images

[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
[ -f "$TARBALL" ] || { echo "no $TARBALL" >&2; exit 1; }

pass=0 fail=0
# Journal checks look only at this run, not at earlier runs of the instance.
STARTED=$(date "+%Y-%m-%d %H:%M:%S")
ok() { echo "PASS  $*"; pass=$((pass + 1)); }
bad() { echo "FAIL  $*"; fail=$((fail + 1)); }
check() { local what=$1; shift; if "$@" >/dev/null 2>&1; then ok "$what"; else bad "$what"; fi; }

WORK=$(mktemp -d)
teardown() {
  [ "${KEEP:-}" = 1 ] && { echo "kept instance $NAME (port $PORT)"; return; }
  sed -i 's/^  mode: .*/  mode: destroy/' "$ETC/acd.yaml" 2>/dev/null
  systemctl stop "$ACD" 2>/dev/null
  systemctl stop "$ACVMM" 2>/dev/null
  # acvmm leaves VMs running by design; whatever destroy did not stop goes.
  for c in /sys/fs/cgroup/agent-comp-$NAME/*/; do
    [ -d "$c" ] && echo 1 >"$c/cgroup.kill" 2>/dev/null
  done
  sleep 0.5
  for c in /sys/fs/cgroup/agent-comp-$NAME/*/; do [ -d "$c" ] && rmdir "$c" 2>/dev/null; done
  rmdir /sys/fs/cgroup/agent-comp-$NAME 2>/dev/null
  for n in $(ls /run/netns 2>/dev/null | grep "^ac$NAME-"); do ip netns del "$n"; done
  nft delete table inet agentcomp_$NAME 2>/dev/null
  systemctl disable "$ACD" "$ACVMM" >/dev/null 2>&1
  rm -f "/etc/systemd/system/$ACD" "/etc/systemd/system/$ACVMM"
  systemctl daemon-reload
  systemctl reset-failed "$ACD" "$ACVMM" 2>/dev/null
  rm -rf "$ETC" "$DATA" "$(dirname "$SOCK")" "$BINDIR" "$WORK"
  left=$(ls /sys/fs/cgroup | grep -c "^agent-comp-$NAME$")
  [ "$left" = 0 ] && ok "teardown left no cgroups" || bad "teardown left a cgroup"
}
trap 'teardown; echo; echo "$pass passed, $fail failed"; [ "$fail" = 0 ]' EXIT

echo "==> unpacking $TARBALL"
tar -xzf "$TARBALL" -C "$WORK" || { bad "unpack"; exit 1; }
BUNDLE=$(echo "$WORK"/agent-comp-*)

install -d -m 0755 "$ETC"
cat >"$ETC/acd.yaml" <<EOF
listen: 127.0.0.1:$PORT
metrics_listen: 127.0.0.1:$((PORT + 1))
data_dir: $DATA
firecracker:
  binary: /usr/local/bin/firecracker
  jailer_binary: /usr/local/bin/jailer
  chroot_base: $DATA/jail
  uid_base: 497000
  cgroup_parent: agent-comp-$NAME
images:
  - {name: base, kernel: $IMAGES/vmlinux, rootfs: $IMAGES/base.ext4}
  - name: desktop
    kernel: $IMAGES/vmlinux
    rootfs: ${DESKTOP_IMAGE:-$IMAGES/desktop.ext4}
    display: {width: 1280, height: 800}
    sandbox: {memory_mib: 1024}
    pool_size: 0
pool: {size: 1, refill_concurrency: 1}
network: {enabled: true, instance: $NAME, cidr: 10.207.0.0/24}
auth: {api_keys_file: $ETC/api-keys}
helper: {socket: $SOCK, user: agentcomp}
shutdown:
  mode: auto
  checkpoint_paused_after: 3s
EOF
chmod 0644 "$ETC/acd.yaml"
KEY=$("$BUNDLE/bin/acctl" keygen -append "$ETC/api-keys" check 2>/dev/null)

echo "==> install (instance $NAME)"
if INSTANCE=$NAME "$BUNDLE/deploy/install.sh" >"$WORK/install.log" 2>&1; then ok "install.sh"; else bad "install.sh"; tail -20 "$WORK/install.log"; exit 1; fi

export AC_URL=http://127.0.0.1:$PORT AC_API_KEY=$KEY
A=$BINDIR/acctl
up() { for _ in $(seq 1 300); do curl -fsS "$AC_URL/healthz" >/dev/null 2>&1 && return 0; sleep 0.2; done; return 1; }
check "acd healthy" up
version=$("$BUNDLE/bin/acd" -version)
[ "$("$BINDIR/acd" -version)" = "$version" ] && ok "installed binaries are $version" || bad "installed binaries are not $version"

P=$(systemctl show "$ACD" -p MainPID --value)
[ "$(ps -o user= -p "$P")" = agentcomp ] && ok "acd runs as agentcomp" || bad "acd runs as $(ps -o user= -p "$P")"
[ "$(awk '/CapEff/{print $2}' /proc/"$P"/status)" = 0000000000000000 ] && ok "acd has no capabilities" || bad "acd has capabilities"
for unit in acd acvmm; do
  cmp -s <(sed -e "s#/etc/agent-comp/acd.yaml#$ETC/acd.yaml#g" -e "s#/usr/local/bin/#$BINDIR/#g" -e "s#acvmm\.service#$ACVMM#g" -e "s#^Description=\(.*\)#Description=\1 [$NAME]#" "$BUNDLE/deploy/$unit.service") \
    "/etc/systemd/system/$unit-$NAME.service" && ok "$unit unit is the shipped one" || bad "$unit unit differs from the bundle"
done

echo "==> sandboxes"
id=$($A create -q) && ok "create" || bad "create"
$A sh "$id" 'echo kept > /root/f; setsid sh -c "i=0; while :; do i=\$((i+1)); echo \$i > /tmp/c; sleep 0.2; done" </dev/null >/dev/null 2>&1 &' && ok "exec" || bad "exec"
sleep 1
c() { $A sh "$id" 'cat /tmp/c' 2>/dev/null; }
[ "$(echo hi | $A exec "$id" -- tr a-z A-Z)" = HI ] && ok "WebSocket exec" || bad "WebSocket exec"
echo data >"$WORK/up"; $A put "$id" "$WORK/up" /root/up >/dev/null && [ "$($A cat "$id" /root/up)" = data ] && ok "file upload/download" || bad "files"
[ "$($A sh "$id" 'curl -s -o /dev/null -w %{http_code} --max-time 10 https://example.com/')" = 200 ] && ok "egress" || bad "egress"
for target in 169.254.169.254/80 10.0.0.1/22 192.168.1.1/80; do
  $A sh "$id" "timeout 3 bash -c 'exec 3<>/dev/tcp/$target'" >/dev/null 2>&1 && bad "reached $target" || ok "blocked $target"
done
snap=$($A snapshot "$id" | grep -o 'snap-[0-9a-f]*' | head -1)
fork=$($A create -q -from-snapshot "$snap")
[ "$($A sh "$fork" 'cat /root/f')" = kept ] && ok "snapshot and fork" || bad "snapshot and fork"
saved() { for _ in $(seq 30); do [ -d "$DATA/checkpoints/$1" ] && return 0; sleep 1; done; return 1; }
$A pause "$fork" >/dev/null && saved "$fork" && ok "paused sandbox saved to disk" || bad "paused sandbox not saved"
[ "$($A sh "$fork" 'echo up')" = up ] && ok "paused sandbox resumes on use" || bad "resume on use"
desk=$($A create -q -image desktop)
$A screenshot -o "$WORK/s.png" "$desk" >/dev/null && [ -s "$WORK/s.png" ] && ok "desktop screenshot" || bad "desktop screenshot"
$A computer "$desk" left_click '{"coordinate":[640,400]}' >/dev/null && ok "computer action" || bad "computer action"

echo "==> restarts"
alive() { # what, then a command that disrupts the service
  local what=$1; shift
  local a b
  a=$(c); "$@"; up; sleep 2; b=$(c)
  [ -n "$a" ] && [ -n "$b" ] && [ "$b" -gt "$a" ] && ok "$what keeps sandboxes running ($a -> $b)" || bad "$what ($a -> $b)"
}
kill9() { local pid; pid=$(systemctl show "$1" -p MainPID --value); kill -9 "$pid"; for _ in $(seq 1 100); do [ "$(systemctl show "$1" -p MainPID --value)" != "$pid" ] && break; sleep 0.1; done; }
alive "systemctl restart acd" systemctl restart "$ACD"
alive "systemctl restart acvmm" systemctl restart "$ACVMM"
alive "kill -9 acd" kill9 "$ACD"
alive "kill -9 acvmm" kill9 "$ACVMM"
alive "reinstall" env INSTANCE=$NAME "$BUNDLE/deploy/install.sh"
[ "$($A sh "$id" 'cat /root/f')" = kept ] && ok "files intact after restarts" || bad "files after restarts"
[ "$($A ls | wc -l)" = 3 ] && ok "all sandboxes listed" || bad "sandboxes: $($A ls | wc -l)"

echo "==> cleanup through the API"
$A rm "$id" "$fork" "$desk" >/dev/null && $A rm-snapshot "$snap" && [ "$($A ls | wc -l)" = 0 ] && ok "delete" || bad "delete"
errors=$(journalctl -u "$ACD" -u "$ACVMM" --since "$STARTED" -o cat | grep -c '"level":"ERROR"')
[ "$errors" = 0 ] && ok "no errors in the journal" || { bad "$errors errors in the journal"; journalctl -u "$ACD" -u "$ACVMM" --since "$STARTED" -o cat | grep '"level":"ERROR"' | cut -c1-200 | sort | uniq -c | head; }

echo "==> disk guard"
# Make the disk count as critically full by raising the thresholds above the
# real free space (nothing is filled), then lower them again.
M=http://127.0.0.1:$PORT
metric() { curl -fsS "http://127.0.0.1:$((PORT + 1))/metrics" | awk -v n="$1" '$1 == n {print $2}'; }
sb=$($A create -q)
free=$(metric agentcomp_disk_free_bytes)
[ "$(metric agentcomp_disk_level)" = 0 ] && [ -n "$free" ] && [ "$free" != 0 ] && ok "disk metrics exported ($free bytes free), level ok" || bad "disk metrics: level $(metric agentcomp_disk_level), free $free"
printf 'disk: {warn_free: 100TiB, reserve_free: 100TiB}\n' >>"$ETC/acd.yaml"
systemctl restart "$ACD"; up
[ "$(metric agentcomp_disk_level)" = 2 ] && ok "disk level critical" || bad "disk level $(metric agentcomp_disk_level)"
curl -fsS "$M/healthz" | grep -q '"disk":"critical"' && ok "healthz reports the disk" || bad "healthz: $(curl -fsS "$M/healthz")"
out=$($A snapshot "$sb" 2>&1) && bad "snapshot accepted on a full disk" || { echo "$out" | grep -q 429 && ok "snapshot refused (429)" || bad "snapshot refusal: $out"; }
$A create -q >/dev/null 2>&1 && bad "create accepted on a full disk" || ok "create refused"
[ "$($A sh "$sb" 'echo alive')" = alive ] && ok "existing sandbox still works" || bad "existing sandbox"
sed -i '/^disk: {warn_free: 100TiB/d' "$ETC/acd.yaml"
systemctl restart "$ACD"; up
[ "$(metric agentcomp_disk_level)" = 0 ] && ! curl -fsS "$M/healthz" | grep -q disk && ok "recovered" || bad "not recovered"
snap2=$($A snapshot "$sb" | grep -o 'snap-[0-9a-f]*' | head -1) && [ -n "$snap2" ] && ok "snapshot works again" || bad "snapshot after recovery"
$A rm "$sb" >/dev/null; $A rm-snapshot "$snap2" >/dev/null

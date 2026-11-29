#!/usr/bin/env bash
# Time acd restarts with many live sandboxes, without touching the running
# service.
#
# Starts a separate acd on loopback (own data dir, port, network instance,
# uid range and cgroup), fills it with N sandboxes, each with a file and a
# background counter, then for each checkpoint concurrency: SIGTERM, time
# the checkpoint, start acd again, time the restore, and check every sandbox
# (file, counter still advancing, egress, and the metadata address still
# blocked). Writes raw samples to OUTPUT_DIR/restarts.csv and a summary.
#
# Usage (from a checkout, after `make build`):
#   sudo TAG=dev-nested-comp-agents scripts/host/restart-bench.sh bench/results/2026-11-29-dev-restart
# Optional: COUNTS (default "8 16 30"), CONCURRENCY (default "1 2 4"),
# MEM_MIB (VM memory cap, default 8192), GUEST_MIB (base sandbox memory,
# default 128), DESKTOPS (1 GiB desktops added to each run, default 2),
# IMAGES (default /var/lib/agent-comp/images).
set -euo pipefail

OUT="${1:?usage: restart-bench.sh OUTPUT_DIR}"
TAG="${TAG:?set TAG, e.g. dev-nested-comp-agents}"
COUNTS="${COUNTS:-8 16 30}"
CONCURRENCY="${CONCURRENCY:-1 2 4}"
MEM_MIB="${MEM_MIB:-8192}"
GUEST_MIB="${GUEST_MIB:-128}"
DESKTOPS="${DESKTOPS:-2}"
IMAGES="${IMAGES:-/var/lib/agent-comp/images}"
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
BIN="$REPO/bin"
DATA=/var/lib/agent-comp-restart
PORT=18200
CGROUP=agent-comp-restart

[ "$(id -u)" -eq 0 ] || { echo "run as root (sudo)" >&2; exit 1; }
for b in acd acctl; do
  [ -x "$BIN/$b" ] || { echo "missing $BIN/$b: run make build" >&2; exit 1; }
done
[ "$DESKTOPS" -eq 0 ] || [ -e "$IMAGES/desktop.ext4" ] || { echo "no desktop image; set DESKTOPS=0" >&2; exit 1; }

rm -rf "$DATA"
install -d -m 0700 "$DATA"
mkdir -p "$OUT"
export AC_URL="http://127.0.0.1:$PORT"

write_config() { # concurrency
  cat >"$DATA/acd.yaml" <<EOF
listen: 127.0.0.1:$PORT
metrics_listen: 127.0.0.1:$((PORT + 1))
data_dir: $DATA/data
firecracker:
  binary: /usr/local/bin/firecracker
  jailer_binary: /usr/local/bin/jailer
  chroot_base: $DATA/jailer
  uid_base: 460000
  cgroup_parent: $CGROUP
  cgroup_memory_max_mib: $MEM_MIB
images:
  - name: base
    kernel: $IMAGES/vmlinux
    rootfs: $IMAGES/base.ext4
  - name: desktop
    kernel: $IMAGES/vmlinux
    rootfs: $IMAGES/desktop.ext4
    display: {width: 1280, height: 800}
    sandbox: {memory_mib: 1024}
    pool_size: 0
sandbox: {vcpu: 1, memory_mib: $GUEST_MIB, disk_mib: 2048, ttl: 2h, idle_timeout: 1h}
limits:
  max_sandboxes: 64
  max_sandboxes_per_key: 64
  max_committed_memory_mib: $((MEM_MIB - 512))
  requests_per_second: 1000
  request_burst: 1000
pool: {size: 0, refill_concurrency: 2}
network:
  enabled: true
  instance: r
  cidr: 10.203.0.0/16
auth:
  api_keys_file: $DATA/api-keys
# Run the VMs in this acd, as root, rather than through acvmm.
helper: {socket: ""}
shutdown:
  mode: checkpoint
  timeout: 15m
  concurrency: $1
EOF
}

AC_API_KEY=$("$BIN/acctl" keygen -append "$DATA/api-keys" bench 2>/dev/null)
export AC_API_KEY
acd_pid=""
start_acd() {
  "$BIN/acd" -config "$DATA/acd.yaml" >>"$DATA/acd.log" 2>&1 &
  acd_pid=$!
  for _ in $(seq 1 1200); do
    curl -fsS "$AC_URL/healthz" >/dev/null 2>&1 && return 0
    kill -0 "$acd_pid" 2>/dev/null || { tail -20 "$DATA/acd.log"; exit 1; }
    sleep 0.1
  done
  echo "acd did not start" >&2
  exit 1
}
stop_acd() {
  [ -n "$acd_pid" ] || return 0
  kill -TERM "$acd_pid" 2>/dev/null || true
  wait "$acd_pid" 2>/dev/null || true
  acd_pid=""
}
cleanup() {
  if [ -n "$acd_pid" ]; then
    # Destroy rather than checkpoint what is left.
    sed -i 's/mode: checkpoint/mode: destroy/' "$DATA/acd.yaml"
    stop_acd
  fi
  [ ! -d "$OUT" ] || cp "$DATA/acd.log" "$OUT/acd.log" 2>/dev/null || true
  nft delete table inet agentcomp_r 2>/dev/null || true
  rm -rf "$DATA"
}
trap cleanup EXIT

now() { date +%s.%N; }
since() { echo "$(now) - $1" | bc; }

counter="setsid sh -c 'i=0; while :; do i=\$((i+1)); echo \$i > /tmp/count; sleep 0.2; done' </dev/null >/dev/null 2>&1 &"

echo "count,desktops,guest_mib,concurrency,saved_mib,checkpoint_s,start_s,all_ok,failures" >"$OUT/restarts.csv"
for n in $COUNTS; do
  for conc in $CONCURRENCY; do
    write_config "$conc"
    start_acd
    ids=()
    for i in $(seq 1 "$n"); do ids+=("$("$BIN/acctl" create -q)"); done
    for i in $(seq 1 "$DESKTOPS"); do ids+=("$("$BIN/acctl" create -q -image desktop)"); done
    for id in "${ids[@]}"; do
      "$BIN/acctl" sh "$id" "echo $id > /work/marker; $counter" >/dev/null
    done
    sleep 1
    declare -A before=()
    for id in "${ids[@]}"; do before[$id]=$("$BIN/acctl" sh "$id" "cat /tmp/count"); done
    saved_mib=$(( n * GUEST_MIB + DESKTOPS * 1024 ))

    t0=$(now); stop_acd; ckpt=$(since "$t0")
    t0=$(now); start_acd; startup=$(since "$t0")

    failures=0
    for id in "${ids[@]}"; do
      out=$("$BIN/acctl" sh "$id" "cat /work/marker; cat /tmp/count; curl -s -o /dev/null -w '%{http_code}\\n' --max-time 10 https://example.com/; timeout 2 bash -c 'exec 3<>/dev/tcp/169.254.169.254/80' 2>/dev/null && echo LEAK || echo blocked" 2>&1 || true)
      read -r marker count code blocked <<<"$(echo "$out" | tr '\n' ' ')"
      if [ "$marker" != "$id" ] || [ -z "$count" ] || [ "$count" -le "${before[$id]}" ] || [ "$code" != 200 ] || [ "$blocked" != blocked ]; then
        failures=$((failures + 1))
        echo "  $id: marker=$marker count=${before[$id]}->$count egress=$code metadata=$blocked" >&2
      fi
    done
    unset before
    ok=$([ "$failures" -eq 0 ] && echo yes || echo no)
    echo "$n,$DESKTOPS,$GUEST_MIB,$conc,$saved_mib,$ckpt,$startup,$ok,$failures" | tee -a "$OUT/restarts.csv"

    # Destroy this run's sandboxes before the next one.
    for id in "${ids[@]}"; do "$BIN/acctl" rm "$id" >/dev/null; done
    sed -i 's/mode: checkpoint/mode: destroy/' "$DATA/acd.yaml"
    stop_acd
  done
done

{
  echo "# acd restart under load"
  echo
  echo "Host tag: \`$TAG\`. $(date -u +%Y-%m-%dT%H:%MZ). VMs capped at $MEM_MIB MiB (cgroup $CGROUP)."
  echo "Base sandboxes: 1 vCPU / $GUEST_MIB MiB; each run also has $DESKTOPS desktop(s) at 1 GiB. Networking on."
  echo "checkpoint_s is SIGTERM until acd exited (every sandbox saved); start_s is start until /healthz answers, which happens after every sandbox is restored."
  echo
  echo "| Sandboxes | Guest memory saved | Concurrency | Checkpoint | Start with restore | MiB/s saved | All restored and working |"
  echo "| ---: | ---: | ---: | ---: | ---: | ---: | --- |"
  tail -n +2 "$OUT/restarts.csv" | while IFS=, read -r n d g c mib ck st ok f; do
    printf '| %s + %s | %s MiB | %s | %.1f s | %.1f s | %.0f | %s |\n' "$n" "$d" "$mib" "$c" "$ck" "$st" "$(echo "$mib / $ck" | bc -l)" "$ok"
  done
} >"$OUT/summary.md"
cp "$DATA/acd.yaml" "$OUT/acd.yaml"
echo "==> $OUT/summary.md"

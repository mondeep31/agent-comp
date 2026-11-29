#!/usr/bin/env bash
# Benchmark agent-comp on this host without touching the running service.
#
# Starts a separate acd on loopback (own data dir, port, network range, uid
# range and cgroup) whose VMs are capped at MEM_MIB of host memory, runs
# acbench against it, then stops it and removes its state.
#
# Usage (from a checkout, after `make build`):
#   sudo TAG=dev-nested-comp-agents MEM_MIB=4096 scripts/host/bench.sh bench/results/2026-11-28-dev
# Optional: N (samples, default 500), SUITES (default: all), IMAGES (default
# /var/lib/agent-comp/images), BENCH_COMMIT (recorded commit, for checkouts
# without .git).
set -euo pipefail

OUT="${1:?usage: bench.sh OUTPUT_DIR}"
TAG="${TAG:?set TAG, e.g. dev-nested-comp-agents}"
MEM_MIB="${MEM_MIB:-4096}"
N="${N:-500}"
SUITES="${SUITES:-create,exec,files,fork,parallel,density,desktop,docker}"
IMAGES="${IMAGES:-/var/lib/agent-comp/images}"
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
BIN="$REPO/bin"
DATA=/var/lib/agent-comp-bench
PORT=18100
CGROUP=agent-comp-bench

[ "$(id -u)" -eq 0 ] || { echo "run as root (sudo)" >&2; exit 1; }
for b in acd acctl acbench; do
  [ -x "$BIN/$b" ] || { echo "missing $BIN/$b: run make build" >&2; exit 1; }
done
[ -e /dev/kvm ] || { echo "no /dev/kvm" >&2; exit 1; }

# Guest memory the VMs may commit: everything under the cap but headroom for
# the warm pools (about 30 MiB each while paused).
COMMIT_MIB=$((MEM_MIB - 512))
images_yaml="  - name: base
    kernel: $IMAGES/vmlinux
    rootfs: $IMAGES/base.ext4"
if [ -e "$IMAGES/desktop.ext4" ]; then
  images_yaml="$images_yaml
  - name: desktop
    kernel: $IMAGES/vmlinux
    rootfs: $IMAGES/desktop.ext4
    display: {width: 1280, height: 800}
    sandbox: {memory_mib: 1024}
    pool_size: 1"
fi

rm -rf "$DATA"
install -d -m 0700 "$DATA"
cat >"$DATA/acd.yaml" <<EOF
listen: 127.0.0.1:$PORT
metrics_listen: 127.0.0.1:$((PORT + 1))
data_dir: $DATA/data
firecracker:
  binary: /usr/local/bin/firecracker
  jailer_binary: /usr/local/bin/jailer
  chroot_base: $DATA/jailer
  uid_base: 450000
  cgroup_parent: $CGROUP
  cgroup_memory_max_mib: $MEM_MIB
images:
$images_yaml
sandbox: {vcpu: 1, memory_mib: 256, disk_mib: 2048, ttl: 1h, idle_timeout: 15m}
limits:
  max_sandboxes: 64
  max_sandboxes_per_key: 64
  max_snapshots_per_key: 8
  max_committed_memory_mib: $COMMIT_MIB
  requests_per_second: 1000
  request_burst: 1000
pool: {size: 4, refill_concurrency: 2}
network:
  enabled: true
  instance: b
  cidr: 10.201.0.0/16
auth:
  api_keys_file: $DATA/api-keys
# Run the VMs in this acd, as root, rather than through acvmm.
helper: {socket: ""}
EOF
key=$("$BIN/acctl" keygen -append "$DATA/api-keys" bench 2>/dev/null)

"$BIN/acd" -config "$DATA/acd.yaml" >"$DATA/acd.log" 2>&1 &
acd_pid=$!
stop() {
  kill "$acd_pid" 2>/dev/null || true
  wait "$acd_pid" 2>/dev/null || true
  # Keep the log with the results; remove everything else, including the
  # instance's nftables table, which acd leaves in place.
  [ ! -d "$OUT" ] || cp "$DATA/acd.log" "$OUT/acd.log" 2>/dev/null || true
  nft delete table inet agentcomp_b 2>/dev/null || true
  rm -rf "$DATA"
}
trap stop EXIT

echo "==> waiting for the bench acd (golden snapshots are built on first start)"
for _ in $(seq 1 600); do
  if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then break; fi
  kill -0 "$acd_pid" 2>/dev/null || { tail -20 "$DATA/acd.log"; exit 1; }
  sleep 0.5
done
# Let the warm pools fill before measuring.
sleep 20

mkdir -p "$OUT"
echo "==> acbench -> $OUT (VMs capped at $MEM_MIB MiB)"
BENCH_COMMIT="${BENCH_COMMIT:-}" AC_URL="http://127.0.0.1:$PORT" AC_API_KEY="$key" "$BIN/acbench" \
  -tag "$TAG" -out "$OUT" -n "$N" -suites "$SUITES" \
  -cgroup "/sys/fs/cgroup/$CGROUP" -density-max $(((COMMIT_MIB) / 256 - 1))
cp "$DATA/acd.yaml" "$OUT/acd.yaml"
echo "memory cap: $MEM_MIB MiB (cgroup $CGROUP), committed guest memory limit: $COMMIT_MIB MiB" >"$OUT/limits.txt"
echo "==> done: $OUT/summary.md"

# Benchmarks

Every result is tagged with the host it ran on. `dev-nested-*` numbers come from a KVM guest running Firecracker under nested virtualization and are not representative of bare metal.

## Host baseline (Step 0)

Script: `scripts/host/smoke-boot.sh`. Guest: Firecracker CI kernel 6.1.141 with the Ubuntu 24.04 CI rootfs, 1 vCPU, 256 MiB, read-only root, a trivial `/bin/sh` init.

| Host tag | Firecracker | Cold boot to userspace | Snapshot create (full, 256 MiB) | Snapshot load API | Restore to guest output |
| --- | --- | --- | --- | --- | --- |
| dev-nested-comp-agents | v1.17.0 | 1015-1073 ms | 439-465 ms | 19-24 ms | 69-71 ms |

Host: Ubuntu 24.04.5, kernel 6.8.0-106, 4 vCPU (VT-x, nested), 15 GiB RAM, ext4. Three runs on 2026-11-03.

Takeaways:

- Snapshot restore is about 15x faster than a cold boot, even nested. Golden snapshots are the default create path.
- Most of the restore time after the load API returns is lazy page faulting of the file-backed memory; a warm pool of pre-restored, paused VMs removes it from the request path.

## Golden snapshots and warm pool

Test: `make integration PKG=./internal/pool/ RUN=TestGoldenAndPool` (needs `make build-agentd`). Guest: CI kernel and rootfs with agentd as init, 1 vCPU, 256 MiB, 1 GiB overlay disk. "Configured" means the host has received agentd's reply to `Configure` (hostname, clock, entropy), which is the moment a sandbox is usable.

| Host tag | Path | Result |
| --- | --- | --- |
| dev-nested-comp-agents | Golden build (cold boot, agentd ready, sync, snapshot) | 3.3-3.4 s, once per (image, shape) |
| dev-nested-comp-agents | Golden reuse from disk (fingerprint check) | 0.5 ms |
| dev-nested-comp-agents | Warm acquire (resume prewarmed VM) to configured | p50 9.7 ms, max 11.8 ms (n=8) |
| dev-nested-comp-agents | On-demand restore to configured | p50 80 ms, max 84 ms (n=5) |
| dev-nested-comp-agents | 6 parallel on-demand restores to configured | p50 133 ms, wall 140 ms |

Run on 2026-11-03.

Takeaways:

- After restore, agentd's first reply took about 45 ms and each later request about 3-4 ms, while a bare vsock connect took 0.8 ms. `idle=poll` in the guest changed nothing, so the cost is first-touch page faults on file-backed guest memory, which are expensive under nested EPT.
- The pool therefore prewarms: refills restore a VM running, wait for one agentd reply, then pause it. That moved warm acquires from p50 54 ms to p50 9.7 ms. The rest is mostly the per-request fault cost and should shrink on bare metal.
- On-demand restores stay under 100 ms one at a time and scale to 6 in parallel at 140 ms wall on 4 vCPUs.

## Networking

Test: `make integration PKG=./internal/network/`. Each VM gets a network namespace, veth pair, tap and nftables rules (see `internal/network`).

| Host tag | Path | Result |
| --- | --- | --- |
| dev-nested-comp-agents | On-demand restore with network to agent ready | 145-154 ms |

Namespace setup (two `ip -batch` calls, sysctls, one `nft -f`) adds about 70 ms to an on-demand restore. Warm pool VMs are attached before they are pooled, so warm acquires do not pay it.

The dev host's upstream network drops all traffic to 1.1.1.1, so default resolvers are 8.8.8.8 and 1.0.0.1 and agentd writes `options timeout:2 attempts:2` to resolv.conf.

## API end to end

Test: `make integration PKG=./internal/daemon/ RUN=TestEndToEnd`. The full acd stack (pool of 2, no network) runs behind the HTTP API on loopback, measured with `-race`.

| Host tag | Path | Result |
| --- | --- | --- |
| dev-nested-comp-agents | First create, including the golden build | 3.4 s |
| dev-nested-comp-agents | Warm `POST /v1/sandboxes` until the response arrives (agentd configured) | 22-35 ms |
| dev-nested-comp-agents | Fork from a user snapshot (`from_snapshot`) | 98 ms |

### Deployed service and tunnel

acd as the systemd unit with the Ubuntu 24.04 base image, networking and a
pool of 4, measured with `scripts/host/smoke-api.sh` and `acctl`. "Server"
is the `startup_ms` acd reports; "client" is the round trip of
`POST /v1/sandboxes` seen by curl.

| Host tag | Path | Result |
| --- | --- | --- |
| dev-nested-comp-agents | Warm create, server, pool VM paused for 3+ min (before the fix below) | 170-189 ms |
| dev-nested-comp-agents | Warm create, server, pool VM paused for 3+ min (after) | 37-44 ms |
| dev-nested-comp-agents | Warm create, client, through a Cloudflare quick tunnel (edge bom06) from the host | 578 ms |
| dev-nested-comp-agents | Silent 130 s WebSocket exec through the tunnel | survives |

Pooled VMs that had been paused for minutes were 4-5x slower to hand out
than fresh ones. On resume the guest kernel saw the clock jump, reported a
"workqueue lockup" and printed about 30 lines over the emulated serial
console. The default boot args now disable the soft-lockup, workqueue and RCU
stall watchdogs and set `quiet loglevel=3`.

Most of the tunnel round trip is the path from the host to the Cloudflare
edge and back (twice, since the client also ran on the host); an agent
calling from elsewhere pays one leg to its nearest edge plus the
edge-to-host leg.

## Desktop images

The `desktop` image (`make image-desktop`): Debian trixie, Xvfb at
1280x800, openbox and Chromium running as the `agent` user, 1 vCPU and
1024 MiB. Screenshots and input go through agentd's native X11 client
(x11rb and XTEST, in-process PNG and JPEG encoding). Measured on 2026-11-28
with `TestDesktopImage` and `TestDesktopDensity` (full acd stack, no
network, `-race`) and `make test-rust-x11`.

| Host tag | Path | Result |
| --- | --- | --- |
| dev-nested-comp-agents | Golden build: cold boot, Chromium up, screen settled, 1 GiB snapshot | 14-15.5 s, once per shape |
| dev-nested-comp-agents | Warm `POST /v1/sandboxes`, pool of 3 | 108-145 ms |
| dev-nested-comp-agents | Warm create while the pool refills (CPU contention) | 1.6-2.3 s |
| dev-nested-comp-agents | First screenshot after a warm create | 0.34-0.65 s |
| dev-nested-comp-agents | Screenshot over the API, JPEG 1280x800 (~30 KB) | 75-450 ms, typically ~250 ms |
| dev-nested-comp-agents | Screenshot over the API, PNG 1280x800 (~30 KB) | 97-800 ms |
| dev-nested-comp-agents | `left_click`, `key`, `scroll`, `cursor_position` | 6-28 ms |
| dev-nested-comp-agents | `type` of 13 characters with Unicode (ö, €) | 94-137 ms |
| dev-nested-comp-agents | Keystroke to pixels in Chromium's address bar, deployed acd, first / later keystrokes | ~0.5 s / 130-180 ms |
| dev-nested-comp-agents | Screenshot of a paused desktop (auto-resume included) | 75 ms |
| dev-nested-comp-agents | Fork a desktop from a user snapshot | 578 ms |
| dev-nested-comp-agents | Live view: WebSocket to RFB ServerInit, first viewer (starts x11vnc in the guest) | 290 ms (one run, `TestDesktopImage`) |
| dev-nested-comp-agents | Host memory per desktop, idle in the pool (private / RSS) | ~26 / ~125 MiB |
| dev-nested-comp-agents | Host memory per desktop in use (private / RSS) | ~82-86 / ~290-315 MiB |

Takeaways:

- A desktop clone shares Chromium's pages with the golden snapshot through
  the page cache: an idle pooled desktop costs ~26 MiB of private memory,
  one that has taken screenshots and input ~85 MiB. The guest itself uses
  ~325 MiB of its 1 GiB.
- Screenshot latency is dominated by nested-virtualization page faults and
  vsock round trips, not encoding: the same capture under Xvfb on the host
  takes a few ms. JPEG is the better default for agents.
- A fresh Chromium takes 1-2 s to show its first keystrokes. The image's
  ready probe now types into the address bar once before the golden
  snapshot and pool prewarm moves the pointer and taps Shift, which brings
  the first keystroke down to about 0.5 s.
- Warm creates are slower than headless ones (108-145 ms vs 22-35 ms)
  because acquiring a desktop also resumes Chromium's threads. Creates that
  land while the pool restores replacements wait for CPU on the 4 vCPU host.

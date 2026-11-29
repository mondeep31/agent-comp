# Changelog

## Unreleased

## v0.5.0 (2026-11-29)

- **Changed:** `acctl ui` is redesigned as a dark workspace. Each computer sits in a frame with a dock for three apps: **Screen** (the agent's browser), a new **Terminal** (your own interactive shell in the computer, through xterm.js and a pseudo-terminal in the guest) and a new **Files** browser with text and image previews. Under the screen, a **Watching / Take control / Return control** pill replaces the separate Live and control buttons. Vendors xterm.js 5.5.0 (MIT).

## v0.4.1 (2026-11-29)

- **Added:** a disk-space guard for `data_dir`. Below `disk.warn_free` (10 GiB) acd logs a warning; below `disk.reserve_free` (4 GiB) it refuses new sandboxes and snapshots (429) so the rest goes to saving existing sandboxes. `agentcomp_disk_free_bytes`, `_total_bytes` and `_level` are exported, and `/healthz` reports a low or critical disk. The release check exercises it.

## v0.4.0 (2026-11-29)

- **Added:** a per-key audit log (`data_dir/audit`, `GET /v1/audit`, `acctl audit`): every mutating action with its key, resource, outcome and request ID, kept across restarts for `audit.retention` (default 90 days). Commands are recorded as length and hash, never text.
- **Added:** per-key egress allowlists (`egress.keys.NAME.allow`): a listed key's sandboxes resolve only the named hosts and domains through a resolver in their namespace, and reach only the addresses it answered with.
- **Added:** desktop clones replace the browser renderer carried in the golden snapshot when they take their identity, so pages no longer share JavaScript RNG state (`Math.random`) across clones. A KVM test checks that the guest kernel reseeds its RNG at restore (VMGenID).

- **Added:** `scripts/host/release-check.sh` (`make release-check`) installs a release bundle with its own `install.sh` as a separate instance under the real systemd units and checks it end to end, including restarts and `kill -9` of both processes; releases are tagged only after it passes. `install.sh` gained `INSTANCE=NAME` for such side-by-side instances.

## v0.3.2 (2026-11-29)

- **Fixed:** `acvmm.service` set `RestrictSUIDSGID=yes`, whose seccomp filter makes `openat2` fail with ENOSYS under systemd 255, so acvmm could not open saved VMs: golden snapshots never rebuilt and new sandboxes failed until the unit was fixed. The option is removed, and acvmm now checks at startup that `openat2` works and refuses to start otherwise. Found on the live server after the v0.3.1 upgrade; the pre-release tests ran acvmm under a reduced set of unit options.

## v0.3.1 (2026-11-29)

- **Fixed:** acvmm created its socket directory with the unit's `UMask=0077`, so the unprivileged acd could not reach the socket and the v0.3.0 upgrade left the API down until the directory's mode was fixed by hand (running sandboxes were not affected and were adopted once acd connected). acvmm now sets the directory to `0750` explicitly. The test instances that passed before the release ran acvmm without the unit's umask.

## v0.3.0 (2026-11-29)

- **Added:** acd runs without privileges. A small root helper, `acvmm` (`acvmm.service`), runs the VMs and their networks and serves acd over a unix socket (`helper.socket`, default `/run/agent-comp/vmm.sock`); acd runs as the system user `agentcomp` with no capabilities. acvmm accepts only VM lifecycle operations from acd (or root), derives every path itself, opens saved VMs without following links and passes vsock connections to acd as file descriptors. Either process can restart or crash without stopping sandboxes. `deploy/install.sh` creates the user, fixes ownership and installs both units. Set `helper.socket: ""` to keep the old all-in-one acd.
- **Fixed:** an adopted paused sandbox's save on disk was restored over its running VM at the next start, killing it.

## v0.2.1 (2026-11-29)

- **Fixed:** with the v0.2.0 systemd unit, acd could not take over its sandboxes' network namespaces after a restart (re-pinning a namespace reads `/proc/PID/ns/net` of the VMM, which runs as its own uid and needs `CAP_SYS_PTRACE`), so a restart stopped them instead of adopting them. The unit now grants it; acd never attaches to processes. The KVM tests run as root without the unit's limits, which is why they passed; the live server caught it. Reinstall the unit (`deploy/install.sh`).

## v0.2.0 (2026-11-29)

- **Added:** sandboxes keep running when acd restarts or crashes. Firecracker now runs in its own PID namespace, detached from acd and tracked by pidfd, and acd keeps a state file per sandbox; the next acd adopts every VM that is still running (after checking its pid, start time, uid and cgroup), with its network namespace, under the same id and state. Nothing in the guest pauses and its connections stay open. `shutdown.mode: auto` (the new default) does this on a restart and saves sandboxes to disk when the host is shutting down; `detach`, `checkpoint` and `destroy` force one behaviour.
- **Changed:** VM consoles go to `console.log` in each jail directory (capped at 1 MiB) instead of a pipe into acd. Drivers create and place VM disks themselves (`vmm.VM.Save` writes a whole saved VM).
- **Fixed:** a `chroot_base` long enough to push socket paths past 107 bytes made every VM time out at start; it now fails with a clear error.

## v0.1.5 (2026-11-29)

- **Fixed:** VMs left running after acd crashed or was killed with `kill -9`. Firecracker's parent-death signal is cleared when jailer drops to the VM's uid, so the VMMs outlived acd, holding memory until the host rebooted. On start, acd now kills every VM in its cgroup tree with `cgroup.kill`, and stopping a VM also kills anything left in its cgroup. Found while checking v0.1.4's crash recovery on the live server.

## v0.1.4 (2026-11-29)

- **Added:** a sandbox that stays paused for `shutdown.checkpoint_paused_after` (default 1m) is saved to disk with its VM kept, so a crash, `kill -9` or host reboot brings it back paused. Resuming drops the save. A clean shutdown reuses it instead of saving the sandbox again.
- **Tests:** the restart integration test runs with networking on and checks egress and the deny rules after restore; network tests remove their nftables tables. `scripts/host/restart-bench.sh` times restarts with many live sandboxes.

## v0.1.3 (2026-11-29)

- **Added:** `acctl keys` lists API keys by name and a short ID (a digest prefix), and `acctl revoke -id ID` or `-name NAME -all` removes them. A name may now have several keys, so keys rotate without downtime. `acctl keygen -o FILE` writes the new token to a root-only file instead of stdout.
- **Added:** when a name's last key is revoked, the next key reload (or start) stops its sandboxes with `stop_reason: "api key revoked"` and deletes its snapshots.
- **Docs:** issuing, rotating and revoking keys, and checking Cloudflare's Browser Integrity Check.

## v0.1.2 (2026-11-29)

- **Added:** sandboxes survive an acd restart. On SIGTERM acd checkpoints every running or paused sandbox to `data_dir/checkpoints` and restores it on the next start with the same id, state, files, memory, processes and activity log (`shutdown.mode: checkpoint`, the default; `destroy` keeps the old behaviour). In-flight requests and connections drop; a crash or host reboot still loses running sandboxes.
- **Added:** user snapshots are kept on disk and survive restarts. Snapshots written by a different Firecracker binary are dropped with a warning.
- **Fixed:** a fork of a sandbox that had used the network lost egress for about 30 seconds, because each sandbox's gateway had a random MAC address that the restored guest's ARP cache did not match.
- **Changed:** the systemd unit's `TimeoutStopSec` is 150 s, to leave time for checkpoints.

## v0.1.1 (2026-11-29)

- **Fixed:** `GET /v1/snapshots` returns `[]` instead of `null` when a key has no snapshots.
- **Added:** `scripts/test/client-e2e.sh`, an end-to-end test of one `acctl` binary against a live server (CLI, snapshot and fork, desktop actions, MCP over stdio, `acctl ui`), for macOS and Linux.
- **Added:** a CI job on native Linux arm64 that runs the client-side test suites and checks the released `acctl`.
- **Docs:** Cloudflare's Browser Integrity Check rejects Python's `urllib` User-Agent (error 1010), and how to turn it off for the API hostname.

## v0.1.0 (2026-11-28)

First release.

- **Sandboxes:** Firecracker microVMs from golden snapshots and a warm pool, exec over HTTP and WebSocket, files, pause and resume, snapshot and fork, TTLs, idle pause and per-key quotas.
- **Isolation:** jailer, cgroups, a network namespace per VM with an nftables egress policy, and a vsock-only control channel to the Rust guest agent.
- **Desktop computers:** Xvfb, openbox and Chromium (with CJK and emoji fonts), screenshots, and computer-use actions.
- **MCP:** streamable HTTP at `/v1/mcp` and stdio through `acctl mcp`.
- **Watching agents:** `acctl ui` with live screens, an activity log and timeline (`/events`, `acctl events`), a live VNC view, and human takeover that locks out agent input. The test console can create, run commands in and delete computers.
- **Benchmarks:** `acbench`, `scripts/host/bench.sh` and charts. First results are in `bench/results/2026-11-28-dev-nested-4g`.
- **Fixed before release:** a race with Firecracker's API socket when VMs start in parallel, and Go 1.27.4 for GO-2026-6859 in `net/http`.
- **Packaging:** an installable server bundle, `acctl` for macOS and Linux on arm64 and x86_64, SHA256SUMS, and install-from-release docs.

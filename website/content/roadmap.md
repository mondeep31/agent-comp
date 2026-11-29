# Status & next steps

Status snapshot: **29 November 2026** (v0.4.1). This page combines the repository's implemented behavior with the latest innernet handoff. It is a development milestone, not a production-readiness certification.

## What is implemented

The v1 implementation stages have shipped: Firecracker driver, Rust guest agent, golden snapshots and warm pool, isolated networking, authenticated lifecycle APIs, WebSocket execution, MCP, images, hardening controls, and CI/release pipelines.

Since then:

- **Watching agents** shipped in three stages: `acctl ui` with live screens (screenshots that never wake a paused sandbox), a per-sandbox activity log with a streaming events API and timeline, and a live VNC view with human takeover that locks out agent input. See [Watching agents](ui.html).
- **A stable endpoint** is live at `https://agents.tryfleet.app`, through a named Cloudflare tunnel with a root-only token. The long smoke test passes through it: auth, create, WebSocket exec, egress denial, `pip install`, uploads, a silent 130-second command and MCP. Metrics stay private.
- **Benchmarks** from `acbench`, with raw samples in the repository: sandbox to first command p50 75.5 ms (Docker 895 ms on the same host), exec p50 4.06 ms. The run found and fixed a race starting VMs in parallel. See [Benchmarks](benchmarks.html).
- **Releases v0.1.0 to v0.4.1** ship an installable server bundle and `acctl` for macOS and Linux (arm64 and x86_64). The release binaries passed the client end-to-end test on macOS arm64, macOS x86_64 and Linux x86_64; CI checks Linux arm64 natively. The development service runs the released bundle.
- **Desktop fonts:** Chinese, Japanese, Korean and emoji render in the desktop browser.
- **Per-agent keys:** each agent has its own key name (`claude-code`, `cursor`, `smoke-test`, `demo`, plus `dev` and the operator's), with tokens in root-only files on the host. Names can hold several keys for gapless rotation (`acctl keys`, `acctl revoke`), and revoking a name's last key stops its sandboxes and deletes its snapshots. Verified live: each key authenticates through the tunnel, another name gets `404` for its sandbox, and a revoked key gets `401` with its sandbox and snapshot removed. Python's `urllib` reaches the API through Cloudflare (Browser Integrity Check does not block it).
- **Disk-space guard (v0.4.1):** below 10 GiB free acd warns; below 4 GiB it refuses new sandboxes and snapshots so the rest goes to saving existing ones. `agentcomp_disk_level` and `/healthz` report it.
- **Audit, egress allowlists, fresh randomness (v0.4):** a per-key audit log of every action, kept across restarts (`acctl audit`); per-key egress allowlists enforced by a resolver in each sandbox's namespace and a firewall that admits only addresses it answered with; the guest kernel reseeds at restore (VMGenID, now tested) and desktop clones swap the browser renderer they inherit. Releases are installed and exercised under the real systemd units before tagging (`scripts/host/release-check.sh`). Verified live on v0.4.0: a restricted key reached only its listed hosts, not other names, other resolvers or raw IPs.
- **Unprivileged acd (v0.3):** acd runs as the system user `agentcomp` with no capabilities; a small root helper, `acvmm`, runs the VMs and networks and serves a fixed set of operations on a socket only acd may use, deriving every path itself and passing vsock connections to acd as file descriptors. Either process can restart or crash without stopping sandboxes. Verified live on v0.3.2: acd runs with CapEff 0, and `systemctl restart` and `kill -9` of acd and of acvmm each left a sandbox's background process counting, with egress, snapshots, forks and desktops working.
- **Sandboxes outlive acd (v0.2):** Firecracker runs in its own PID namespace, detached from acd and tracked by pidfd, and acd keeps a state file per sandbox. A restarted or crashed acd adopts every VM still running, after checking its pid, start time, uid and cgroup, with its network namespace: nothing in the guest pauses and its connections stay open. A planned host reboot saves sandboxes to disk and restores them, and sandboxes paused for a minute survive a host crash. Verified live on v0.2.1: `systemctl restart` (API back in about 0.4 s) and `kill -9` of acd with a desktop and a base sandbox running, a background counter never stopping, egress working and the metadata address blocked.

The development service runs with the Ubuntu 24.04 base image, networking enabled, and a pool of four. Lint, unit tests and KVM integration tests (including a real live-view session) pass on the development host, where they run over SSH; there is no self-hosted CI runner. GitHub Actions runs CI and publishes this site again, on GitHub's free standard runners. The project is licensed Apache-2.0. The existing implementation-plan checkboxes are historical and do not reflect the completed state.

## 1. Close the security backlog

These are remaining tasks, not existing guarantees:

| Priority | Work | Completion evidence |
| --- | --- | --- |
| Next | Add per-key bandwidth accounting | Accounting tests across multiple keys |
| Next | Sign images and generate SBOMs | Verified image provenance in the build/deploy path |
| Next | Use a systemd-delegated cgroup subtree | Limits and cleanup verified under delegation |

The priority order above is a documentation recommendation. [Security & isolation](security.html) distinguishes tested controls from implemented controls that still lack automated coverage.

## 2. Validate production capacity

Choose production hardware and measure restore latency, concurrency, density, resource exhaustion, and long-duration behavior there. Every current published benchmark is from nested virtualization on the development host. No bare-metal SLO or production density has been established.

Decide required scale before introducing multi-host scheduling. Snapshots and checkpoints live on the host's disk; persistent computers that outlive a host would need durable off-host storage.

## Keep this page current

After a stage ships, record its commit and evidence in innernet, update the relevant reference guide, and revise this page. Keep completed implementation work separate from deployment prerequisites and proposed future work.

# Status & next steps

Status snapshot: **29 November 2026**. This page combines the repository's implemented behavior with the latest innernet handoff. It is a development milestone, not a production-readiness certification.

## What is implemented

The v1 implementation stages have shipped: Firecracker driver, Rust guest agent, golden snapshots and warm pool, isolated networking, authenticated lifecycle APIs, WebSocket execution, MCP, images, hardening controls, and CI/release pipelines.

Since then:

- **Watching agents** shipped in three stages: `acctl ui` with live screens (screenshots that never wake a paused sandbox), a per-sandbox activity log with a streaming events API and timeline, and a live VNC view with human takeover that locks out agent input. See [Watching agents](ui.html).
- **A stable endpoint** is live at `https://agents.tryfleet.app`, through a named Cloudflare tunnel with a root-only token. The long smoke test passes through it: auth, create, WebSocket exec, egress denial, `pip install`, uploads, a silent 130-second command and MCP. Metrics stay private.
- **Benchmarks** from `acbench`, with raw samples in the repository: sandbox to first command p50 75.5 ms (Docker 895 ms on the same host), exec p50 4.06 ms. The run found and fixed a race starting VMs in parallel. See [Benchmarks](benchmarks.html).
- **Releases v0.1.0 to v0.2.1** ship an installable server bundle and `acctl` for macOS and Linux (arm64 and x86_64). The release binaries passed the client end-to-end test on macOS arm64, macOS x86_64 and Linux x86_64; CI checks Linux arm64 natively. The development service runs the released bundle.
- **Desktop fonts:** Chinese, Japanese, Korean and emoji render in the desktop browser.
- **Per-agent keys:** each agent has its own key name (`claude-code`, `cursor`, `smoke-test`, `demo`, plus `dev` and the operator's), with tokens in root-only files on the host. Names can hold several keys for gapless rotation (`acctl keys`, `acctl revoke`), and revoking a name's last key stops its sandboxes and deletes its snapshots. Verified live: each key authenticates through the tunnel, another name gets `404` for its sandbox, and a revoked key gets `401` with its sandbox and snapshot removed. Python's `urllib` reaches the API through Cloudflare (Browser Integrity Check does not block it).
- **Sandboxes outlive acd (v0.2):** Firecracker runs in its own PID namespace, detached from acd and tracked by pidfd, and acd keeps a state file per sandbox. A restarted or crashed acd adopts every VM still running, after checking its pid, start time, uid and cgroup, with its network namespace: nothing in the guest pauses and its connections stay open. A planned host reboot saves sandboxes to disk and restores them, and sandboxes paused for a minute survive a host crash. Verified live on v0.2.1: `systemctl restart` (API back in about 0.4 s) and `kill -9` of acd with a desktop and a base sandbox running, a background counter never stopping, egress working and the metadata address blocked.

The development service runs with the Ubuntu 24.04 base image, networking enabled, and a pool of four. Lint, unit tests and KVM integration tests (including a real live-view session) pass on the development host, where they run over SSH; there is no self-hosted CI runner. GitHub Actions runs CI and publishes this site again, on GitHub's free standard runners. The project is licensed Apache-2.0. The existing implementation-plan checkboxes are historical and do not reflect the completed state.

## 1. Split acd into an unprivileged API and a privileged VM helper

Sandboxes already outlive acd (v0.2): VMs run detached in their own PID namespaces and a restarted acd adopts them. The remaining step moves everything that needs root (jailer, networking, cgroups, VM files) into a small helper, `acvmm`, that owns the VMs, and runs acd as an unprivileged `agentcomp` user that talks to it over a unix socket. acd's code already reaches VMs only through the `vmm` interfaces, and drivers own all VM files (`VM.Save`), so the helper implements those interfaces remotely. vsock connections pass from the helper to acd as file descriptors (proved in the spike), so guest traffic never goes through it.

**Done when:** acd runs as a non-root user with no capabilities, `kill -9` of either process leaves sandboxes running, and an API compromise cannot ask the helper for anything outside VM lifecycle on paths it derives itself.

## 2. Close the security backlog

These are remaining tasks, not existing guarantees:

| Priority | Work | Completion evidence |
| --- | --- | --- |
| Next | Add VMGenID-aware guest RNG reseeding | Fresh entropy at resume, before user execution |
| Next | Add per-key egress allowlists and bandwidth accounting | Policy and accounting tests across multiple keys |
| Next | Sign images and generate SBOMs | Verified image provenance in the build/deploy path |
| Next | Persist per-key API audit events | Restart-safe, attributable operation history |
| Next | Use a systemd-delegated cgroup subtree | Limits and cleanup verified under delegation |

The priority order above is a documentation recommendation. [Security & isolation](security.html) distinguishes tested controls from implemented controls that still lack automated coverage.

## 3. Validate production capacity

Choose production hardware and measure restore latency, concurrency, density, resource exhaustion, and long-duration behavior there. Every current published benchmark is from nested virtualization on the development host. No bare-metal SLO or production density has been established.

Decide required scale before introducing multi-host scheduling. Snapshots and checkpoints live on the host's disk; persistent computers that outlive a host would need durable off-host storage.

## Keep this page current

After a stage ships, record its commit and evidence in innernet, update the relevant reference guide, and revise this page. Keep completed implementation work separate from deployment prerequisites and proposed future work.

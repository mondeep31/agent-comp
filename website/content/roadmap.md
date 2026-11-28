# Status & next steps

Status snapshot: **29 November 2026**. This page combines the repository's implemented behavior with the latest innernet handoff. It is a development milestone, not a production-readiness certification.

## What is implemented

The v1 implementation stages have shipped: Firecracker driver, Rust guest agent, golden snapshots and warm pool, isolated networking, authenticated lifecycle APIs, WebSocket execution, MCP, images, hardening controls, and CI/release pipelines.

Since then:

- **Watching agents** shipped in three stages: `acctl ui` with live screens (screenshots that never wake a paused sandbox), a per-sandbox activity log with a streaming events API and timeline, and a live VNC view with human takeover that locks out agent input. See [Watching agents](ui.html).
- **A stable endpoint** is live at `https://agents.tryfleet.app`, through a named Cloudflare tunnel with a root-only token. The long smoke test passes through it: auth, create, WebSocket exec, egress denial, `pip install`, uploads, a silent 130-second command and MCP. Metrics stay private.
- **Benchmarks** from `acbench`, with raw samples in the repository: sandbox to first command p50 75.5 ms (Docker 895 ms on the same host), exec p50 4.06 ms. The run found and fixed a race starting VMs in parallel. See [Benchmarks](benchmarks.html).
- **Releases v0.1.0 to v0.1.3** ship an installable server bundle and `acctl` for macOS and Linux (arm64 and x86_64). The release binaries passed the client end-to-end test on macOS arm64, macOS x86_64 and Linux x86_64; CI checks Linux arm64 natively. The development service runs the released bundle.
- **Desktop fonts:** Chinese, Japanese, Korean and emoji render in the desktop browser.
- **Per-agent keys:** each agent has its own key name (`claude-code`, `cursor`, `smoke-test`, `demo`, plus `dev` and the operator's), with tokens in root-only files on the host. Names can hold several keys for gapless rotation (`acctl keys`, `acctl revoke`), and revoking a name's last key stops its sandboxes and deletes its snapshots. Verified live: each key authenticates through the tunnel, another name gets `404` for its sandbox, and a revoked key gets `401` with its sandbox and snapshot removed. Python's `urllib` reaches the API through Cloudflare (Browser Integrity Check does not block it).
- **Restarts keep sandboxes:** acd checkpoints running and paused sandboxes on shutdown and restores them on start under the same ID, and user snapshots persist on disk. Integration tests restart a daemon with live VMs and check that a background process keeps counting and the egress policy holds. On the live service (v0.1.2), `systemctl restart acd` brought a sandbox back through the tunnel in 1.4 s with its files, a running background process and working egress.

The development service runs with the Ubuntu 24.04 base image, networking enabled, and a pool of four. Lint, unit tests and KVM integration tests (including a real live-view session) pass on the development host, where they run over SSH; there is no self-hosted CI runner. GitHub Actions runs CI and publishes this site again, on GitHub's free standard runners. The project is licensed Apache-2.0. The existing implementation-plan checkboxes are historical and do not reflect the completed state.

## 1. Keep sandboxes running through a restart (design B)

Today a restart checkpoints sandboxes to disk and restores them (design A, the model E2B uses): guests freeze for the length of the restart, open connections drop, and a crash or host reboot still loses running sandboxes. Design B lets the VMs keep running while acd restarts and has the new process adopt them. Todo, in order:

1. **Spike:** prove that Firecracker keeps running after acd dies once its console goes to a file instead of a pipe into acd, and that re-pinning a sandbox's network namespace (`ip netns attach`, needed because acd's private mount namespace takes the `/run/netns` mounts with it) keeps the egress policy.
2. **Periodic checkpoints** of paused and idle sandboxes, so a crash loses at most a few minutes (useful on its own).
3. **Detach VMs from acd:** drop `Pdeathsig`, track VMMs by pidfd (this overlaps the PID-namespace item in the security backlog), and write the console to the jail.
4. **Adopt on start:** `Driver.Adopt` and `Network.Adopt` reattach to each VM's API socket, vsock and namespace, and restore the allocator slots.
5. **Records on every transition:** write sandbox records as state changes, not only at shutdown, and reconcile at startup instead of deleting stale jails and namespaces.

**Done when:** `kill -9` of acd leaves every sandbox running and the next acd serves it with no pause; the restart integration test covers a crash as well as a clean stop.

## 2. Close the security backlog

These are remaining tasks, not existing guarantees:

| Priority | Work | Completion evidence |
| --- | --- | --- |
| First | Split the root daemon into an unprivileged API and a narrow privileged VM helper | API compromise cannot invoke arbitrary privileged host operations |
| First | Move Firecracker into a separate PID namespace; track VMMs with pidfds | Lifecycle and cleanup integration tests pass |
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

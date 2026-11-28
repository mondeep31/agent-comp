# Status & next steps

Status snapshot: **28 November 2026**. This page combines the repository's implemented behavior with the latest innernet handoff. It is a development milestone, not a production-readiness certification.

## What is implemented

The v1 implementation stages have shipped: Firecracker driver, Rust guest agent, golden snapshots and warm pool, isolated networking, authenticated lifecycle APIs, WebSocket execution, MCP, images, hardening controls, and CI/release pipelines.

Since then:

- **Watching agents** shipped in three stages: `acctl ui` with live screens (screenshots that never wake a paused sandbox), a per-sandbox activity log with a streaming events API and timeline, and a live VNC view with human takeover that locks out agent input. See [Watching agents](ui.html).
- **A stable endpoint** is live at `https://agents.tryfleet.app`, through a named Cloudflare tunnel with a root-only token. The long smoke test passes through it: auth, create, WebSocket exec, egress denial, `pip install`, uploads, a silent 130-second command and MCP. Metrics stay private.
- **Benchmarks** from `acbench`, with raw samples in the repository: sandbox to first command p50 75.5 ms (Docker 895 ms on the same host), exec p50 4.06 ms. The run found and fixed a race starting VMs in parallel. See [Benchmarks](benchmarks.html).
- **Release v0.1.0** ships an installable server bundle and `acctl` for macOS and Linux (arm64 and x86_64). The release binaries passed the client end-to-end test on macOS arm64, macOS x86_64 and Linux x86_64; CI checks Linux arm64 natively. The development service runs the released bundle.
- **Desktop fonts:** Chinese, Japanese, Korean and emoji render in the desktop browser.

The development service runs with the Ubuntu 24.04 base image, networking enabled, and a pool of four. Lint, unit tests and KVM integration tests (including a real live-view session) pass on the development host, where they run over SSH; there is no self-hosted CI runner. GitHub Actions runs CI and publishes this site again, on GitHub's free standard runners. The project is licensed Apache-2.0. The existing implementation-plan checkboxes are historical and do not reflect the completed state.

## 1. Issue credentials per agent

Named keys exist for the operator and for testing, each stored root-only on the host. Issue one per agent or person (`acctl keygen -append`, then reload acd, which keeps running VMs), and write down revocation and rotation.

**Done when:** each agent has its own key and ownership isolation is verified across keys (the API tests already check that keys can't see each other's sandboxes).

Also on the deployment: turn off Cloudflare's Browser Integrity Check for the API hostname, which rejects Python's `urllib` client (see [Deployment](deploy.html)), and release v0.1.1 with the fixes since v0.1.0 (see the changelog).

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

Decide required scale before introducing multi-host scheduling. Durable user snapshot storage and restart recovery also need a separate design if the product requires persistent computers.

## Keep this page current

After a stage ships, record its commit and evidence in innernet, update the relevant reference guide, and revise this page. Keep completed implementation work separate from deployment prerequisites and proposed future work.

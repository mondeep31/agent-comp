agent-comp gives every AI agent its own Linux computer: a Firecracker microVM, created from a memory snapshot in tens of milliseconds, reachable over HTTP, WebSocket and MCP.

**What's new in v0.3.2**

- **Fixed:** the v0.3.x `acvmm.service` blocked `openat2`, so acvmm could not restore or build snapshots under systemd. Upgrade with `deploy/install.sh`; acvmm now refuses to start if `openat2` is unusable.

**What's new in v0.3.1**

- **Fixed:** under its systemd unit, acvmm left its socket directory closed to acd, so acd could not start after the v0.3.0 upgrade. Upgrade with `deploy/install.sh`.

**What's new in v0.3.0**

- **acd runs without privileges:** a small root helper, `acvmm`, now runs the VMs and their networks, and acd runs as the system user `agentcomp` with no capabilities. acvmm accepts only VM lifecycle requests from acd on a private socket, derives every path itself, never follows links and passes guest connections to acd as file descriptors.
- **Either process can restart or crash** without stopping sandboxes: VMs run detached, acvmm adopts its VMs and acd adopts its sandboxes.
- **Upgrading from v0.2.x:** run `deploy/install.sh` from the bundle. It creates the `agentcomp` user, fixes file ownership, installs `acvmm.service` and the new `acd.service`, and keeps running and paused sandboxes and snapshots. Configs without a `helper` section get the default socket and user.
- **Since v0.1.0:** sandboxes outlive acd restarts and crashes, user snapshots persist, paused sandboxes survive a host crash, and API keys rotate and revoke per name.

**What's in the release**

- **Sandboxes:** create, exec (HTTP or streaming WebSocket), files, pause and resume, snapshot and fork, TTL and idle limits, per-key quotas.
- **Isolation:** one VM per sandbox under jailer, its own network namespace with an nftables egress policy (no host, LAN, tailnet or metadata access), and a control channel over vsock only.
- **Desktop computers:** a `desktop` image with a screen and Chromium, plus the computer-use actions agents already speak (screenshot, click, type, scroll, ...).
- **MCP:** every operation as MCP tools over streamable HTTP or stdio (`acctl mcp`), for Claude Code, Cursor and other agents.
- **Watching agents:** `acctl ui`, a local page with live screens, an activity timeline, a live VNC view and human takeover that locks out the agent's input.
- **Benchmarks:** `acbench` and `scripts/host/bench.sh`. On a 4 vCPU nested-virtualization host: new sandbox to first command p50 75.5 ms (Docker 895 ms on the same host), exec p50 4.06 ms.

**Downloads**

- `agent-comp-<version>-linux-amd64.tar.gz`: the server (acd, acctl, acbench, agentd, systemd units, image build scripts). Needs Linux x86_64 with KVM.
- `acctl-<version>-<os>-<arch>.tar.gz`: the client alone, for macOS and Linux, to drive a server, connect MCP clients or run `acctl ui`.
- `SHA256SUMS`: checksums for all of the above.

Install guide: [docs/DEPLOY.md](https://github.com/mondeep31/agent-comp/blob/main/docs/DEPLOY.md). Documentation: https://mondeep31.github.io/agent-comp/

This comes from a single-host development deployment: running sandboxes and user snapshots don't survive an acd restart.

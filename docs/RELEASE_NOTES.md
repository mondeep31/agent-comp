agent-comp gives every AI agent its own Linux computer: a Firecracker microVM, created from a memory snapshot in tens of milliseconds, reachable over HTTP, WebSocket and MCP.

**What's new in v0.2.1**

- **Fixed:** the v0.2.0 systemd unit lacked `CAP_SYS_PTRACE`, which acd needs to take over a running VM's network namespace, so restarts under systemd stopped sandboxes instead of adopting them. Upgrade and reinstall the unit (`deploy/install.sh` does).

**What's new in v0.2.0**

- **Sandboxes outlive acd:** restarting acd, or acd crashing, no longer stops or pauses sandboxes. Their VMs run detached in their own PID namespaces, and the next acd adopts them after checking each one's pid, uid and cgroup: processes, memory, files and the guest's network connections are untouched, and only requests in flight through acd drop. A planned host reboot saves sandboxes to disk and restores them (`shutdown.mode: auto`, the default).
- **Upgrading from v0.1.x:** the old acd checkpoints its sandboxes on the way down and v0.2.0 restores them, so even this upgrade keeps them; from then on restarts are seamless. Reinstall the systemd unit (`deploy/install.sh` does).
- **Since v0.1.0:** user snapshots persist, paused sandboxes survive a host crash, API keys rotate and revoke per name, and VMs left by a crashed acd are cleaned up.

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

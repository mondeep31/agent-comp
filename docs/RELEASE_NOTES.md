agent-comp gives every AI agent its own Linux computer: a Firecracker microVM, created from a memory snapshot in tens of milliseconds, reachable over HTTP, WebSocket and MCP.

**What's new in v0.1.2**

- **Restarts keep sandboxes:** on shutdown acd checkpoints every running or paused sandbox to disk and restores it on the next start with the same ID, state, files, memory, background processes and activity log (`shutdown.mode: checkpoint`, the default). Requests and connections in flight drop; a crash or host reboot still loses running sandboxes.
- **Snapshots persist:** user snapshots are kept on disk across restarts.
- **Fixed:** a fork of a sandbox that had used the network lost egress for about 30 seconds.
- **Upgrading from v0.1.1 or earlier** stops the sandboxes running at the time, once: the older binary cannot checkpoint. Reinstall `deploy/acd.service` for its longer stop timeout (`deploy/install.sh` does).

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

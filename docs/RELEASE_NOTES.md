agent-comp gives every AI agent its own Linux computer: a Firecracker microVM, created from a memory snapshot in tens of milliseconds, reachable over HTTP, WebSocket and MCP.

**What's new in v0.1.5**

- **Fixed:** VMs outlived an acd crash or `kill -9` and kept holding memory. acd now kills them when it starts, using the VMs' cgroups, and paused sandboxes saved to disk are restored as before.

**What's new in v0.1.4**

- **Paused sandboxes survive a crash:** a sandbox that stays paused for `shutdown.checkpoint_paused_after` (default 1m) is saved to disk with its VM kept, so a crash, `kill -9` or host reboot brings it back paused. Idle sandboxes pause on their own, so most sandboxes nobody is using are covered. Resuming drops the save.
- **Restart under load, measured:** with up to 32 sandboxes (5.75 GiB of guest memory) every restart restored every sandbox with its files, processes and network policy. See `docs/BENCHMARKS.md` for sizing `shutdown.timeout`.
- **Since v0.1.2:** clean restarts keep every sandbox, user snapshots persist, and API keys rotate and revoke per name.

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

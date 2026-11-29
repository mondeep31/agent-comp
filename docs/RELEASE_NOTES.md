agent-comp gives every AI agent its own Linux computer: a Firecracker microVM, created from a memory snapshot in tens of milliseconds, reachable over HTTP, WebSocket and MCP.

**What's new in v0.5.0**

- **A new watch UI (`acctl ui`):** each computer opens as a workspace with a dock: the agent's **Screen**, your own **Terminal** in the computer (a real interactive shell, beside the agent) and a **Files** browser with previews. Watch, then **Take control** and **Return control** from the pill under the screen. Nothing changes on the server: upgrade `acctl` on the machine you watch from.

**What's new in v0.4.1**

- **Disk-space guard:** acd watches the disk holding `data_dir`. Below `disk.warn_free` (10 GiB) it warns; below `disk.reserve_free` (4 GiB) it refuses new sandboxes and snapshots, so the remaining space goes to saving the sandboxes that exist. Watch `agentcomp_disk_level` (0 ok, 1 low, 2 critical); `/healthz` reports it too.

**What's new in v0.4.0**

- **Egress allowlists per key:** `egress.keys.NAME.allow: [pypi.org, "*.github.com"]` limits that key's sandboxes to the listed hosts. Their DNS is answered by a resolver in the sandbox's own namespace, and the firewall admits only the addresses it answered with, so other names, other resolvers and hard-coded IPs do not work.
- **Audit log:** every action each key takes, and every stop or revocation acd makes, is kept in `data_dir/audit` across restarts (90 days by default). `acctl audit` shows a key its own entries. Commands are recorded as length and hash, never text.
- **Fresh randomness in clones:** the guest kernel reseeds at restore (now covered by a test), and desktop clones replace the browser renderer they inherit, so pages no longer share `Math.random` state. Rebuild the desktop image (`images/build-image.sh desktop`) to get the hook.
- **Release check:** every release is now installed and exercised under the real systemd units before it is tagged (`scripts/host/release-check.sh`).
- **Upgrading:** `deploy/install.sh` from the bundle; sandboxes keep running.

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

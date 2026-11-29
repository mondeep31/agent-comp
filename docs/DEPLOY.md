# Deploying acd

acd runs on one Linux host with `/dev/kvm`. It listens on loopback only;
agents on the public internet reach it through a Cloudflare Tunnel, which is
an outbound-only connection from the host, so the host needs no public IP or
open ports. On the dev host, `comp-agents`, SSH goes through Tailscale.

```
agent ──HTTPS──▶ Cloudflare edge ◀──QUIC (outbound)── cloudflared ──▶ 127.0.0.1:8080 acd ──▶ Firecracker VMs
```

## 1. Host prerequisites

- Linux x86_64 with KVM (`ls -l /dev/kvm`) and cgroup v2: a physical server
  or a VM with nested virtualization. Most cloud VMs don't expose KVM.
- `nftables`, `iproute2`, `debootstrap`, `e2fsprogs`, `curl`
  (`sudo apt install nftables iproute2 debootstrap e2fsprogs curl` on Debian or Ubuntu).
- Firecracker and jailer v1.17 in `/usr/local/bin`, from
  [Firecracker's releases](https://github.com/firecracker-microvm/firecracker/releases):

  ```sh
  v=v1.17.0
  fc=https://github.com/firecracker-microvm/firecracker/releases/download/$v
  curl -fsSLO $fc/firecracker-$v-x86_64.tgz
  curl -fsSLO $fc/firecracker-$v-x86_64.tgz.sha256.txt
  sha256sum -c firecracker-$v-x86_64.tgz.sha256.txt
  tar -xzf firecracker-$v-x86_64.tgz
  sudo install -m 0755 release-$v-x86_64/firecracker-$v-x86_64 /usr/local/bin/firecracker
  sudo install -m 0755 release-$v-x86_64/jailer-$v-x86_64 /usr/local/bin/jailer
  ```

- `cloudflared` (Cloudflare's apt repository), only to publish the API.

## 2. Install

### From a release

Download the server bundle and the checksums from
[GitHub releases](https://github.com/mondeep31/agent-comp/releases), check
them, and install. No Go or Rust toolchain is needed:

```sh
v=v0.1.0
base=https://github.com/mondeep31/agent-comp/releases/download/$v
curl -fsSLO $base/agent-comp-$v-linux-amd64.tar.gz
curl -fsSLO $base/SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
tar -xzf agent-comp-$v-linux-amd64.tar.gz && cd agent-comp-$v-linux-amd64

sudo images/build-image.sh base          # guest image, about 5 minutes
sudo images/build-image.sh desktop       # optional: screen and Chromium, about 10 minutes
sudo images/install-kernel.sh            # guest kernel (downloads Firecracker's CI kernel)
sudo deploy/install.sh                   # acd, acctl and the systemd units
sudo acctl keygen -append /etc/agent-comp/api-keys me   # prints your API key once
sudo systemctl reload acd
```

To use the desktop image, uncomment its entry in `/etc/agent-comp/acd.yaml`
and restart acd. Then check it end to end:

```sh
export AC_URL=http://127.0.0.1:8080 AC_API_KEY=...   # the key keygen printed
acctl create -q | xargs -I{} acctl sh {} 'echo hello from $(hostname)'
```

On the machines you work from, take `acctl-$v-<os>-<arch>.tar.gz` from the
same release (macOS and Linux, Intel and ARM) to drive the server, connect
MCP clients or run `acctl ui`.

### From source

From a checkout on the host (needs Go, and Rust with the
`x86_64-unknown-linux-musl` target):

```sh
make build            # bin/acd, bin/acctl, agentd
make image            # /var/lib/agent-comp/images/{vmlinux,base.ext4} (sudo)
make image-desktop    # optional: desktop.ext4, a screen with Chromium and the live view (sudo)
sudo deploy/install.sh
```

`install.sh` is safe to re-run. It installs the binaries and the systemd
units, creates the `agentcomp` system user, `/etc/agent-comp/acd.yaml` from
`deploy/acd.example.yaml` and an empty `/etc/agent-comp/api-keys` if they do
not exist, restarts acvmm and acd, and waits for `/healthz`. It never
overwrites an existing config, key file or tunnel token, and running
sandboxes survive it.

acd runs as the unprivileged user `agentcomp`, with no capabilities, a
system call filter and no access to devices or other users' files. The only
root process is `acvmm` (`acvmm.service`), a small helper that runs the VMs
and their networks for acd and answers a fixed set of requests on
`/run/agent-comp/vmm.sock`, which only `agentcomp` and root may use. It
derives every path itself, never follows a link acd could have planted, and
hands vsock connections to acd as file descriptors, so guest traffic never
passes through it. The `api-keys` file is `root:agentcomp 0640`. To run
everything in acd as root instead (no helper), set `helper.socket: ""` and
run acd as root.

The first create for each (image, shape) builds a golden snapshot (about
3.5 s). acd builds the default shape at startup and fills the warm pool, so
creates are warm by the time the first agent connects.

## 3. API keys

Give each agent and each person its own key. A key's **name** is the owner
of every sandbox and snapshot it creates, and sets its quotas and rate limit;
other names get `404` for them. Names are permanent, so pick stable ones
(`claude-code`, `cursor`, `ci-smoke`, `alice`).

All key commands run on the server host as root, against
`/etc/agent-comp/api-keys` by default (`-file` changes it). The file holds
only SHA-256 digests. A reload applies changes without touching running
sandboxes:

```sh
sudo systemctl reload acd      # SIGHUP
```

**Issue** a key. The token is shown only here: either on stdout, or in a new
root-only file with `-o`, so it never appears in a terminal or shell history.
Hand it to the agent over a secure channel and delete the file once it is
installed:

```sh
sudo install -d -m 0700 /etc/agent-comp/keys
sudo acctl keygen -append /etc/agent-comp/api-keys -o /etc/agent-comp/keys/claude-code.token claude-code
sudo systemctl reload acd
```

**List** keys. Each has a short ID (a prefix of its digest, safe to share);
the tokens themselves cannot be recovered:

```sh
sudo acctl keys
# NAME         ID        COMMENT
# claude-code  3f9c2a71  created 2026-11-29
```

**Rotate** without downtime. A name can have several keys at once:

```sh
sudo acctl keygen -append /etc/agent-comp/api-keys -o /etc/agent-comp/keys/claude-code.new claude-code
sudo systemctl reload acd
# move the agent to the new key, then remove the old one by its ID:
sudo acctl revoke -id 3f9c2a71
sudo systemctl reload acd
```

**Revoke** a name entirely, for example when an agent is retired or its key
leaked. Once acd reloads, the key gets `401`, and the name's sandboxes stop
(`stop_reason: "api key revoked"`) and its snapshots are deleted; nobody can
reach them any more. Rotation does not do this, because the name keeps a key.

```sh
sudo acctl revoke -name claude-code -all
sudo systemctl reload acd
```

If a key leaks, revoke it first and issue a new one afterwards: with only the
leaked key revoked by `-id`, the name keeps its sandboxes and the leaked key
stops working at the reload.

## 4. Cloudflare Tunnel

You need a domain on Cloudflare.

1. In the Cloudflare dashboard, open **Zero Trust → Networks → Tunnels**,
   create a tunnel of type **Cloudflared** and copy its token.
2. Add a **public hostname**, for example `computers.example.com`, with
   service `http://127.0.0.1:8080`. Do not route the metrics port (9464).
3. Store the token on the host, readable by root only, without it touching
   shell history or the repository:

   ```sh
   sudo install -m 0600 /dev/null /etc/agent-comp/tunnel-token
   sudoedit /etc/agent-comp/tunnel-token     # paste the token
   sudo deploy/install.sh                    # enables agent-comp-tunnel.service
   ```

### Or from the cloudflared CLI

On a host already logged in with `cloudflared tunnel login`:

```sh
cloudflared tunnel create agent-comp
cloudflared tunnel token agent-comp | sudo install -m 0600 /dev/stdin /etc/agent-comp/tunnel-token
sudo deploy/install.sh
```

Then add a DNS record in the Cloudflare dashboard: a **CNAME** with the
hostname you want (e.g. `agents`) pointing at `<tunnel-id>.cfargotunnel.com`,
**proxied**. A specific record takes precedence over a wildcard such as
`*.example.com`. Avoid `cloudflared tunnel route dns` unless the host's
login is for that same zone: it adds records to the login's zone.

The unit sends everything the tunnel receives to `http://127.0.0.1:8080`
(`--url`), and runs with `--config /dev/null` so it never picks up
`/etc/cloudflared/config.yml` from other tunnels on the same host.

`agent-comp-tunnel.service` runs cloudflared as a dynamic user and receives
the token as a systemd credential, so it is never in the unit file, the
process arguments or the environment.

Cloudflare's **Browser Integrity Check** (Security settings, on by default)
blocks some API clients by their User-Agent: Python's built-in `urllib`
gets `403 error code: 1010`, while `requests`, `httpx`, Go, Node and curl
pass. API clients are not browsers, so turn the check off for the API
hostname: **Rules → Configuration Rules**, match the hostname (for example
`agents.example.com`) and set **Browser Integrity Check: Off**. To check,
an unauthenticated request with urllib's User-Agent must get the API's own
`401`, not `403`:

```sh
curl -s -o /dev/null -w '%{http_code}\n' -A 'Python-urllib/3.12' https://agents.example.com/v1/sandboxes
```

Under **Network** in the zone settings, keep WebSockets enabled (the default).
Cloudflare closes connections that are idle for 100 s; acd pings WebSocket
exec sessions every 20 s, and MCP sends keepalives and progress notifications,
so long silent commands survive.

### Quick tunnel for testing

Without a domain, a throwaway `trycloudflare.com` URL works for testing. It
has no uptime guarantee and changes on every start:

```sh
sudo systemd-run --unit ac-quick-tunnel -p DynamicUser=yes \
  cloudflared --no-autoupdate tunnel --metrics 127.0.0.1:9466 --url http://127.0.0.1:8080
journalctl -u ac-quick-tunnel | grep trycloudflare.com
sudo systemctl stop ac-quick-tunnel
```

## 5. Verify

```sh
sudo AC_API_KEY_FILE=/etc/agent-comp/keys/smoke-test.token LONG=1 \
  scripts/host/smoke-api.sh https://computers.example.com
```

The script reads the key from a file (it is never put on a command line) and
checks auth, create, WebSocket exec, egress, the metadata block, `pip
install`, file upload, a 130 s silent command (with `LONG=1`) and an MCP tool
call.

Clients then use:

```sh
export AC_URL=https://computers.example.com AC_API_KEY=...
acctl create
```

or connect an MCP client to `https://computers.example.com/v1/mcp` (see
[MCP.md](MCP.md)).

## Disk space

Everything durable lives on the filesystem holding `data_dir`
(`/var/lib/agent-comp`): golden snapshots (a few GiB), user snapshots and
saved sandboxes (each about its guest memory plus written disk; about 1 GiB
for a desktop), running VMs' disks, and the audit log. acd checks it every
30 seconds and before each new sandbox or snapshot:

- Below `disk.warn_free` (10 GiB) it logs a warning once.
- Below `disk.reserve_free` (4 GiB) it logs an error and refuses new
  sandboxes and snapshots (`429 quota_exceeded`, "the host is low on disk
  space"). Running sandboxes keep working, and paused saves and the
  checkpoints taken when the host shuts down still run, each checking real
  free space, so the reserve is spent on keeping existing sandboxes safe.
- It recovers on its own once space is freed.

Watch `agentcomp_disk_level` (0 ok, 1 low, 2 critical) on the metrics
listener, alongside `agentcomp_disk_free_bytes` and `_total_bytes`; alert on
`agentcomp_disk_level > 0`. `/healthz` adds `"disk": "low"` or `"critical"`
when it is not ok. Delete unused snapshots (`acctl snapshots`,
`acctl rm-snapshot`) to free space.

## Audit log

acd keeps a durable record of what each key did in `data_dir/audit`, one
JSON-lines file per UTC day (`audit.retention`, default 90 days): creates,
deletes, pauses, snapshots, commands, file reads and writes, screen actions,
human control, and stops and revocations by acd itself (key `system`).
Commands are recorded as their length and a short hash, never their text;
file contents never. Each entry carries the request ID from the API log.
A key sees its own entries with `acctl audit` (`GET /v1/audit`); root reads
the files directly.

## Egress allowlists

By default a sandbox reaches the internet but nothing on the host's
networks (`network.deny_cidrs`). `egress.keys` narrows that per key name to
listed hosts and domains (`*.example.com`). Such a sandbox's DNS, to any
server, is redirected to a resolver acvmm runs in its namespace, which
answers only the listed names; the namespace firewall then admits only the
addresses those answers contained, for the record's TTL (at least 30 s, at
most an hour). Other names fail to resolve, and hard-coded addresses and
other resolvers are unreachable. Filtering is by address: an allowed host's
address is reachable on any port, and a CDN address shared with other sites
admits those too. Allowlists apply when a sandbox starts (create, fork,
restore); edit the config and restart acd to change them for new sandboxes.

## Releasing

A release is tagged only after CI passes on its commit **and** its bundle
passes the release check on the KVM host:

```sh
make build VERSION=vX.Y.Z && scripts/release/package.sh vX.Y.Z /tmp/rc
sudo scripts/host/release-check.sh /tmp/rc/agent-comp-vX.Y.Z-linux-amd64.tar.gz
```

The check installs the bundle with its own `deploy/install.sh` as a
separate instance (`INSTANCE=rc`: units `acd-rc` and `acvmm-rc`, binaries in
`/usr/local/lib/agent-comp/rc`, its own port, data, uid range, cgroup and
network), so it runs under the exact systemd units that will ship, next to
the live service without touching it. It checks that acd runs unprivileged,
the API end to end (exec, WebSocket, files, egress and the deny rules,
snapshot and fork, a paused save, a desktop), that sandboxes keep running
through `systemctl restart` and `kill -9` of acd and of acvmm and through a
reinstall, that the journal has no errors, and that teardown leaves nothing
behind. Both v0.3.x incidents would have failed it.

## CI

| Workflow | Runs on | Triggers | What |
| --- | --- | --- | --- |
| `ci.yml` | GitHub-hosted | push to main, PRs, weekly, manual | `make lint-go test-go build-go`, `lint-rust test-rust build-agentd`, `lint-proto`, `audit` |
| `release.yml` | GitHub-hosted | `v*` tags | `make build`, tarball with binaries, `deploy/` and `images/`, SHA-256, GitHub release |

They run on GitHub's standard hosted runners, which cost nothing for a public repository. `docs.yml` publishes the documentation site.

There is no self-hosted runner. KVM integration tests need real KVM, so run
them on the host over SSH, from a checkout there:

```sh
make remote-integration          # from your machine: sync, then run on the dev host
# or on the host itself:
make integration PKG=./internal/daemon RUN=TestDesktopImage
```

The host needs `/var/lib/agent-comp/ci` (`scripts/host/fetch-ci-artifacts.sh`),
Firecracker and Go in `/usr/local/go`.

Integration tests use their own network instance (`t`), cgroup parents and
uid ranges, so they run safely next to the production acd.

## Operations

| Task | Command |
| --- | --- |
| Logs | `journalctl -u acd -u acvmm -f` (JSON, one request id per line) |
| Metrics | `curl -s 127.0.0.1:9464/metrics` on the host |
| Reload keys | `sudo systemctl reload acd` |
| Upgrade | `git pull && make build && sudo deploy/install.sh` |
| Tunnel status | `systemctl status agent-comp-tunnel`, `curl -s 127.0.0.1:9465/ready` |

### Restarting

Restarting acd or acvmm, or either one crashing, does not stop sandboxes.
Firecracker runs each VM in its own PID namespace, detached from both, and
acd keeps a state file per sandbox in `data_dir/state`. A new acvmm adopts
every VM still running (it checks each one's pid, start time, uid and
cgroup and takes over its network namespace), and a new acd adopts its
sandboxes from acvmm and serves them under the same id, owner, state, TTL
and metadata. With `shutdown.mode: auto` (the default) this is what a
restart does.

- Nothing in the guest pauses: processes keep running, and the guest's own
  network connections stay open. A `systemctl restart acd` takes about a
  second on the dev host, during which the API is unavailable.
- Requests in flight drop: commands started through acd (their output
  streams through it), exec and event WebSockets, and live VNC sessions.
  Clients retry. Background processes started inside the guest are not
  affected. Human control of a screen resets.
- The activity log carries over. After a clean restart it is complete; after
  a crash, events from the last few seconds may be missing, and readers see
  `truncated` for that gap.
- If a VM did not survive (it crashed, or the host rebooted), acd falls back
  to the sandbox's saved copy: a sandbox that stayed paused for
  `shutdown.checkpoint_paused_after` (default 1m) is saved to disk, so it
  comes back paused. Running sandboxes without a save are gone.
- When the host itself is shutting down, `auto` saves every sandbox to
  `data_dir/checkpoints` instead (VMs cannot outlive a reboot) and restores
  them on the next boot. Saving takes `shutdown.timeout` at most; see
  docs/BENCHMARKS.md for sizing it. `shutdown.mode: checkpoint` always does
  this, `detach` never does.
- Upgrading Firecracker invalidates checkpoints and snapshots it did not
  write; acd drops them with a warning. Running VMs keep the binary they
  started with.

`shutdown.mode: destroy` stops every sandbox on shutdown instead. Golden
snapshots are kept either way. Changing an image or its boot args changes
the golden fingerprint, and acd rebuilds that golden snapshot on the next
start. Sandboxes and snapshots keep the image they were created from.

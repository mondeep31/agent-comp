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
units, creates `/etc/agent-comp/acd.yaml` from `deploy/acd.example.yaml` and
an empty `/etc/agent-comp/api-keys` if they do not exist, restarts acd and
waits for `/healthz`. It never overwrites an existing config, key file or
tunnel token.

The first create for each (image, shape) builds a golden snapshot (about
3.5 s). acd builds the default shape at startup and fills the warm pool, so
creates are warm by the time the first agent connects.

## 3. API keys

```sh
sudo acctl keygen -append /etc/agent-comp/api-keys alice
sudo systemctl reload acd      # SIGHUP: reload keys without dropping VMs
```

`keygen` prints the key once and appends only its SHA-256 digest. The key's
name is the owner of everything it creates. To revoke a key, delete its line
and reload.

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
`agents.example.com`) and set **Browser Integrity Check: Off**.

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
sudo AC_API_KEY_FILE=/etc/agent-comp/dev-token LONG=1 \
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
| Logs | `journalctl -u acd -f` (JSON, one request id per line) |
| Metrics | `curl -s 127.0.0.1:9464/metrics` on the host |
| Reload keys | `sudo systemctl reload acd` |
| Upgrade | `git pull && make build && sudo deploy/install.sh` |
| Tunnel status | `systemctl status agent-comp-tunnel`, `curl -s 127.0.0.1:9465/ready` |

### Restarting

Restarting acd keeps sandboxes and snapshots. With `shutdown.mode:
checkpoint` (the default), acd pauses every running or paused sandbox on
SIGTERM and saves its memory, disk and activity log to
`data_dir/checkpoints`. On the next start it restores each one under the
same id, owner, state, TTL and metadata, before the warm pool refills.

- What survives: files, memory, background processes, environment and
  hostname, the activity log (event cursors stay valid) and every user
  snapshot.
- What does not: in-flight commands, exec and event WebSockets, live VNC
  sessions, human control of a screen, and the guest's own open TCP
  connections. Clients reconnect. The guest's clock is reset on restore.
- The TTL keeps running while acd is down; the idle timer restarts.
- A sandbox that cannot be saved within `shutdown.timeout`, or that does
  not fit on disk (checkpoints need about each sandbox's memory in free
  space; overlays are moved, not copied), is stopped as before.
- A crash, `kill -9` or a host reboot still loses running sandboxes. User
  snapshots survive those too.
- Upgrading Firecracker invalidates checkpoints and snapshots it did not
  write; acd drops them with a warning.

`shutdown.mode: destroy` stops every sandbox on shutdown instead. Golden
snapshots are kept either way. Changing an image or its boot args changes
the golden fingerprint, and acd rebuilds that golden snapshot on the next
start. Sandboxes and snapshots keep the image they were created from.

# Security model and hardening checklist

## Threat model

Sandboxes run arbitrary code chosen by agents, which are themselves driven by
untrusted input. Assume the code inside a sandbox is hostile and tries to:

1. escape the VM to the host or into another sandbox,
2. reach the host's networks: the LAN `10.253.0.0/24`, the tailnet
   (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`), cloud metadata, other sandboxes,
3. exhaust host resources (CPU, memory, disk, PIDs, bandwidth),
4. attack acd through the guest protocol,
5. read another tenant's sandboxes or snapshots through the API.

API clients are authenticated but not trusted beyond their own resources.
The host operator is trusted.

## Controls

Status: ✅ in place and covered by a test, 🔶 in place but not covered by an
automated test, ⏳ open.

### Isolation: one VM per sandbox

| Control | Status | Where |
| --- | --- | --- |
| Hardware virtualization (KVM): every sandbox has its own guest kernel | ✅ | `internal/vmm/firecracker` |
| Firecracker's minimal device model (virtio block, net and vsock only) | ✅ | driver |
| Firecracker's default seccomp filters (never disabled) | 🔶 | jailer args |
| jailer: per-VM chroot, unique uid/gid (`uid_base + slot`), no shared writable files | ✅ | driver, `TestBootSnapshotRestoreClones` |
| cgroup v2 per VM: `cpu.max` = vCPUs, `memory.max` = RAM + overhead, `pids.max=64` | 🔶 | driver |
| `RLIMIT_NOFILE` 1024 for the VMM | 🔶 | driver |
| Read-only shared base image; each VM writes only its private overlay | ✅ | driver, golden |
| Disk bandwidth limit (`limits.disk_bandwidth_mibps`) | 🔶 | driver rate limiter |
| Stale jails and cgroups are removed at startup | 🔶 | `cleanupStale` |
| Snapshot clones get a fresh hostname, clock and entropy mixed into the guest RNG | ✅ | `sandbox.configure`, `TestSnapshotFork` |
| The guest kernel reseeds its RNG at restore, before any of our code runs (Firecracker's VMGenID device; dmesg: "crng reseeded due to virtual machine fork"), so clones never share kernel random state | ✅ | `TestClonesHaveDistinctRandomness` |
| Desktop clones get a fresh browser renderer at identity time (the image's `reseed` hook), so pages do not share JavaScript RNG state (`Math.random`) across clones; `crypto.getRandomValues` reads the reseeded kernel | ✅ | `images/profiles/desktop.sh`, checked on three clones |
| Per-key audit log of every mutating action, restart-safe, without command text or file contents | ✅ | `internal/audit`, `TestAuditRecordsActionsPerKey` |
| Per-key egress allowlists by host name, through a per-sandbox resolver and a firewall that admits only answered addresses | ✅ | `internal/network/dnsallow`, `TestSandboxEgressPolicy/allowlist_limits_egress_to_named_hosts` |
| Resumed sandboxes get the host clock and fresh entropy again | ✅ | `sandbox.syncClock`, `TestResumeResyncsClock` |
| Host memory budget for live sandboxes (`limits.max_committed_memory_mib`) and a cap on all VMs together (`firecracker.cgroup_memory_max_mib`, `cgroup_cpu_weight`) | ✅ | `TestMemoryBudget`, driver |

### Network

| Control | Status | Where |
| --- | --- | --- |
| One network namespace per VM; tap only reachable inside it | ✅ | `internal/network` |
| Egress only via NAT through the uplink; denied: RFC 1918, CGNAT/Tailscale, link-local and metadata, loopback, multicast, ULA | ✅ | `TestSandboxEgressPolicy` |
| No traffic from sandboxes to the host itself (`input` dropped from `acv*`) | ✅ | same test (host LAN and tailnet IPs with sshd) |
| Sandboxes cannot reach each other | ✅ | same test |
| Bandwidth limit per direction (`limits.net_bandwidth_mbps`) | 🔶 | Firecracker rate limiter |
| No inbound connections to sandboxes | ✅ | no port forwarding exists |

### Guest protocol (agentd → acd)

| Control | Status | Where |
| --- | --- | --- |
| Frames capped at 4 MiB; malformed frames end the connection | ✅ | `internal/guest` tests |
| Unknown error codes and file types from the guest never panic acd | 🔶 | `sandbox/ops.go` |
| Output captured for the API is capped (1 MiB per stream); file reads capped (`max_file_bytes`) | ✅ | `TestExec`, `TestWriteFileLimit` |
| Guest error messages are passed through only for known error classes | ✅ | `api.classify` |

### Desktop images (screen and input)

| Control | Status | Where |
| --- | --- | --- |
| The screen is a virtual X server inside the guest: no new host device, no GPU, no inbound path; screenshots and input travel over the existing vsock protocol | ✅ | `guest/agentd/src/display`, `TestDesktopImage` |
| X listens on a Unix socket only (`-nolisten tcp`); the desktop runs as the unprivileged `agent` user with Chromium's own sandbox (user namespaces) on | ✅ | `display/session.rs`, `images/profiles/desktop.sh` |
| Input caps per call: 64 events, 4096 characters, 30 s of delays; actions are validated against the screen before reaching the guest | ✅ | `display/ops.rs`, `TestCompileActions` |
| Keys and buttons pressed by a failed input batch are released | 🔶 | `display/ops.rs` |
| Screenshots capped at 8 MiB in the guest and 16 MiB in acd, which never trusts the announced size | ✅ | `TestScreenshotCollectsChunksAndCapsSize` |
| Guest image bytes are served as `image/png` or `image/jpeg` with `nosniff` and a sandbox CSP | 🔶 | `api.screenshot` |
| Chromium's managed policy turns off sign-in, sync, update checks and background networking | 🔶 | `images/profiles/desktop.sh` |
| The live view's VNC server (x11vnc) listens on guest loopback only, starts on first use and runs as `agent`; acd reaches it through a vsock `Tunnel` whose only allowed target is `vnc`, never an address | ✅ | `display/vnc.rs`, `only_vnc_is_a_target` |
| Live views without control are view-only in acd, not just in the viewer: it parses the viewer's RFB messages, drops key, pointer, clipboard and resize messages, and closes the session on anything it cannot parse | ✅ | `internal/rfb`, `TestFilter`, `TestLiveViewIsViewOnlyWithoutControl` |
| Human control is a per-sandbox lock with a random holder secret, 30 s TTL and heartbeats; losing it stops input at the next message; agents' input fails with 409 while it is held | ✅ | `sandbox/control.go`, `TestControlExpiresWithoutHeartbeat` |
| The VNC server has no password: anything inside the guest can already drive its own X display, and nothing outside the guest can reach guest loopback | ✅ | `display/vnc.rs` |

### API and ingress

| Control | Status | Where |
| --- | --- | --- |
| acd listens on loopback only; a non-loopback `listen` logs a warning | 🔶 | `cmd/acd` |
| Public ingress only through Cloudflare Tunnel (outbound-only connection) | ✅ | `deploy/agent-comp-tunnel.service`, `scripts/host/smoke-api.sh` through the tunnel |
| Bearer API keys: 256-bit random, stored as SHA-256 digests, compared in constant time, reload on SIGHUP | ✅ | `internal/auth` |
| One key name per agent or person; several keys per name for gapless rotation; `acctl keys` shows only digest prefixes | ✅ | `TestAppendAndRemoveKeys`, `TestKeyRotationAndRevocation` |
| Revoking a name's last key stops its sandboxes and deletes its snapshots at the next reload (and at startup) | ✅ | `TestRevokeOwnerRemovesOnlyThatOwner`, `TestKeyRotationAndRevocation` |
| `acctl keygen -o` writes new tokens to a fresh root-only file, never to a terminal or argv | ✅ | `cmd/acctl/keys.go` |
| Every resource is owned by a key; other keys get 404 (REST, WebSocket and MCP) | ✅ | `TestOwnershipIsolation`, `TestToolsOverHTTP` |
| MCP tools take the owner from a header the auth middleware always overwrites | ✅ | `TestToolsOverHTTP` (spoofed header) |
| Per-key rate limit and quotas (sandboxes, snapshots, vCPU, memory, disk, TTL, exec timeout) | ✅ | `TestRateLimit`, `TestQuotas` |
| JSON bodies capped at 8 MiB with unknown fields rejected | ✅ | `TestCreateErrors` |
| 500 responses never include internal error text | 🔶 | `api.fail` |
| Metrics on a separate loopback listener, never routed through the tunnel | 🔶 | `metrics_listen` |
| Request IDs (Cloudflare ray id when present) in every log line and response | ✅ | `TestAuth` |

### Host and operations

| Control | Status | Where |
| --- | --- | --- |
| acd runs as the unprivileged user `agentcomp` with no capabilities, `NoNewPrivileges`, a `@system-service` syscall filter, `PrivateDevices`, `ProtectSystem=strict`, `RestrictNamespaces` and `MemoryDenyWriteExecute` | ✅ | `deploy/acd.service`, verified live (CapEff 0) |
| Root work (jailer, cgroups, namespaces, nftables, VM files) happens only in acvmm, which serves a fixed set of operations on a socket only `agentcomp` and root may use (checked with `SO_PEERCRED`), derives every path itself, opens saved VMs with `openat2(RESOLVE_BENEATH\|NO_SYMLINKS)` and accepts only root-owned read-only VM files, so acd cannot point it at other files | ✅ | `internal/vmm/remote`, `TestOpenDirStaysInsideItsRoot`, `TestOpenSavedRejectsUnsafeFiles`, `TestOnlyTheClientUserMayConnect` |
| vsock connections are opened by acvmm and passed to acd as file descriptors; guest traffic never passes through the helper | ✅ | `remote.Client.DialVsock` |
| cloudflared runs as a dynamic user with heavy sandboxing; the token is a systemd credential, never in argv or the environment | 🔶 | `deploy/agent-comp-tunnel.service` |
| No secrets in the repo or in shared agent memory; the tunnel token lives in root-only `/etc/agent-comp/tunnel-token` | ✅ | process rule, `.gitignore` |
| The smoke test reads the API key from a file and passes it to curl through a 0600 header file | 🔶 | `scripts/host/smoke-api.sh` |
| Base image has no SSH host keys, apt lists or machine-id baked in | 🔶 | `images/build-base.sh` |
| Package manifest recorded per image build | 🔶 | `base.manifest` |
| Dependency vulnerability and license checks (`make audit`) on every push and weekly | ✅ | `.github/workflows/ci.yml` |
| CI actions pinned by commit SHA, read-only `GITHUB_TOKEN` by default, no persisted checkout credentials, Dependabot for actions, Go and Cargo | 🔶 | `.github/` |
| Checkpoints and user snapshots (guest memory and disks) live under `data_dir` in directories shared only between root and the `agentcomp` group; the VM files in them are root's and read-only. Checkpoints are deleted once restored, and records carry key names, never keys | ✅ | `sandbox.Checkpoint`, `TestCheckpointRestoresSandboxes` |
| A restored sandbox gets a new network namespace with the same egress policy | ✅ | `TestSandboxEgressPolicy` |
| Firecracker runs in its own PID namespace (jailer `--new-pid-ns`) and is tracked by pidfd, so signals never reach a reused pid | ✅ | `internal/vmm/firecracker`, `TestAdoptAfterCrash` |
| A VM is adopted after an acd restart only if its pid, start time, uid and cgroup all match its record; anything else in the VM cgroup tree is killed | ✅ | `TestAdoptAfterCrash`, `TestVMsOfACrashedProcessAreKilled` |
| An adopted sandbox keeps its namespace and egress policy (checked after SIGTERM and SIGKILL of acd) | ✅ | `TestAdoptAfterCrash` |
| Disk-space guard: new sandboxes and snapshots are refused below a reserve, so a full disk cannot stop existing sandboxes from being saved; level exported as a metric and in /healthz | ✅ | `internal/diskguard`, `TestCriticalDiskRefusesNewSandboxesAndSnapshotsOnly`, release-check |
| No self-hosted CI runner: nothing from GitHub can run code on the KVM host; integration tests run over SSH | ✅ | `docs/DEPLOY.md` |

## Open items

- acvmm still runs as root with broad capabilities (jailer needs them). A
  compromised acd can ask it to start, stop and save VMs within the configured
  limits, but nothing else.
- Per-key bandwidth accounting.
- Egress allowlists filter by address: a CDN address shared by an allowed
  host and other sites admits those sites too.
- Image signing and an SBOM for `base.ext4` and `desktop.ext4`.
- Desktop clones share the browser process from the golden snapshot (its
  profile and in-memory state). Its renderers' JavaScript RNG is handled
  (see above), but other long-lived processes in a golden image keep any
  userspace random state they had.
- A persistent audit log of API actions per key.
- The per-VM cgroups live under a top-level `agent-comp` cgroup instead of a
  systemd-delegated subtree.

# Configuration

acd reads its host configuration from `/etc/agent-comp/acd.yaml`. The example below is the repository reference. Keep the API and metrics bound to loopback; expose only the API through the tunnel.

## Reference configuration

```yaml
# acd configuration. Every key is optional except images; values shown are the
# defaults. Install as /etc/agent-comp/acd.yaml.

# Keep the API on loopback: public ingress goes through the Cloudflare tunnel.
listen: 127.0.0.1:8080
# Prometheus metrics; empty disables. Never expose this through the tunnel.
metrics_listen: 127.0.0.1:9464
data_dir: /var/lib/agent-comp

firecracker:
  binary: /usr/local/bin/firecracker
  jailer_binary: /usr/local/bin/jailer
  # Keep under data_dir: images and jails must be on one mount for hard links.
  chroot_base: /var/lib/agent-comp/jailer
  uid_base: 200000
  cgroup_parent: agent-comp
  # Caps for all VMs together (memory.max and cpu.weight of cgroup_parent),
  # so co-hosted services keep their share. 0 leaves them unset.
  cgroup_memory_max_mib: 0
  cgroup_cpu_weight: 0

images:
  - name: base
    kernel: /var/lib/agent-comp/images/vmlinux
    rootfs: /var/lib/agent-comp/images/base.ext4
    # boot_args defaults to booting agentd as init.
  # A computer with a screen and a browser (make image-desktop). Images may
  # override the default shape and pool size; display images need at least
  # 768 MiB. Remove this entry if desktop.ext4 is not built.
  # - name: desktop
  #   kernel: /var/lib/agent-comp/images/vmlinux
  #   rootfs: /var/lib/agent-comp/images/desktop.ext4
  #   display: {width: 1280, height: 800}
  #   sandbox: {memory_mib: 1024}
  #   pool_size: 1

sandbox:
  vcpu: 1
  memory_mib: 256
  disk_mib: 2048
  ttl: 1h
  idle_timeout: 15m

limits:
  max_sandboxes: 64
  max_sandboxes_per_key: 16
  max_snapshots_per_key: 8
  max_vcpu: 2
  max_memory_mib: 2048
  max_disk_mib: 16384
  max_ttl: 24h
  max_exec_timeout: 30m
  max_file_bytes: 67108864
  # Summed memory of all live sandboxes; 0 means unlimited.
  max_committed_memory_mib: 0
  requests_per_second: 20
  request_burst: 40
  disk_bandwidth_mibps: 200
  net_bandwidth_mbps: 200

pool:
  # Paused, pre-restored VMs kept per image at its default shape, unless the
  # image sets pool_size.
  size: 4
  refill_concurrency: 2

network:
  enabled: true
  cidr: 10.200.0.0/16
  # uplink: eth0   # default: the default route's interface
  nameservers: [8.8.8.8, 1.0.0.1]
  # deny_cidrs defaults to private, link-local, CGNAT/Tailscale and metadata ranges.

auth:
  # One "name:sha256hex" line per key. Create keys with:
  #   acctl keygen -append /etc/agent-comp/api-keys NAME
  # list with acctl keys, remove with acctl revoke,
  # then reload with: systemctl reload acd (SIGHUP).
  api_keys_file: /etc/agent-comp/api-keys

# Each sandbox keeps its recent activity (commands, file transfers, screen
# actions, lifecycle) in memory for acctl ui and GET /v1/sandboxes/{id}/events.
activity:
  max_events: 1000
  # true records only the length of text typed on a screen, not the text.
  redact_text: false

# What happens to sandboxes when acd stops (systemctl restart, upgrades).
# auto leaves their VMs running for the next acd to adopt (nothing pauses,
# guest connections stay open) and saves them to data_dir/checkpoints
# instead when the host itself is shutting down. detach and checkpoint force
# one or the other; destroy stops them all. A crash adopts too: VMs outlive
# acd. Only a host crash or power loss loses running sandboxes.
shutdown:
  mode: auto
  # Sandboxes not saved within this are destroyed. Keep it below the unit's
  # TimeoutStopSec. Saving runs at roughly 100-250 MiB/s of guest memory on
  # the dev host (docs/BENCHMARKS.md): allow about 8 s per GiB committed.
  timeout: 2m
  concurrency: 2
  # Also save a sandbox once it has stayed paused this long, so a crash or
  # host reboot brings it back paused. 0 disables.
  checkpoint_paused_after: 1m

# A durable log of what each API key did (data_dir/audit, one file per day):
# creates, deletes, commands (as length and hash, never text), file writes,
# screen actions, human control, stops and revocations. GET /v1/audit and
# acctl audit show a key its own entries.
audit:
  enabled: true
  retention: 2160h  # 90 days

# Free space on the filesystem holding data_dir, where snapshots, checkpoints,
# VM disks and the audit log all live. Below warn_free acd logs a warning;
# below reserve_free it also refuses new sandboxes and snapshots, so what is
# left goes to saving the sandboxes that exist. agentcomp_disk_level (0 ok,
# 1 low, 2 critical) and /healthz report it. Sizes take KiB/MiB/GiB/TiB.
disk:
  warn_free: 10GiB
  reserve_free: 4GiB

# Limit some keys' sandboxes to named hosts. Their DNS goes to a resolver in
# the sandbox's namespace that answers only these names, and their firewall
# admits only the addresses it answered with (for the record's TTL, at least
# 30 s), so other names, other resolvers and hard-coded IPs do not work. Keys
# not listed keep the default policy. Changes apply to new sandboxes.
# egress:
#   keys:
#     ci-smoke:
#       allow: [pypi.org, files.pythonhosted.org, "*.github.com"]

# acd runs without privileges as helper.user and asks acvmm, the privileged
# VM helper (acvmm.service), to run VMs and their network over this socket.
# Set socket to "" to run everything in acd as root instead (tests do).
helper:
  socket: /run/agent-comp/vmm.sock
  user: agentcomp
```

## Operational behavior

Key reload uses SIGHUP (`systemctl reload acd`). Give each agent its own key name: a name may hold several keys so you can rotate without downtime (`acctl keygen` for the same name, then `acctl revoke -id`). When a name's last key is revoked, the reload stops its sandboxes and deletes its snapshots. A restart for a configuration change leaves live sandboxes running and the new process adopts them (`shutdown.mode`); a sandbox whose image was removed from the configuration is stopped. User snapshots survive restarts. The installer preserves existing configuration files, so review new defaults when upgrading.

## Activity log

Every sandbox keeps its last `activity.max_events` events in memory: the commands it ran (the command line, exit code, duration and output sizes, never the output), the files read and written (path and size), every screen action, and lifecycle changes. They power the timeline in `acctl ui`, `acctl events` and the [events API](api.html#activity). Like sandboxes, the log lives only as long as acd runs.

Text typed on a screen is recorded up to 256 characters, which is useful for following an agent but may capture whatever it types, including passwords. Set `activity.redact_text: true` to record only how many characters were typed. Commands are recorded in full (up to 1 KiB), so keep secrets out of command lines and pass them through `env` instead.

## Sizing and quotas

Pool size is per image at that image's default shape; an image's `pool_size` overrides `pool.size`. `limits.max_committed_memory_mib` refuses new sandboxes once the memory of live ones would pass it, and `firecracker.cgroup_memory_max_mib` caps the VMs' actual memory together, which protects other services on a shared host.

## Desktop images

An image with `display` boots with a virtual screen: agentd starts Xvfb and the image's desktop session (openbox and Chromium in `make image-desktop`) before the golden snapshot, so sandboxes and pooled VMs start with the browser already open. Screenshots and input go through `GET /v1/sandboxes/{id}/screenshot`, `POST /v1/sandboxes/{id}/computer` and the MCP `computer_action` tool. Give display images at least 768 MiB (1024 is comfortable) and a small pool; each idle pooled desktop costs about 25 MiB of host memory and an active one about 80-300 MiB on the dev host. Resource caps and per-key quotas are upper bounds, not a guarantee that the host can support all combinations concurrently. Measure on the target host before increasing concurrency.

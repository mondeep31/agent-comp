# Architecture

agent-comp is a single-host control plane for hardware-isolated agent computers. It uses Firecracker directly, a Go host service, and a Rust guest agent.

## The request path

```text
Agent / acctl / MCP client        person: browser → acctl ui (loopback, holds the key)
          │ HTTPS or WebSocket                 │
          └──────────────┬─────────────────────┘
                 Cloudflare Tunnel
                         │ loopback
                     acd (Go, unprivileged user agentcomp)
                         ├── authentication + quotas
                         ├── sandbox lifecycle + warm pool
                         ├── snapshots + images
                         ├── activity log + human control lock
                         └── live-view bridge (RFB input filter)
                                        │ unix socket: narrow VM requests
                     acvmm (Go, root, VM helper)
                         └── Firecracker driver + network namespaces
                                        │ vsock (connections passed to acd)
                             microVM → agentd (Rust, PID 1)
                                        ├── shell / process execution
                                        ├── files / guest configuration
                                        └── screen, input, VNC tunnel (desktop images)
```

The tunnel carries control requests. Sandbox outbound traffic uses its own network namespace and NAT path, with an internal-network deny policy.

## Components

| Component | Responsibility | Source |
| --- | --- | --- |
| acd | API, service assembly, lifecycle; runs without privileges | `cmd/acd`, `internal/daemon` |
| acvmm | Privileged VM helper: runs VMs and their networks for acd, adopts them across restarts | `cmd/acvmm`, `internal/vmm/remote` |
| acctl | CLI and stdio MCP bridge | `cmd/acctl` |
| agentd | Init, exec, files, post-restore configuration | `guest/agentd` |
| Sandbox manager | Ownership, state, TTL, quotas | `internal/sandbox` |
| Warm pool | Pre-restore, prewarm, pause, refill | `internal/pool` |
| VM driver | Firecracker, jailer, cgroups, overlays | `internal/vmm` |
| Networking | Namespaces, address allocation, nftables | `internal/network` |
| Guest protocol | Length-prefixed protobuf over vsock | `proto`, `internal/guest` |
| Activity log | Per-sandbox ring of commands, files, screen actions, lifecycle | `internal/activity`, `internal/sandbox/activity.go` |
| Live view | Control lock, VNC tunnel, view-only input filter | `internal/sandbox/control.go`, `internal/rfb`, `guest/agentd/src/display/vnc.rs` |
| Watch UI | Local web page and API proxy behind `acctl ui` | `internal/ui` |

## Why snapshots and a pool

A golden snapshot is built once for an image and resource shape. Restoring file-backed memory avoids a full boot. A background pool goes further: it restores a guest, waits for the first agent response to fault in pages, and pauses it until allocation.

On allocation, agentd receives fresh hostname, clock, entropy, and networking configuration. Golden snapshot fingerprints invalidate reuse when image or boot configuration changes.

## Storage and isolation

A shared base image is read-only. Each VM gets a private sparse writable drive; agentd mounts the guest overlay. This works on ext4 without requiring reflink support. File-backed snapshot memory shares clean pages through the host page cache, while writes become private.

Every sandbox has its own guest kernel, jail, UID/GID, resource limits, and network namespace. See [the security controls and their verification status](security.html).

## Boundaries of v1

The platform runs on one host. Sandboxes are headless Linux by default; images with a `display` add a virtual screen (Xvfb, openbox and Chromium) that agentd captures and drives natively over X11, exposed as the screenshot and computer endpoints and the MCP `computer_action` tool. People watch through `acctl ui`: screenshots that never wake a paused sandbox, the activity stream, and a live VNC view (x11vnc in the guest, reached over vsock, never the guest network) that is view-only unless the viewer takes control. Multi-host scheduling and production capacity planning remain future work. Running sandboxes outlive acd and acvmm (their VMs run detached and the next process adopts them), and user snapshots and saved sandboxes are kept on the host's disk; they are not backups, and a host failure loses running sandboxes.

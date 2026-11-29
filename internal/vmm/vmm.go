// Package vmm defines the hypervisor-agnostic interface the sandbox manager uses
// to run microVMs. Firecracker is the only implementation today; Kata or Cloud
// Hypervisor can be added behind the same interface.
package vmm

import (
	"context"
	"errors"
	"net"
)

// ErrNotRunning is returned for operations on a VM whose process has exited.
var ErrNotRunning = errors.New("vm is not running")

// Machine is the CPU and memory shape of a VM. It is fixed for the VM's lifetime
// and baked into any snapshot taken from it.
type Machine struct {
	VCPU      int
	MemoryMiB int
}

// Network attaches the VM to a tap device inside a network namespace.
type Network struct {
	// NetNSPath is the namespace the VMM is placed in, e.g. /var/run/netns/ac-1234.
	NetNSPath string
	// TapName is the tap device inside NetNSPath.
	TapName  string
	GuestMAC string
	// BandwidthMbps limits rx and tx each; 0 disables.
	BandwidthMbps int
}

// NetworkProvider hands out per-VM network attachments.
//
// Snapshot clones keep the guest's network configuration from the golden VM,
// so every attachment must look identical from inside the guest (same tap
// name, guest address and gateway) and differ only on the host side.
type NetworkProvider interface {
	Attach(ctx context.Context, id string) (*Network, error)
	// Detach releases everything Attach created. It is idempotent.
	Detach(ctx context.Context, id string) error
	// KernelArgs configures the guest side at first boot, e.g. "ac.ip=... ac.gw=...".
	KernelArgs() string
}

// Disks are host paths. The driver links them into the VM's chroot under fixed
// names, so every clone sees the same guest-side paths.
type Disks struct {
	// RootfsBase is shared read-only between all VMs of an image.
	RootfsBase string
	// Overlay is the source of the VM's private writable disk: for a restore,
	// a saved VM's overlay, which the driver copies (or moves, with
	// TakeOverlay) into the VM. Boot creates an empty disk of OverlayMiB
	// instead.
	Overlay    string
	OverlayMiB int
	// TakeOverlay moves Overlay into the VM instead of copying it, for a
	// saved VM that is restored once and then deleted.
	TakeOverlay bool
	// BandwidthMiBps limits the overlay disk; 0 disables.
	BandwidthMiBps int
}

// BootSpec describes a VM that is cold booted from a kernel.
type BootSpec struct {
	ID string
	// Image names the configured image Kernel and RootfsBase come from; a
	// remote driver resolves the paths itself from the name.
	Image    string
	Kernel   string
	BootArgs string
	Machine  Machine
	Disks    Disks
	// Network is optional.
	Network *Network
}

// SnapshotFiles locates a full snapshot on the host.
type SnapshotFiles struct {
	State  string
	Memory string
}

// SavedVM is a directory holding everything needed to restore a VM: its
// state and memory, a copy of its writable disk and a link to the exact base
// disk it ran on.
type SavedVM struct {
	Dir string
}

// Files of a saved VM.
func (s SavedVM) Files() SnapshotFiles {
	return SnapshotFiles{State: s.Path("vm.snap"), Memory: s.Path("vm.mem")}
}

// Overlay is the saved writable disk.
func (s SavedVM) Overlay() string { return s.Path("overlay.ext4") }

// Rootfs is the saved link to the base disk.
func (s SavedVM) Rootfs() string { return s.Path("rootfs.ext4") }

// Path names a file in the directory.
func (s SavedVM) Path(name string) string { return s.Dir + "/" + name }

// RestoreSpec describes a VM restored from a snapshot. Machine shape, kernel and
// boot args come from the snapshot.
type RestoreSpec struct {
	ID string
	// Image names the image the snapshot was taken from.
	Image    string
	Snapshot SnapshotFiles
	Machine  Machine
	Disks    Disks
	Network  *Network
	// Resume starts the vCPUs right after loading; otherwise the VM stays paused.
	Resume bool
}

// EgressRestricter limits a VM's outbound traffic to named hosts.
type EgressRestricter interface {
	// Restrict lets the VM reach only the given names ("host" or
	// "*.domain"), resolved through a resolver in its namespace. It applies
	// to a VM that is attached but has not run any user code yet.
	Restrict(ctx context.Context, id string, allow []string) error
}

// Adoptable is a VM a previous process left running.
type Adoptable struct {
	ID string
	// PID is the VMM's host pid; NetNS the namespace path it was started in.
	PID   int
	NetNS string
}

// Adopter takes over VMs that outlived the process that started them.
type Adopter interface {
	// Adoptable lists the leftover VMs that can still be adopted.
	Adoptable() []Adoptable
	// Adopt takes over one and reports whether its vCPUs are paused.
	Adopt(ctx context.Context, id string) (vm VM, paused bool, err error)
	// ReleaseUnadopted stops every leftover VM nobody adopted.
	ReleaseUnadopted(ctx context.Context) []string
}

// Driver creates VMs.
type Driver interface {
	// Boot starts a VM from a kernel and returns once the guest is running.
	Boot(ctx context.Context, spec BootSpec) (VM, error)
	// Restore starts a VM from a snapshot.
	Restore(ctx context.Context, spec RestoreSpec) (VM, error)
}

// VM is one running (or paused) microVM.
type VM interface {
	ID() string
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	// Save writes a paused VM to dst.Dir, which must be new or empty: its
	// state, memory and base disk link, and its writable disk, copied or,
	// with takeOverlay, moved (the VM must then be stopped next).
	Save(ctx context.Context, dst SavedVM, takeOverlay bool) error
	// DialVsock opens a stream to a guest vsock port.
	DialVsock(ctx context.Context, port uint32) (net.Conn, error)
	// Console returns the most recent serial console and VMM output.
	Console() []byte
	// Done is closed when the VMM process exits.
	Done() <-chan struct{}
	// Stop kills the VMM and releases every host resource the driver created.
	Stop(ctx context.Context) error
}

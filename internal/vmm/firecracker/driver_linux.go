package firecracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mondeep31/agent-comp/internal/storage"
	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Guest-visible paths inside every chroot. They are identical for all VMs so a
// snapshot taken in one jail restores in any other.
const (
	chrootKernel   = "/vmlinux"
	chrootRootfs   = "/rootfs.ext4"
	chrootOverlay  = "/overlay.ext4"
	chrootSnapshot = "/vm.snap"
	chrootMemory   = "/vm.mem"
	chrootNewState = "/snapshot.state"
	chrootNewMem   = "/snapshot.mem"
	chrootAPISock  = "/api.sock"
	chrootVsock    = "/v.sock"
	guestCID       = 3
	cgroupRoot     = "/sys/fs/cgroup"
	// maxSocketPath is the longest unix socket path the kernel accepts.
	maxSocketPath = 107
	// memoryOverheadMiB covers the VMM process itself on top of guest RAM.
	memoryOverheadMiB = 96
)

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

type apiStep struct {
	path string
	body any
}

// Options configures the Firecracker driver.
type Options struct {
	FirecrackerBin string
	JailerBin      string
	ChrootBase     string
	UIDBase        int
	// CgroupParent is relative to /sys/fs/cgroup.
	CgroupParent string
	// MaxVMs bounds concurrently running VMs (one uid per VM).
	MaxVMs int
	// MemoryMaxMiB and CPUWeight are written to CgroupParent when non-zero,
	// capping all VMs together so co-hosted services keep their share.
	MemoryMaxMiB int
	CPUWeight    int
	ConsoleBytes int
	// Adopt keeps the VMs a previous process left running so they can be
	// taken over with Adopt; the rest are killed. Without it every leftover
	// VM is killed at startup.
	Adopt  bool
	Logger *slog.Logger
}

// Driver runs Firecracker VMs under jailer.
type Driver struct {
	opts  Options
	log   *slog.Logger
	mu    sync.Mutex
	slots []bool
	// adoptable holds VMs left by a previous process, verified and waiting
	// to be adopted or released.
	adoptable map[string]*jailedVM
}

var _ vmm.Driver = (*Driver)(nil)

// New validates the host and prepares the parent cgroup. It must run as root.
func New(opts Options) (*Driver, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.ConsoleBytes <= 0 {
		opts.ConsoleBytes = 64 << 10
	}
	if opts.MaxVMs <= 0 {
		return nil, errors.New("firecracker: MaxVMs must be > 0")
	}
	for _, bin := range []string{opts.FirecrackerBin, opts.JailerBin} {
		if _, err := os.Stat(bin); err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("firecracker: jailer requires root")
	}
	if err := ensureCgroupParent(opts.CgroupParent, opts.MemoryMaxMiB, opts.CPUWeight); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.ChrootBase, 0o750); err != nil {
		return nil, err
	}
	d := &Driver{opts: opts, log: opts.Logger, slots: make([]bool, opts.MaxVMs), adoptable: map[string]*jailedVM{}}
	if opts.Adopt {
		d.findAdoptable()
	}
	d.cleanupStale()
	return d, nil
}

// findAdoptable collects the VMs a previous process left running whose
// record still matches a live VMM in the VM's own cgroup and uid.
func (d *Driver) findAdoptable() {
	jails := filepath.Join(d.opts.ChrootBase, filepath.Base(d.opts.FirecrackerBin))
	entries, _ := os.ReadDir(jails)
	for _, e := range entries {
		id := e.Name()
		if !idPattern.MatchString(id) {
			continue
		}
		m, err := d.reattach(id)
		if err != nil {
			d.log.Warn("not adopting leftover vm", "id", id, "err", err)
			continue
		}
		d.adoptable[id] = m
	}
}

// reattach rebuilds a jailedVM for a running VMM from its record.
func (d *Driver) reattach(id string) (*jailedVM, error) {
	jailDir := d.jailDir(id)
	rec, err := readRecord(filepath.Join(jailDir, vmRecordFile))
	if err != nil {
		return nil, err
	}
	if rec.ID != id || rec.Slot < 0 || rec.Slot >= len(d.slots) {
		return nil, fmt.Errorf("record names %q in slot %d", rec.ID, rec.Slot)
	}
	cgroup := filepath.Join(cgroupRoot, d.opts.CgroupParent, id)
	if err := rec.verify(d.opts.UIDBase+rec.Slot, cgroup); err != nil {
		return nil, err
	}
	proc, err := openProcess(rec.PID)
	if err != nil {
		return nil, err
	}
	// The pid may have exited and been reused between the check and the
	// pidfd; check again now that the pidfd pins it.
	if err := rec.verify(d.opts.UIDBase+rec.Slot, cgroup); err != nil {
		proc.close()
		return nil, err
	}
	d.mu.Lock()
	if d.slots[rec.Slot] {
		d.mu.Unlock()
		proc.close()
		return nil, fmt.Errorf("slot %d is taken twice", rec.Slot)
	}
	d.slots[rec.Slot] = true
	d.mu.Unlock()
	root := filepath.Join(jailDir, "root")
	return &jailedVM{
		id: id, driver: d, slot: rec.Slot, jailDir: jailDir, root: root, cgroup: cgroup,
		proc: proc, record: rec, api: newAPIClient(filepath.Join(root, chrootAPISock)),
	}, nil
}

// Adoptable lists the leftover VMs that can be adopted, with the pid that
// holds each one's network namespace.
func (d *Driver) Adoptable() []vmm.Adoptable {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]vmm.Adoptable, 0, len(d.adoptable))
	for id, m := range d.adoptable {
		out = append(out, vmm.Adoptable{ID: id, PID: m.record.PID, NetNS: m.record.Net})
	}
	return out
}

// Adopt takes over a leftover VM. It reports whether the VM is paused.
func (d *Driver) Adopt(ctx context.Context, id string) (vmm.VM, bool, error) {
	d.mu.Lock()
	m := d.adoptable[id]
	delete(d.adoptable, id)
	d.mu.Unlock()
	if m == nil {
		return nil, false, fmt.Errorf("firecracker: no leftover vm %q", id)
	}
	paused, err := m.api.paused(ctx)
	if err != nil {
		m.fail(ctx, err)
		return nil, false, fmt.Errorf("firecracker: adopting %s: %w", id, err)
	}
	return m, paused, nil
}

// ReleaseUnadopted kills the leftover VMs nobody adopted and returns their ids.
func (d *Driver) ReleaseUnadopted(ctx context.Context) []string {
	d.mu.Lock()
	left := d.adoptable
	d.adoptable = map[string]*jailedVM{}
	d.mu.Unlock()
	ids := make([]string, 0, len(left))
	for id, m := range left {
		ids = append(ids, id)
		if err := m.Stop(ctx); err != nil {
			d.log.Error("stopping unadopted vm", "id", id, "err", err)
		}
		d.log.Info("stopped leftover vm nobody adopted", "id", id)
	}
	return ids
}

// cleanupStale kills the VMs a previous process left that are not kept for
// adoption, and removes their jails and cgroups. VMMs do not die with the
// process that started them, so they would otherwise run on, holding memory.
// Every VM lives in its own cgroup under CgroupParent, so cgroup.kill
// reaches all of them, including ones whose jail is already gone.
func (d *Driver) cleanupStale() {
	parent := filepath.Join(cgroupRoot, d.opts.CgroupParent)
	cgroups, _ := os.ReadDir(parent)
	for _, e := range cgroups {
		if !e.IsDir() || d.adoptable[e.Name()] != nil {
			continue
		}
		dir := filepath.Join(parent, e.Name())
		if err := killCgroup(dir); err != nil {
			d.log.Error("killing stale vm", "id", e.Name(), "err", err)
			continue
		}
		d.log.Warn("killed vm left by a previous process", "id", e.Name())
	}
	jails := filepath.Join(d.opts.ChrootBase, filepath.Base(d.opts.FirecrackerBin))
	entries, _ := os.ReadDir(jails)
	for _, e := range entries {
		if d.adoptable[e.Name()] != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(jails, e.Name())); err == nil {
			d.log.Info("removed stale jail", "id", e.Name())
		}
	}
}

// killCgroup kills every process in a cgroup v2 directory and removes it.
func killCgroup(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cgroup.kill: %w", err)
	}
	// The kernel delivers SIGKILL at once; the processes take a moment to go.
	var err error
	for range 200 {
		if err = os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("removing %s: %w", dir, err)
}

func ensureCgroupParent(parent string, memoryMaxMiB, cpuWeight int) error {
	controllers := []byte("+cpu +memory +pids")
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), controllers, 0o600); err != nil {
		return fmt.Errorf("enabling root cgroup controllers: %w", err)
	}
	dir := filepath.Join(cgroupRoot, parent)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating cgroup %s: %w", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), controllers, 0o600); err != nil {
		return fmt.Errorf("enabling controllers in %s: %w", dir, err)
	}
	memMax, weight := "max", "100"
	if memoryMaxMiB > 0 {
		memMax = strconv.FormatInt(int64(memoryMaxMiB)<<20, 10)
	}
	if cpuWeight > 0 {
		weight = strconv.Itoa(cpuWeight)
	}
	for file, v := range map[string]string{"memory.max": memMax, "cpu.weight": weight} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(v), 0o600); err != nil {
			return fmt.Errorf("setting %s in %s: %w", file, dir, err)
		}
	}
	return nil
}

func (d *Driver) allocSlot() (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, used := range d.slots {
		if !used {
			d.slots[i] = true
			return i, nil
		}
	}
	return 0, fmt.Errorf("firecracker: all %d VM slots in use", len(d.slots))
}

func (d *Driver) freeSlot(i int) {
	d.mu.Lock()
	d.slots[i] = false
	d.mu.Unlock()
}

func (d *Driver) jailDir(id string) string {
	return filepath.Join(d.opts.ChrootBase, filepath.Base(d.opts.FirecrackerBin), id)
}

// Boot cold boots a VM from a kernel.
func (d *Driver) Boot(ctx context.Context, spec vmm.BootSpec) (vmm.VM, error) {
	links := map[string]string{
		chrootKernel: spec.Kernel,
		chrootRootfs: spec.Disks.RootfsBase,
	}
	if spec.Disks.OverlayMiB <= 0 {
		return nil, errors.New("firecracker: boot needs Disks.OverlayMiB")
	}
	m, err := d.launch(ctx, spec.ID, spec.Machine, spec.Network, links, overlaySource{sizeMiB: spec.Disks.OverlayMiB})
	if err != nil {
		return nil, err
	}
	steps := []apiStep{
		{path: "/boot-source", body: bootSource{KernelImagePath: chrootKernel, BootArgs: spec.BootArgs}},
		{path: "/drives/rootfs", body: drive{
			DriveID:      "rootfs",
			PathOnHost:   chrootRootfs,
			IsRootDevice: true,
			IsReadOnly:   true,
		}},
		{path: "/drives/overlay", body: drive{
			DriveID:     "overlay",
			PathOnHost:  chrootOverlay,
			RateLimiter: bandwidthLimiter(int64(spec.Disks.BandwidthMiBps) << 20),
		}},
		{path: "/machine-config", body: machineConfig{VCPUCount: spec.Machine.VCPU, MemSizeMiB: spec.Machine.MemoryMiB}},
		{path: "/vsock", body: vsockDevice{GuestCID: guestCID, UDSPath: chrootVsock}},
		{path: "/entropy", body: struct{}{}},
	}
	if n := spec.Network; n != nil {
		limit := bandwidthLimiter(int64(n.BandwidthMbps) * 1_000_000 / 8)
		steps = append(steps, apiStep{path: "/network-interfaces/eth0", body: networkInterface{
			IfaceID:       "eth0",
			HostDevName:   n.TapName,
			GuestMAC:      n.GuestMAC,
			RxRateLimiter: limit,
			TxRateLimiter: limit,
		}})
	}
	steps = append(steps, apiStep{path: "/actions", body: action{ActionType: "InstanceStart"}})

	for _, s := range steps {
		if err := m.api.put(ctx, s.path, s.body); err != nil {
			m.fail(ctx, err)
			return nil, err
		}
	}
	return m, nil
}

// Restore starts a VM from a full snapshot.
func (d *Driver) Restore(ctx context.Context, spec vmm.RestoreSpec) (vmm.VM, error) {
	links := map[string]string{
		chrootSnapshot: spec.Snapshot.State,
		chrootMemory:   spec.Snapshot.Memory,
		chrootRootfs:   spec.Disks.RootfsBase,
	}
	src := overlaySource{path: spec.Disks.Overlay, take: spec.Disks.TakeOverlay}
	m, err := d.launch(ctx, spec.ID, spec.Machine, spec.Network, links, src)
	if err != nil {
		return nil, err
	}
	load := snapshotLoad{
		SnapshotPath: chrootSnapshot,
		MemBackend:   memBackend{BackendType: "File", BackendPath: chrootMemory},
		ResumeVM:     spec.Resume,
	}
	if err := m.api.put(ctx, "/snapshot/load", load); err != nil {
		m.fail(ctx, err)
		return nil, err
	}
	return m, nil
}

// overlaySource says where a VM's writable disk comes from: a new empty disk
// of sizeMiB, or a copy (or, with take, the file itself) of path.
type overlaySource struct {
	path    string
	take    bool
	sizeMiB int
}

// launch prepares the chroot, starts jailer and waits for the API socket.
func (d *Driver) launch(
	ctx context.Context,
	id string,
	machine vmm.Machine,
	network *vmm.Network,
	links map[string]string,
	overlay overlaySource,
) (*jailedVM, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("firecracker: invalid vm id %q", id)
	}
	if machine.VCPU < 1 || machine.MemoryMiB < 128 {
		return nil, fmt.Errorf("firecracker: invalid machine %+v", machine)
	}
	jailDir := d.jailDir(id)
	root := filepath.Join(jailDir, "root")
	// Unix socket paths are limited to 107 bytes; a longer chroot_base makes
	// every VM fail to start with a timeout, so say why up front.
	if p := filepath.Join(root, chrootAPISock); len(p) > maxSocketPath {
		return nil, fmt.Errorf("firecracker: socket path %s is %d bytes, over the %d-byte limit: shorten chroot_base", p, len(p), maxSocketPath)
	}
	slot, err := d.allocSlot()
	if err != nil {
		return nil, err
	}
	uid := d.opts.UIDBase + slot

	m := &jailedVM{
		id:      id,
		driver:  d,
		slot:    slot,
		jailDir: jailDir,
		root:    root,
		cgroup:  filepath.Join(cgroupRoot, d.opts.CgroupParent, id),
	}

	if err := m.prepareRoot(ctx, uid, links, overlay); err != nil {
		m.cleanupAfterSetupError(err)
		return nil, err
	}
	console, err := os.OpenFile(filepath.Join(jailDir, consoleFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		m.cleanupAfterSetupError(err)
		return nil, err
	}
	defer console.Close()

	args := []string{
		"--id", id,
		"--exec-file", d.opts.FirecrackerBin,
		"--uid", strconv.Itoa(uid),
		"--gid", strconv.Itoa(uid),
		"--chroot-base-dir", d.opts.ChrootBase,
		"--cgroup-version", "2",
		"--parent-cgroup", d.opts.CgroupParent,
		"--cgroup", fmt.Sprintf("cpu.max=%d 100000", machine.VCPU*100000),
		"--cgroup", fmt.Sprintf("memory.max=%d", int64(machine.MemoryMiB+memoryOverheadMiB)<<20),
		"--cgroup", "pids.max=64",
		"--resource-limit", "no-file=1024",
	}
	if network != nil {
		args = append(args, "--netns", network.NetNSPath)
	}
	// --new-pid-ns: jailer forks the VMM into its own PID namespace, writes
	// its host pid to firecracker.pid and exits. The VMM is not a child of
	// this process and outlives it, so a restarted acd can adopt it.
	args = append(args, "--new-pid-ns", "--", "--api-sock", chrootAPISock, "--level", "Warning")

	cmd := exec.CommandContext(ctx, d.opts.JailerBin, args...) //nolint:gosec // binary from operator config, args built here
	// The VMM inherits these: its console goes to a file, not to this process.
	cmd.Stdout = console
	cmd.Stderr = console
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		m.cleanupAfterSetupError(err)
		return nil, fmt.Errorf("jailer: %w; console: %s", err, tail(m.Console(), 512))
	}
	pid, err := readPID(filepath.Join(root, "firecracker.pid"), 5*time.Second)
	if err == nil {
		m.proc, err = openProcess(pid)
	}
	if err == nil {
		m.record = vmRecord{ID: id, Slot: slot, PID: pid}
		if network != nil {
			m.record.Net = network.NetNSPath
		}
		m.record.StartTicks, err = startTicks(pid)
	}
	if err == nil {
		err = writeRecord(filepath.Join(jailDir, vmRecordFile), m.record)
	}
	if err != nil {
		m.fail(ctx, err)
		return nil, fmt.Errorf("firecracker: %w; console: %s", err, tail(m.Console(), 512))
	}

	sock := filepath.Join(root, chrootAPISock)
	if err := waitForSocket(ctx, sock, m.proc.done); err != nil {
		m.fail(ctx, err)
		return nil, fmt.Errorf("%w; console: %s", err, tail(m.Console(), 512))
	}
	m.api = newAPIClient(sock)
	return m, nil
}

func (m *jailedVM) prepareRoot(ctx context.Context, uid int, links map[string]string, overlay overlaySource) error {
	if err := os.RemoveAll(m.jailDir); err != nil {
		return err
	}
	if err := os.MkdirAll(m.root, 0o750); err != nil {
		return err
	}
	if err := os.Chown(m.root, uid, uid); err != nil {
		return err
	}
	for name, src := range links {
		if err := storage.LinkOrCopy(src, filepath.Join(m.root, name)); err != nil {
			return fmt.Errorf("linking %s into chroot: %w", src, err)
		}
	}
	dst := filepath.Join(m.root, chrootOverlay)
	switch {
	case overlay.path == "":
		if err := storage.CreateExt4(ctx, dst, overlay.sizeMiB); err != nil {
			return err
		}
	case overlay.take && os.Rename(overlay.path, dst) == nil:
	default:
		if err := storage.CloneFile(overlay.path, dst); err != nil {
			return fmt.Errorf("placing overlay: %w", err)
		}
	}
	return os.Chown(dst, uid, uid)
}

// waitForSocket waits until Firecracker accepts connections on its API
// socket. The socket file appears at bind(), before listen(): a connection in
// between is refused, which under load (many VMs starting at once) is long
// enough to lose a race. So it waits for a successful connect, not the file.
func waitForSocket(ctx context.Context, path string, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	var d net.Dialer
	for {
		if _, err := os.Stat(path); err == nil {
			dctx, dcancel := context.WithTimeout(ctx, 100*time.Millisecond)
			c, err := d.DialContext(dctx, "unix", path)
			dcancel()
			if err == nil {
				_ = c.Close()
				return nil
			}
		}
		select {
		case <-done:
			return errors.New("firecracker exited before its API socket appeared")
		case <-ctx.Done():
			return fmt.Errorf("waiting for API socket: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// jailedVM is a running Firecracker VM inside its jailer chroot.
type jailedVM struct {
	id      string
	driver  *Driver
	slot    int
	jailDir string
	root    string
	cgroup  string
	proc    *process
	record  vmRecord
	api     *apiClient

	stopOnce sync.Once
	stopErr  error
}

var _ vmm.VM = (*jailedVM)(nil)

// closed is a done channel for a VM whose process was never tracked.
var closed = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

func (m *jailedVM) ID() string { return m.id }

// Console returns the tail of the VM's console log, trimming the file when
// it has grown past its cap.
func (m *jailedVM) Console() []byte {
	path := filepath.Join(m.jailDir, consoleFile)
	trimConsole(path)
	return consoleTail(path, int64(m.driver.opts.ConsoleBytes))
}

func (m *jailedVM) Done() <-chan struct{} {
	if m.proc == nil {
		return closed
	}
	return m.proc.done
}

func (m *jailedVM) running() error {
	select {
	case <-m.Done():
		return vmm.ErrNotRunning
	default:
		return nil
	}
}

func (m *jailedVM) Pause(ctx context.Context) error {
	if err := m.running(); err != nil {
		return err
	}
	return m.api.patch(ctx, "/vm", vmState{State: "Paused"})
}

func (m *jailedVM) Resume(ctx context.Context) error {
	if err := m.running(); err != nil {
		return err
	}
	return m.api.patch(ctx, "/vm", vmState{State: "Resumed"})
}

// Save writes the paused VM to dst.Dir; see vmm.VM.
func (m *jailedVM) Save(ctx context.Context, dst vmm.SavedVM, takeOverlay bool) error {
	if err := os.Mkdir(dst.Dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := m.snapshot(ctx, dst.Files()); err != nil {
		return err
	}
	if err := storage.LinkOrCopy(filepath.Join(m.root, chrootRootfs), dst.Rootfs()); err != nil {
		return fmt.Errorf("linking rootfs: %w", err)
	}
	src := filepath.Join(m.root, chrootOverlay)
	if takeOverlay && os.Rename(src, dst.Overlay()) == nil {
		return os.Chown(dst.Overlay(), 0, 0)
	}
	return storage.CloneFile(src, dst.Overlay())
}

func (m *jailedVM) snapshot(ctx context.Context, dst vmm.SnapshotFiles) error {
	if err := m.running(); err != nil {
		return err
	}
	for _, name := range []string{chrootNewState, chrootNewMem} {
		_ = os.Remove(filepath.Join(m.root, name))
	}
	req := snapshotCreate{SnapshotType: "Full", SnapshotPath: chrootNewState, MemFilePath: chrootNewMem}
	if err := m.api.put(ctx, "/snapshot/create", req); err != nil {
		return err
	}
	moves := map[string]string{chrootNewState: dst.State, chrootNewMem: dst.Memory}
	for src, to := range moves {
		from := filepath.Join(m.root, src)
		if err := os.Rename(from, to); err != nil {
			if err := storage.CloneFile(from, to); err != nil {
				return fmt.Errorf("moving snapshot file: %w", err)
			}
			_ = os.Remove(from)
		}
		if err := os.Chown(to, 0, 0); err != nil {
			return err
		}
		// Snapshots are shared read-only by every jailed uid that restores them.
		if err := os.Chmod(to, 0o444); err != nil { //nolint:gosec // see above
			return err
		}
	}
	return nil
}

func (m *jailedVM) DialVsock(ctx context.Context, port uint32) (net.Conn, error) {
	if err := m.running(); err != nil {
		return nil, err
	}
	return dialVsock(ctx, filepath.Join(m.root, chrootVsock), port)
}

func (m *jailedVM) Stop(ctx context.Context) error {
	m.stopOnce.Do(func() { m.stopErr = m.stop(ctx) })
	return m.stopErr
}

// fail tears the VM down after a setup error. Teardown must finish even if the
// caller's context is already cancelled.
func (m *jailedVM) fail(ctx context.Context, err error) {
	m.driver.log.Warn("vm setup failed", "vm", m.id, "err", err, "console", tail(m.Console(), 512))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if stopErr := m.Stop(ctx); stopErr != nil {
		m.driver.log.Error("vm teardown failed", "vm", m.id, "err", stopErr)
	}
}

func (m *jailedVM) cleanupAfterSetupError(cause error) {
	if err := m.cleanup(); err != nil {
		m.driver.log.Error("vm cleanup failed", "vm", m.id, "cause", cause, "err", err)
	}
}

func (m *jailedVM) stop(ctx context.Context) error {
	if m.api != nil {
		m.api.close()
	}
	if m.proc != nil {
		if err := m.proc.kill(); err != nil {
			return fmt.Errorf("killing vm %s: %w", m.id, err)
		}
		select {
		case <-m.proc.done:
		case <-ctx.Done():
			return fmt.Errorf("waiting for vm %s to exit: %w", m.id, ctx.Err())
		}
		m.proc.close()
	}
	return m.cleanup()
}

func (m *jailedVM) cleanup() error {
	defer m.driver.freeSlot(m.slot)
	var errs []error
	if err := os.RemoveAll(m.jailDir); err != nil {
		errs = append(errs, err)
	}
	// Anything still in the VM's cgroup (nothing, normally) dies with it.
	if err := killCgroup(m.cgroup); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return strings.TrimSpace(string(b))
}

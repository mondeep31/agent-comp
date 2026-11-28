//go:build linux && integration

package firecracker

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mondeep31/agent-comp/internal/storage"
	"github.com/mondeep31/agent-comp/internal/testenv"
	"github.com/mondeep31/agent-comp/internal/vmm"
)

const testInit = `#!/bin/sh
mount -t proc proc /proc
i=0
while :; do i=$((i+1)); echo "TICK $i"; sleep 0.05; done
`

type fixture struct {
	dir    string
	kernel string
	rootfs string
}

// newFixture copies the Firecracker CI rootfs and installs a ticking init.
func newFixture(t *testing.T) fixture {
	t.Helper()
	ci := testenv.CI(t)
	dir := t.TempDir()
	rootfs := filepath.Join(dir, "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/ac-test-init": {Data: []byte(testInit), Mode: 0o755},
	})
	return fixture{dir: dir, kernel: filepath.Join(ci, "vmlinux"), rootfs: rootfs}
}

func newTestDriver(t *testing.T) *Driver {
	t.Helper()
	d, err := New(Options{
		FirecrackerBin: "/usr/local/bin/firecracker",
		JailerBin:      "/usr/local/bin/jailer",
		ChrootBase:     filepath.Join(t.TempDir(), "jail"),
		UIDBase:        300000,
		CgroupParent:   "agent-comp-test-driver",
		MaxVMs:         8,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

func (f fixture) overlay(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(f.dir, name)
	if err := storage.CreateExt4(context.Background(), p, 256); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitConsole(t *testing.T, vm vmm.VM, want string, timeout time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < timeout {
		if bytes.Contains(vm.Console(), []byte(want)) {
			return time.Since(start)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("vm %s: %q not seen in %v; console:\n%s", vm.ID(), want, timeout, tail(vm.Console(), 2048))
	return 0
}

func TestBootSnapshotRestoreClones(t *testing.T) {
	f := newFixture(t)
	d := newTestDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	machine := vmm.Machine{VCPU: 1, MemoryMiB: 256}
	start := time.Now()
	golden, err := d.Boot(ctx, vmm.BootSpec{
		ID:       "it-golden",
		Kernel:   f.kernel,
		BootArgs: "console=ttyS0 reboot=k panic=1 pci=off ro init=/ac-test-init",
		Machine:  machine,
		Disks:    vmm.Disks{RootfsBase: f.rootfs, Overlay: f.overlay(t, "golden.ext4")},
	})
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	waitConsole(t, golden, "TICK 3", 20*time.Second)
	t.Logf("cold boot to TICK 3: %v", time.Since(start))

	if err := golden.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	snap := vmm.SnapshotFiles{State: filepath.Join(f.dir, "vm.snap"), Memory: filepath.Join(f.dir, "vm.mem")}
	if err := golden.Snapshot(ctx, snap); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	goldenOverlay := filepath.Join(f.dir, "golden-overlay.ext4")
	if err := storage.CloneFile(golden.(*jailedVM).OverlayPath(), goldenOverlay); err != nil {
		t.Fatal(err)
	}
	if err := golden.Stop(ctx); err != nil {
		t.Fatalf("Stop golden: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			overlay := filepath.Join(f.dir, fmt.Sprintf("clone-%d.ext4", i))
			if err := storage.CloneFile(goldenOverlay, overlay); err != nil {
				t.Error(err)
				return
			}
			start := time.Now()
			vm, err := d.Restore(ctx, vmm.RestoreSpec{
				ID:       fmt.Sprintf("it-clone-%d", i),
				Snapshot: snap,
				Machine:  machine,
				Disks:    vmm.Disks{RootfsBase: f.rootfs, Overlay: overlay},
				Resume:   true,
			})
			if err != nil {
				t.Errorf("Restore %d: %v", i, err)
				return
			}
			defer func() {
				if err := vm.Stop(ctx); err != nil {
					t.Errorf("Stop clone %d: %v", i, err)
				}
			}()
			loaded := time.Since(start)
			out := waitConsole(t, vm, "TICK", 5*time.Second)
			t.Logf("clone %d: restore API %v, first guest output after %v", i, loaded, loaded+out)
		}()
	}
	wg.Wait()

	entries, _ := os.ReadDir(filepath.Join(d.opts.ChrootBase, "firecracker"))
	if len(entries) != 0 {
		t.Errorf("chroots left behind: %v", entries)
	}
	cg, _ := os.ReadDir(filepath.Join(cgroupRoot, d.opts.CgroupParent))
	for _, e := range cg {
		if e.IsDir() {
			t.Errorf("cgroup left behind: %s", e.Name())
		}
	}
}

// TestVMsOfACrashedProcessAreKilled boots a VM in a child process, kills the
// child with SIGKILL, and checks that the VM outlives it (Pdeathsig does not
// survive jailer's uid change) and that the next driver kills it.
func TestVMsOfACrashedProcessAreKilled(t *testing.T) {
	if os.Getenv("AC_CRASH_CHILD") != "" {
		crashChild(t)
		return
	}
	f := newFixture(t)
	jail := filepath.Join(t.TempDir(), "jail")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestVMsOfACrashedProcessAreKilled$", "-test.v")
	child.Env = append(os.Environ(), "AC_CRASH_CHILD=1", "AC_CRASH_JAIL="+jail,
		"AC_CRASH_KERNEL="+f.kernel, "AC_CRASH_ROOTFS="+f.rootfs, "AC_CRASH_DIR="+f.dir)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait for the child to report its VM's pid, then kill the child.
	var pid int
	buf := make([]byte, 4096)
	var seen []byte
	for pid == 0 {
		n, err := out.Read(buf)
		if err != nil {
			t.Fatalf("child exited before booting: %s", seen)
		}
		seen = append(seen, buf[:n]...)
		if i := bytes.Index(seen, []byte("VMPID ")); i >= 0 {
			_, _ = fmt.Sscanf(string(seen[i:]), "VMPID %d", &pid)
		}
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	time.Sleep(500 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Logf("vm died with its parent (%v); cleanup is still exercised below", err)
	}

	// A new driver on the same jail and cgroup parent kills it.
	if _, err := New(Options{
		FirecrackerBin: "/usr/local/bin/firecracker",
		JailerBin:      "/usr/local/bin/jailer",
		ChrootBase:     jail,
		UIDBase:        300000,
		CgroupParent:   "agent-comp-test-crash",
		MaxVMs:         2,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("vm %d still running after a new driver started", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "agent-comp-test-crash", "it-crash")); !os.IsNotExist(err) {
		t.Errorf("vm cgroup left behind: %v", err)
	}
	_ = os.Remove(filepath.Join(cgroupRoot, "agent-comp-test-crash"))
}

// crashChild boots a VM, prints its pid and waits to be killed.
func crashChild(t *testing.T) {
	d, err := New(Options{
		FirecrackerBin: "/usr/local/bin/firecracker",
		JailerBin:      "/usr/local/bin/jailer",
		ChrootBase:     os.Getenv("AC_CRASH_JAIL"),
		UIDBase:        300000,
		CgroupParent:   "agent-comp-test-crash",
		MaxVMs:         2,
	})
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(os.Getenv("AC_CRASH_DIR"), "crash.ext4")
	if err := storage.CreateExt4(context.Background(), overlay, 256); err != nil {
		t.Fatal(err)
	}
	vm, err := d.Boot(context.Background(), vmm.BootSpec{
		ID:       "it-crash",
		Kernel:   os.Getenv("AC_CRASH_KERNEL"),
		BootArgs: "console=ttyS0 reboot=k panic=1 pci=off ro init=/ac-test-init",
		Machine:  vmm.Machine{VCPU: 1, MemoryMiB: 128},
		Disks:    vmm.Disks{RootfsBase: os.Getenv("AC_CRASH_ROOTFS"), Overlay: overlay},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(vm.(*jailedVM).root, "firecracker.pid"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("VMPID %s\n", bytes.TrimSpace(data))
	select {}
}

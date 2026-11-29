package remote

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/mondeep31/agent-comp/internal/vmm"
)

type fakeDriver struct{}

func (fakeDriver) Boot(context.Context, vmm.BootSpec) (vmm.VM, error) { return nil, errors.New("no") }

func (fakeDriver) Restore(context.Context, vmm.RestoreSpec) (vmm.VM, error) {
	return nil, errors.New("no")
}
func (fakeDriver) Adoptable() []vmm.Adoptable { return nil }
func (fakeDriver) Adopt(context.Context, string) (vmm.VM, bool, error) {
	return nil, false, errors.New("no")
}
func (fakeDriver) ReleaseUnadopted(context.Context) []string { return nil }

func newTestServer(t *testing.T, clientUID int) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := NewServer(ServerOptions{
		Driver:    fakeDriver{},
		Images:    map[string]Image{"base": {}},
		Roots:     map[string]string{"snapshots": filepath.Join(dir, "snapshots")},
		Staging:   filepath.Join(dir, "staging"),
		ClientUID: clientUID,
		ClientGID: os.Getgid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestOpenDirStaysInsideItsRoot(t *testing.T) {
	s, dir := newTestServer(t, os.Getuid())
	root := filepath.Join(dir, "snapshots")
	if err := os.MkdirAll(filepath.Join(root, "snap-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if fd, err := s.openDir("snapshots", "snap-1"); err != nil {
		t.Fatalf("plain directory: %v", err)
	} else {
		unix.Close(fd)
	}
	for name, c := range map[string]struct{ root, rel string }{
		"unknown root": {"etc", "snap-1"},
		"dot dot":      {"snapshots", "../outside"},
		"absolute":     {"snapshots", "/etc"},
		"symlink":      {"snapshots", "link"},
		"through link": {"snapshots", "link/x"},
		"empty":        {"snapshots", ""},
	} {
		if fd, err := s.openDir(c.root, c.rel); err == nil {
			unix.Close(fd)
			t.Errorf("%s: %s/%s opened", name, c.root, c.rel)
		}
	}
}

func TestOpenSavedRejectsUnsafeFiles(t *testing.T) {
	s, dir := newTestServer(t, os.Getuid())
	saved := filepath.Join(dir, "snapshots", "snap-1")
	if err := os.MkdirAll(saved, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vm.snap", "vm.mem", "rootfs.ext4", "overlay.ext4"} {
		if err := os.WriteFile(filepath.Join(saved, f), []byte("x"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	open := func() error {
		fd, err := s.openDir("snapshots", "snap-1")
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		_, _, closeAll, err := s.openSaved(fd, false)
		if err == nil {
			closeAll()
		}
		return err
	}
	if os.Getuid() == 0 {
		if err := open(); err != nil {
			t.Fatalf("root-owned read-only files: %v", err)
		}
	} else if err := open(); err == nil {
		t.Fatal("files not owned by root were accepted")
	}
	// A symlink in place of a file is refused whoever owns it.
	if err := os.Remove(filepath.Join(saved, "vm.mem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/shadow", filepath.Join(saved, "vm.mem")); err != nil {
		t.Fatal(err)
	}
	if err := open(); err == nil {
		t.Fatal("symlinked memory file accepted")
	}
}

func TestOnlyTheClientUserMayConnect(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may always connect")
	}
	for name, c := range map[string]struct {
		uid int
		ok  bool
	}{
		"client": {os.Getuid(), true},
		"other":  {os.Getuid() + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := newTestServer(t, c.uid)
			sock := filepath.Join(dir, "vmm.sock")
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { _ = s.Serve(ctx, l) }()
			client := &Client{socket: sock}
			_, err = client.call(t.Context(), request{Op: opPing})
			if (err == nil) != c.ok {
				t.Fatalf("ping err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestRequestsAreValidated(t *testing.T) {
	s, _ := newTestServer(t, os.Getuid())
	for name, req := range map[string]request{
		"bad id":        {Op: opPause, ID: "../x"},
		"unknown op":    {Op: "exec", ID: "sb-1"},
		"unknown image": {Op: opBoot, ID: "sb-1", Image: "nope"},
		"no vm":         {Op: opPause, ID: "sb-1"},
	} {
		if _, err := s.call(t.Context(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

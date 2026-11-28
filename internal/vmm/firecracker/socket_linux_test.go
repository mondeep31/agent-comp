//go:build linux

package firecracker

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestWaitForSocketWaitsForListen binds a socket (the file appears) and only
// listens later, as Firecracker does: waiting must not return in between.
func TestWaitForSocketWaitsForListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.sock")
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}

	got := make(chan error, 1)
	go func() { got <- waitForSocket(context.Background(), path, make(chan struct{})) }()
	select {
	case err := <-got:
		t.Fatalf("returned before listen(): %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := syscall.Listen(fd, 8); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not return after listen()")
	}
}

func TestWaitForSocketStopsWhenFirecrackerExits(t *testing.T) {
	done := make(chan struct{})
	close(done)
	if err := waitForSocket(context.Background(), filepath.Join(t.TempDir(), "missing.sock"), done); err == nil {
		t.Fatal("no error after exit")
	}
}

package firecracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mondeep31/agent-comp/internal/storage"
)

// Files the driver keeps beside a VM's chroot (in the jail directory, which
// the VM cannot see).
const (
	vmRecordFile = "vm.json"
	consoleFile  = "console.log"
	// consoleMax caps console.log; it is truncated to its tail when larger.
	consoleMax = 1 << 20
)

// vmRecord identifies a running VMM so a later process can adopt it.
type vmRecord struct {
	ID   string `json:"id"`
	Slot int    `json:"slot"`
	PID  int    `json:"pid"`
	// StartTicks is the VMM's start time from /proc/PID/stat, so a reused pid
	// is never mistaken for it.
	StartTicks uint64 `json:"start_ticks"`
	// Net is the VM's network namespace path, if it has one.
	Net string `json:"net,omitempty"`
	// Image and Shape are opaque to the driver; the caller records what the
	// VM is so an adopter can tell.
	Meta json.RawMessage `json:"meta,omitempty"`
}

// process tracks a VMM by pidfd, which works whether or not this process
// started it.
type process struct {
	pid  int
	fd   int
	done chan struct{}
}

// openProcess opens a pidfd for pid and closes done when the process exits.
func openProcess(pid int) (*process, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	p := &process{pid: pid, fd: fd, done: make(chan struct{})}
	go p.wait()
	return p, nil
}

func (p *process) wait() {
	defer close(p.done)
	fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}} //nolint:gosec // fds fit int32
	for {
		_, err := unix.Poll(fds, -1)
		if err == nil || !errors.Is(err, unix.EINTR) {
			return
		}
	}
}

// kill sends SIGKILL through the pidfd: never to a process that reused the pid.
func (p *process) kill() error {
	err := unix.PidfdSendSignal(p.fd, unix.SIGKILL, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

func (p *process) close() {
	_ = unix.Close(p.fd)
}

// startTicks reads a process's start time (field 22 of /proc/PID/stat).
func startTicks(pid int) (uint64, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	// The command name (field 2) is in parentheses and may contain spaces.
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return 0, errors.New("malformed stat")
	}
	fields := strings.Fields(string(data[i+1:]))
	// fields[0] is field 3 (state); start time is field 22.
	if len(fields) < 20 {
		return 0, errors.New("short stat")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

// verify checks that pid is still the VMM the record describes: the same
// start time, the expected uid and the VM's own cgroup.
func (r vmRecord) verify(uid int, cgroup string) error {
	ticks, err := startTicks(r.PID)
	if err != nil {
		return fmt.Errorf("vm %s: pid %d: %w", r.ID, r.PID, err)
	}
	if ticks != r.StartTicks {
		return fmt.Errorf("vm %s: pid %d was reused", r.ID, r.PID)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join("/proc", strconv.Itoa(r.PID)), &st); err != nil {
		return err
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("vm %s: pid %d runs as uid %d, want %d", r.ID, r.PID, st.Uid, uid)
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(r.PID), "cgroup"))
	if err != nil {
		return err
	}
	want := "0::" + strings.TrimPrefix(cgroup, cgroupRoot) + "\n"
	if string(data) != want {
		return fmt.Errorf("vm %s: pid %d is in cgroup %q, want %q", r.ID, r.PID, strings.TrimSpace(string(data)), strings.TrimSpace(want))
	}
	return nil
}

func writeRecord(path string, r vmRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return storage.WriteFileAtomic(path, data, 0o600)
}

func readRecord(path string) (vmRecord, error) {
	var r vmRecord
	data, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}

// readPID waits for jailer's pid file in the chroot.
func readPID(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid, nil
			}
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("no pid in %s", path)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// consoleTail returns up to n bytes from the end of a console file.
func consoleTail(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	off := max(st.Size()-n, 0)
	buf := make([]byte, st.Size()-off)
	k, _ := f.ReadAt(buf, off)
	return buf[:k]
}

// trimConsole keeps a console file under consoleMax by replacing it with its
// tail. Firecracker holds the file open with O_APPEND, so truncating and
// rewriting in place is safe for its later writes.
func trimConsole(path string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= consoleMax {
		return
	}
	keep := consoleTail(path, consoleMax/2)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	_, _ = f.Write(keep)
	_ = f.Close()
}

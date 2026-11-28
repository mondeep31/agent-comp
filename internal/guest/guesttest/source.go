package guesttest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	agentdv1 "github.com/mondeep31/agent-comp/gen/go/agentcomp/agentd/v1"

	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/pool"
)

// Source is a fake sandbox.VMSource. Restores from a snapshot get a copy of
// the snapshotted agent's state.
type Source struct {
	Dir string
	// Err, when set, fails every Acquire and Restore.
	Err error
	// RestoreErr, when set, fails RestoreAs; see SetRestoreErr.
	RestoreErr error

	n      atomic.Int64
	mu     sync.Mutex
	vms    []*VM
	states map[string]*Agent
	// Displays gives VMs of the named images a screen.
	Displays map[string]*agentdv1.Display
}

func NewSource(dir string) *Source {
	return &Source{Dir: dir, states: map[string]*Agent{}}
}

func (s *Source) newVM(key golden.Key, agent *Agent) (*pool.Instance, error) {
	return s.newVMAs(fmt.Sprintf("sb-test%04d", s.n.Add(1)), key, agent, false)
}

func (s *Source) newVMAs(id string, key golden.Key, agent *Agent, paused bool) (*pool.Instance, error) {
	if s.Err != nil {
		return nil, s.Err
	}
	overlay := filepath.Join(s.Dir, id+".ext4")
	if err := os.WriteFile(overlay, []byte("overlay"), 0o600); err != nil {
		return nil, err
	}
	// A restore under an existing id replaces the old VM's files.
	rootfs := filepath.Join(s.Dir, id+".rootfs")
	_ = os.Remove(rootfs)
	if err := os.WriteFile(rootfs, []byte("rootfs"), 0o400); err != nil {
		return nil, err
	}
	vm := NewVM(id, agent)
	vm.Overlay = overlay
	vm.Rootfs = rootfs
	vm.paused = paused
	vm.OnSnapshot = func(clone *Agent) (string, error) {
		token := fmt.Sprintf("state-%d", s.n.Add(1))
		s.mu.Lock()
		s.states[token] = clone
		s.mu.Unlock()
		return token, nil
	}
	s.mu.Lock()
	s.vms = append(s.vms, vm)
	s.mu.Unlock()
	return pool.NewInstance(id, key, vm, vm.Stop), nil
}

func (s *Source) Acquire(_ context.Context, key golden.Key) (*pool.Instance, error) {
	a := NewAgent()
	s.mu.Lock()
	a.Display = s.Displays[key.Image]
	s.mu.Unlock()
	return s.newVM(key, a)
}

func (s *Source) Restore(_ context.Context, snap *golden.Snapshot) (*pool.Instance, error) {
	agent, err := s.snapshotAgent(snap)
	if err != nil {
		return nil, err
	}
	return s.newVM(snap.Key, agent)
}

// RestoreAs restores with a given id. RestoreErr, when set, fails it.
func (s *Source) RestoreAs(_ context.Context, id string, snap *golden.Snapshot, opts pool.RestoreOptions) (*pool.Instance, error) {
	s.mu.Lock()
	rerr := s.RestoreErr
	s.mu.Unlock()
	if rerr != nil {
		return nil, rerr
	}
	agent, err := s.snapshotAgent(snap)
	if err != nil {
		return nil, err
	}
	return s.newVMAs(id, snap.Key, agent, !opts.Resume)
}

func (s *Source) snapshotAgent(snap *golden.Snapshot) (*Agent, error) {
	token, err := os.ReadFile(snap.Files.State)
	if err != nil {
		return nil, fmt.Errorf("guesttest: reading snapshot: %w", err)
	}
	s.mu.Lock()
	agent := s.states[string(token)]
	s.mu.Unlock()
	if agent == nil {
		return nil, fmt.Errorf("guesttest: unknown snapshot %s", snap.Files.State)
	}
	return agent.Clone(), nil
}

// SetRestoreErr makes RestoreAs fail with err; nil clears it.
func (s *Source) SetRestoreErr(err error) {
	s.mu.Lock()
	s.RestoreErr = err
	s.mu.Unlock()
}

// VMs returns every VM created so far.
func (s *Source) VMs() []*VM {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*VM(nil), s.vms...)
}

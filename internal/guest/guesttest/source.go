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
	if s.Err != nil {
		return nil, s.Err
	}
	id := fmt.Sprintf("sb-test%04d", s.n.Add(1))
	overlay := filepath.Join(s.Dir, id+".ext4")
	if err := os.WriteFile(overlay, []byte("overlay"), 0o600); err != nil {
		return nil, err
	}
	rootfs := filepath.Join(s.Dir, id+".rootfs")
	if err := os.WriteFile(rootfs, []byte("rootfs"), 0o400); err != nil {
		return nil, err
	}
	vm := NewVM(id, agent)
	vm.Overlay = overlay
	vm.Rootfs = rootfs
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
	return s.newVM(snap.Key, agent.Clone())
}

// VMs returns every VM created so far.
func (s *Source) VMs() []*VM {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*VM(nil), s.vms...)
}

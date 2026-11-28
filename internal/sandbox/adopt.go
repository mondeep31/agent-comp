package sandbox

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/pool"
)

const (
	recordVersion = 1
	// recordSeqGap skips sequence numbers after an adoption: events recorded
	// after the last flush were lost with the old process, and readers that
	// saw them must get "truncated" rather than different events under the
	// same numbers.
	recordSeqGap = 1 << 16
	// ReasonAdopted is the lifecycle reason recorded when a restarted acd
	// takes over a sandbox whose VM kept running.
	ReasonAdopted = "adopted after acd restart"
)

// sandboxRecord is a live sandbox's state file, kept so a new acd process
// can take over its VM if this one goes away without a clean shutdown.
type sandboxRecord struct {
	Version int              `json:"version"`
	Key     golden.Key       `json:"key"`
	Info    Info             `json:"info"`
	Events  []activity.Event `json:"events"`
}

func (m *Manager) recordPath(id string) string {
	return filepath.Join(m.opts.StateDir, id+".json")
}

// writeRecordLocked saves a sandbox's state file. sb.mu is held. Failures
// are logged: the sandbox keeps working, it just may not survive a crash.
func (m *Manager) writeRecordLocked(sb *sandbox) {
	if m.opts.StateDir == "" {
		return
	}
	info := sb.info
	info.HumanControl, info.LastActivity = false, nil
	events := sb.events.Tail(m.opts.Activity.MaxEvents)
	rec := sandboxRecord{Version: recordVersion, Key: sb.inst.Key, Info: info, Events: events}
	if err := writeJSON(m.recordPath(info.ID), rec); err != nil {
		m.log.Error("writing sandbox record", "id", info.ID, "err", err)
		return
	}
	sb.recordSeq = 0
	if n := len(events); n > 0 {
		sb.recordSeq = events[n-1].Seq
	}
}

// dropRecordLocked deletes a sandbox's state file. sb.mu is held.
func (m *Manager) dropRecordLocked(sb *sandbox) {
	if m.opts.StateDir == "" {
		return
	}
	if err := os.Remove(m.recordPath(sb.info.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Error("deleting sandbox record", "id", sb.info.ID, "err", err)
	}
}

// flushRecords rewrites the state files of sandboxes with new activity, so a
// crash loses at most one reap interval of their activity log.
func (m *Manager) flushRecords() {
	if m.opts.StateDir == "" {
		return
	}
	m.mu.Lock()
	all := slices.Collect(maps.Values(m.sandboxes))
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return
	}
	for _, sb := range all {
		sb.mu.Lock()
		if sb.info.State == StateRunning || sb.info.State == StatePaused {
			if e, ok := sb.events.Last(); ok && e.Seq != sb.recordSeq {
				m.writeRecordLocked(sb)
			}
		}
		sb.mu.Unlock()
	}
}

// AdoptFunc takes over the VM of a sandbox left by a previous process, if it
// is still running, and reports whether it is paused. It returns an error
// when the VM is gone or cannot be adopted.
type AdoptFunc func(ctx context.Context, id string, key golden.Key) (inst *pool.Instance, paused bool, err error)

// AdoptSandboxes takes over the sandboxes a previous acd process left
// running, from their state files, and returns how many it adopted. Their
// VMs never stopped: processes, memory, files and network connections inside
// the guest are as they were. Call it once at startup, before
// RestoreCheckpoints.
func (m *Manager) AdoptSandboxes(ctx context.Context, adopt AdoptFunc) int {
	if m.opts.StateDir == "" {
		return 0
	}
	if err := os.MkdirAll(m.opts.StateDir, 0o700); err != nil {
		m.log.Error("creating state dir", "err", err)
		return 0
	}
	entries, err := os.ReadDir(m.opts.StateDir)
	if err != nil {
		m.log.Error("reading state dir", "err", err)
		return 0
	}
	n := 0
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(id, ".") {
			continue
		}
		if err := m.adoptOne(ctx, id, adopt); err != nil {
			m.log.Info("not adopting sandbox", "id", id, "reason", err)
			continue
		}
		n++
	}
	if n > 0 {
		m.log.Info("adopted sandboxes", "count", n)
	}
	return n
}

func (m *Manager) adoptOne(ctx context.Context, id string, adopt AdoptFunc) error {
	var rec sandboxRecord
	if err := readJSON(m.recordPath(id), &rec); err != nil {
		return err
	}
	if rec.Version != recordVersion || rec.Info.ID != id {
		return errors.New("unusable record")
	}
	if rec.Info.State != StateRunning && rec.Info.State != StatePaused {
		return errors.New("recorded as " + string(rec.Info.State))
	}
	if _, ok := m.opts.Images[rec.Key.Image]; !ok {
		return errors.New("image " + rec.Key.Image + " is no longer configured")
	}
	inst, paused, err := adopt(ctx, id, rec.Key)
	if err != nil {
		return err
	}
	info := rec.Info
	info.State = StateRunning
	if paused {
		info.State = StatePaused
	}
	info.LastActiveAt = m.opts.Now()
	info.Warm = inst.Warm
	sb := &sandbox{inst: inst, info: info}
	sb.events = activity.NewLogFrom(m.opts.Activity.MaxEvents, m.opts.Now, rec.Events)
	sb.events.Skip(recordSeqGap)
	sb.lifecycle(info.State, ReasonAdopted)

	sb.mu.Lock()
	defer sb.mu.Unlock()
	// A save of this sandbox from before the restart is still valid only
	// while it stays paused.
	ckpt := filepath.Join(m.opts.CheckpointDir, id)
	if m.opts.CheckpointDir != "" {
		var saved checkpointRecord
		switch {
		case paused && readJSON(filepath.Join(ckpt, metaFile), &saved) == nil && m.checkSaved(saved.savedVM, ckpt) == nil:
			sb.saved = &saved.savedVM
		default:
			_ = os.RemoveAll(ckpt)
		}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.sandboxes[id] = sb
	m.mu.Unlock()
	m.writeRecordLocked(sb)
	if paused && sb.saved == nil {
		m.scheduleSave(ctx, sb)
	}
	go m.watch(context.WithoutCancel(ctx), sb)
	m.log.Info("sandbox adopted", "id", id, "owner", info.Owner, "state", info.State)
	return nil
}

// DropStaleRecords deletes the state files of sandboxes that were neither
// adopted nor restored. Call it after AdoptSandboxes and RestoreCheckpoints.
func (m *Manager) DropStaleRecords() {
	if m.opts.StateDir == "" {
		return
	}
	entries, _ := os.ReadDir(m.opts.StateDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		id, _ := strings.CutSuffix(e.Name(), ".json")
		if _, ok := m.sandboxes[id]; !ok {
			_ = os.Remove(filepath.Join(m.opts.StateDir, e.Name()))
		}
	}
}

// Detach ends this process's hold on its sandboxes without stopping them:
// their VMs keep running and their state files are up to date, so the next
// acd process adopts them. It replaces Close and Checkpoint on a restart
// that leaves the host up.
func (m *Manager) Detach() {
	m.mu.Lock()
	m.closed = true
	all := slices.Collect(maps.Values(m.sandboxes))
	m.sandboxes = map[string]*sandbox{}
	m.mu.Unlock()
	kept := 0
	for _, sb := range all {
		sb.mu.Lock()
		if sb.info.State == StateRunning || sb.info.State == StatePaused {
			m.writeRecordLocked(sb)
			kept++
		}
		sb.events.Close()
		sb.mu.Unlock()
	}
	m.log.Info("detached from sandboxes; their vms keep running", "count", kept)
}

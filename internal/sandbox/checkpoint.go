package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/pool"
)

const (
	// checkpointHeadroom is disk left free after checkpoints, beyond the
	// memory files themselves.
	checkpointHeadroom = 256 << 20
	// stopTimeout bounds destroying a VM that could not be checkpointed,
	// even after the shutdown deadline has passed.
	stopTimeout = 5 * time.Second
	// ReasonRestored is the lifecycle reason recorded after a restart.
	ReasonRestored = "restored after acd restart"
)

// checkpointRecord is a checkpointed sandbox's meta.json.
type checkpointRecord struct {
	savedVM
	Info   Info             `json:"info"`
	Events []activity.Event `json:"events"`
}

// Checkpoint saves every running or paused sandbox to CheckpointDir and
// destroys its VM, so RestoreCheckpoints in the next acd process can bring it
// back with its memory, disk, processes and records. It replaces Close on a
// normal shutdown. Sandboxes that cannot be saved (no disk space, an error,
// or ctx ending first) are destroyed as Close would. User snapshots are not
// touched.
func (m *Manager) Checkpoint(ctx context.Context) error {
	if m.opts.CheckpointDir == "" {
		m.Close(ctx)
		return nil
	}
	m.mu.Lock()
	m.closed = true
	all := slices.Collect(maps.Values(m.sandboxes))
	m.sandboxes = map[string]*sandbox{}
	m.mu.Unlock()
	if err := os.MkdirAll(m.opts.CheckpointDir, 0o700); err != nil {
		m.stopAll(ctx, all, "shutdown: "+err.Error())
		return fmt.Errorf("checkpoint: %w", err)
	}

	// Each checkpoint writes a full memory file; overlays are moved, not
	// copied. Small sandboxes go first, so a full disk loses the fewest.
	free, err := m.opts.FreeBytes(m.opts.CheckpointDir)
	if err != nil {
		m.stopAll(ctx, all, "shutdown: "+err.Error())
		return fmt.Errorf("checkpoint: %w", err)
	}
	budget := int64(free) - checkpointHeadroom //nolint:gosec // free space fits int64
	slices.SortFunc(all, func(a, b *sandbox) int {
		return cmp.Compare(a.info.MemoryMiB, b.info.MemoryMiB)
	})

	sem := make(chan struct{}, max(1, m.opts.CheckpointConcurrency))
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		saved, total int
	)
	for _, sb := range all {
		sb.mu.Lock()
		live := sb.info.State == StateRunning || sb.info.State == StatePaused
		need := int64(sb.info.MemoryMiB) << 20
		fits := need <= budget
		if live && fits {
			budget -= need
		}
		sb.mu.Unlock()
		if !live {
			continue
		}
		total++
		if !fits {
			m.stopAll(ctx, []*sandbox{sb}, "checkpoint failed: not enough disk space")
			continue
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				m.stopAll(ctx, []*sandbox{sb}, "checkpoint failed: shutdown deadline")
				return
			}
			if m.checkpointOne(ctx, sb) {
				mu.Lock()
				saved++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	m.log.Info("checkpointed sandboxes", "saved", saved, "live", total)
	if saved < total {
		return fmt.Errorf("checkpoint: %d of %d sandboxes could not be saved", total-saved, total)
	}
	return nil
}

// checkpointOne saves one sandbox and destroys its VM. It reports whether the
// sandbox was saved; if not, it has been stopped.
func (m *Manager) checkpointOne(ctx context.Context, sb *sandbox) bool {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	id, state := sb.info.ID, sb.info.State
	if state != StateRunning && state != StatePaused {
		return false
	}
	fail := func(err error) bool {
		m.log.Error("checkpointing sandbox", "id", id, "err", err)
		sctx, cancel := stopContext(ctx)
		defer cancel()
		m.stopLocked(sctx, sb, "checkpoint failed: "+err.Error())
		return false
	}
	if ctx.Err() != nil {
		return fail(errors.New("shutdown deadline"))
	}
	if state == StateRunning {
		if err := sb.inst.VM.Pause(ctx); err != nil {
			return fail(fmt.Errorf("pausing: %w", err))
		}
	}
	switch {
	case sb.saved != nil:
		// Paused and already on disk: only the record can have changed.
		if err := m.writeRecord(filepath.Join(m.opts.CheckpointDir, id), sb, *sb.saved); err != nil {
			return fail(err)
		}
	default:
		if _, err := m.writeCheckpoint(ctx, sb, true); err != nil {
			return fail(err)
		}
	}
	// Saved for the next process: stopping the VM must not delete it.
	sb.saved = nil
	// The record is safe on disk. The sandbox lives on in the next process,
	// so it ends here without a stop event; marking it stopped first keeps
	// watch from reporting the VM's exit as a crash.
	sb.info.State, sb.info.StopReason = StateStopped, "checkpointed"
	m.dropRecordLocked(sb)
	sctx, cancel := stopContext(ctx)
	defer cancel()
	if err := sb.inst.Destroy(sctx); err != nil {
		m.log.Warn("destroying checkpointed vm", "id", id, "err", err)
	}
	sb.events.Close()
	m.log.Info("sandbox checkpointed", "id", id, "state", state)
	return true
}

// scheduleSave arranges for a sandbox that just paused to be saved if it is
// still paused after CheckpointPausedAfter. sb.mu is held.
func (m *Manager) scheduleSave(ctx context.Context, sb *sandbox) {
	if m.opts.CheckpointPausedAfter <= 0 || m.opts.CheckpointDir == "" {
		return
	}
	ctx, pause := context.WithoutCancel(ctx), sb.pauses
	time.AfterFunc(m.opts.CheckpointPausedAfter, func() { m.savePaused(ctx, sb, pause) })
}

// savePaused saves a paused sandbox, keeping its VM, so a crash or host
// reboot brings it back paused. It gives up quietly if the sandbox resumed
// or stopped since pause, or if the disk is short: the shutdown checkpoint
// still covers a clean stop.
func (m *Manager) savePaused(ctx context.Context, sb *sandbox, pause uint64) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.info.State != StatePaused || sb.pauses != pause || sb.saved != nil {
		return
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return
	}
	// The directory is created on first use; statfs needs it to exist.
	if err := os.MkdirAll(m.opts.CheckpointDir, 0o700); err != nil {
		m.log.Error("saving paused sandbox", "id", sb.info.ID, "err", err)
		return
	}
	free, err := m.opts.FreeBytes(m.opts.CheckpointDir)
	if err != nil {
		m.log.Error("saving paused sandbox: checking free space", "id", sb.info.ID, "err", err)
		return
	}
	if int64(free)-checkpointHeadroom < int64(sb.info.MemoryMiB)<<20 { //nolint:gosec // free space fits int64
		m.log.Warn("not saving paused sandbox: not enough disk space", "id", sb.info.ID, "free_mib", free>>20)
		return
	}
	saved, err := m.writeCheckpoint(ctx, sb, false)
	if err != nil {
		m.log.Warn("saving paused sandbox", "id", sb.info.ID, "err", err)
		return
	}
	sb.saved = &saved
	m.log.Info("paused sandbox saved", "id", sb.info.ID)
}

// writeCheckpoint saves a paused sandbox to CheckpointDir/<id>, replacing
// any earlier save. sb.mu is held. moveOverlay takes the VM's disk, for a VM
// about to be destroyed.
func (m *Manager) writeCheckpoint(ctx context.Context, sb *sandbox, moveOverlay bool) (savedVM, error) {
	if err := os.MkdirAll(m.opts.CheckpointDir, 0o700); err != nil {
		return savedVM{}, err
	}
	id := sb.info.ID
	dir := filepath.Join(m.opts.CheckpointDir, id)
	tmp := filepath.Join(m.opts.CheckpointDir, ".tmp-"+id)
	_ = os.RemoveAll(tmp)
	saved, err := m.capture(ctx, sb.inst.VM, sb.inst.Key, tmp, moveOverlay)
	if err == nil {
		err = m.writeRecord(tmp, sb, saved)
	}
	if err == nil {
		_ = os.RemoveAll(dir)
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
	}
	return saved, err
}

// writeRecord writes a checkpoint's meta.json from the sandbox as it is now.
// sb.mu is held.
func (m *Manager) writeRecord(dir string, sb *sandbox, saved savedVM) error {
	info := sb.info
	info.HumanControl, info.LastActivity = false, nil
	return writeJSON(filepath.Join(dir, metaFile), checkpointRecord{
		savedVM: saved, Info: info, Events: sb.events.Tail(m.opts.Activity.MaxEvents),
	})
}

// dropCheckpoint deletes a sandbox's saved paused state. sb.mu is held.
func (m *Manager) dropCheckpoint(sb *sandbox) {
	if sb.saved == nil {
		return
	}
	sb.saved = nil
	if err := os.RemoveAll(filepath.Join(m.opts.CheckpointDir, sb.info.ID)); err != nil {
		m.log.Error("deleting paused sandbox's checkpoint", "id", sb.info.ID, "err", err)
	}
}

// stopAll destroys sandboxes that will not be checkpointed.
func (m *Manager) stopAll(ctx context.Context, all []*sandbox, reason string) {
	sctx, cancel := stopContext(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for _, sb := range all {
		wg.Go(func() {
			sb.mu.Lock()
			defer sb.mu.Unlock()
			if sb.info.State == StateRunning || sb.info.State == StatePaused {
				m.stopLocked(sctx, sb, reason)
			}
		})
	}
	wg.Wait()
}

// stopContext is ctx without its deadline, bounded by stopTimeout, so VM
// teardown still finishes after the shutdown deadline has passed.
func stopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
}

// RestoreCheckpoints brings back the sandboxes a previous process saved with
// Checkpoint, under the same ids, owners and states, and returns how many it
// restored. A sandbox that cannot be restored is dropped with a warning: its
// owner sees it as not found, as before checkpoints existed. Call it once,
// before serving requests.
func (m *Manager) RestoreCheckpoints(ctx context.Context) int {
	if m.opts.CheckpointDir == "" {
		return 0
	}
	entries, err := os.ReadDir(m.opts.CheckpointDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.log.Error("reading checkpoints", "err", err)
		}
		return 0
	}
	sem := make(chan struct{}, max(1, m.opts.CheckpointConcurrency))
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		n  int
	)
	for _, e := range entries {
		dir := filepath.Join(m.opts.CheckpointDir, e.Name())
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			_ = os.RemoveAll(dir)
			continue
		}
		// An adopted sandbox's VM is running: its save (of a paused
		// sandbox) is kept for a later crash, not restored.
		m.mu.Lock()
		_, live := m.sandboxes[e.Name()]
		m.mu.Unlock()
		if live {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			// The VM holds hard links to what it needs; the rest goes.
			defer os.RemoveAll(dir)
			if err := m.restoreOne(ctx, e.Name(), dir); err != nil {
				m.log.Warn("dropping checkpointed sandbox", "id", e.Name(), "err", err)
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
		})
	}
	wg.Wait()
	if n > 0 {
		m.log.Info("restored sandboxes", "count", n)
	}
	return n
}

func (m *Manager) restoreOne(ctx context.Context, id, dir string) (err error) {
	var rec checkpointRecord
	if err := readJSON(filepath.Join(dir, metaFile), &rec); err != nil {
		return err
	}
	if err := m.checkSaved(rec.savedVM, dir); err != nil {
		return err
	}
	info := rec.Info
	if info.ID != id {
		return fmt.Errorf("meta.json names %q", info.ID)
	}
	if info.State != StateRunning && info.State != StatePaused {
		return fmt.Errorf("saved in state %q", info.State)
	}
	snap := savedFiles(dir)
	snap.Key = rec.Key
	inst, err := m.opts.Source.RestoreAs(ctx, id, snap, pool.RestoreOptions{
		Resume:      info.State == StateRunning,
		TakeOverlay: true,
	})
	if err != nil {
		return fmt.Errorf("restoring vm: %w", err)
	}
	if rerr := m.restrictEgress(ctx, id, info.Owner); rerr != nil {
		sctx, cancel := stopContext(ctx)
		defer cancel()
		_ = inst.Destroy(sctx)
		return rerr
	}
	defer func() {
		if err != nil {
			sctx, cancel := stopContext(ctx)
			defer cancel()
			_ = inst.Destroy(sctx)
		}
	}()

	// The idle timer restarts; the TTL does not, so downtime counts against
	// it and the reaper stops a sandbox that expired meanwhile.
	info.LastActiveAt = m.opts.Now()
	sb := &sandbox{inst: inst, info: info}
	sb.events = activity.NewLogFrom(m.opts.Activity.MaxEvents, m.opts.Now, rec.Events)
	if info.State == StateRunning {
		rctx, cancel := context.WithTimeout(ctx, readyTimeout)
		err := inst.Guest.WaitReady(rctx)
		cancel()
		if err != nil {
			return fmt.Errorf("guest not ready: %w", err)
		}
		// The guest's clock stood still while it was saved.
		m.syncClock(ctx, sb)
	}
	sb.lifecycle(info.State, ReasonRestored)
	if info.State == StatePaused {
		// The checkpoint is consumed by the restore; save it again.
		m.scheduleSave(ctx, sb)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if _, dup := m.sandboxes[id]; dup {
		m.mu.Unlock()
		return fmt.Errorf("%w: sandbox %s already exists", ErrConflict, id)
	}
	m.sandboxes[id] = sb
	m.mu.Unlock()
	sb.mu.Lock()
	m.writeRecordLocked(sb)
	sb.mu.Unlock()
	go m.watch(context.WithoutCancel(ctx), sb)
	m.log.Info("sandbox restored", "id", id, "owner", info.Owner, "state", info.State)
	return nil
}

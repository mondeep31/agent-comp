package sandbox_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/guest/guesttest"
	"github.com/mondeep31/agent-comp/internal/pool"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

func checkpointFixture(t *testing.T, tweak func(*sandbox.Options)) *fixture {
	t.Helper()
	return newFixture(t, func(o *sandbox.Options) {
		o.CheckpointDir = filepath.Join(filepath.Dir(o.SnapshotDir), "checkpoints")
		o.CheckpointConcurrency = 2
		// Like statfs, fail for a directory that does not exist.
		o.FreeBytes = func(p string) (uint64, error) {
			if _, err := os.Stat(p); err != nil {
				return 0, err
			}
			return 1 << 40, nil
		}
		if tweak != nil {
			tweak(o)
		}
	})
}

// checkpointRestart checkpoints, then starts a new manager and restores.
func (f *fixture) checkpointRestart(t *testing.T) (restored int, checkpointErr error) {
	t.Helper()
	f.restart(t, func(m *sandbox.Manager) { checkpointErr = m.Checkpoint(t.Context()) })
	return f.m.RestoreCheckpoints(t.Context()), checkpointErr
}

func vmByID(t *testing.T, src *guesttest.Source, id string) *guesttest.VM {
	t.Helper()
	var last *guesttest.VM
	for _, vm := range src.VMs() {
		if vm.ID() == id {
			last = vm
		}
	}
	if last == nil {
		t.Fatalf("no vm %s", id)
	}
	return last
}

func TestCheckpointRestoresSandboxes(t *testing.T) {
	f := checkpointFixture(t, nil)
	run1, err := f.m.Create(t.Context(), sandbox.CreateRequest{
		Owner: "alice", Env: map[string]string{"FOO": "bar"}, Metadata: map[string]string{"task": "t1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.m, "alice", run1.ID, "/work/state", "v1")
	paused, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(t.Context(), "bob", paused.ID); err != nil {
		t.Fatal(err)
	}
	stopped, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	vmByID(t, f.src, stopped.ID).Crash()
	waitState(t, f.m, "alice", stopped.ID, sandbox.StateStopped)
	_, lastSeq, _, err := f.m.Events("alice", run1.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.m.Get("alice", run1.ID)
	eventsBefore := len(f.Events())

	f.clock.Advance(time.Minute)
	n, cerr := f.checkpointRestart(t)
	if cerr != nil || n != 2 {
		t.Fatalf("checkpoint err = %v, restored = %d, want 2", cerr, n)
	}
	// Checkpointing is not a stop: no stop events, and the old VMs are gone.
	for _, e := range f.Events()[eventsBefore:] {
		if e.To == sandbox.StateStopped {
			t.Errorf("unexpected stop event %+v", e)
		}
	}

	got, err := f.m.Get("alice", run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != sandbox.StateRunning || got.Owner != "alice" || got.Metadata["task"] != "t1" ||
		!got.CreatedAt.Equal(before.CreatedAt) || !got.ExpiresAt.Equal(before.ExpiresAt) {
		t.Fatalf("restored = %+v, before = %+v", got, before)
	}
	if !got.LastActiveAt.Equal(f.clock.Now()) {
		t.Errorf("last_active_at = %v, want restart time", got.LastActiveAt)
	}
	if v := readFile(t, f.m, "alice", run1.ID, "/work/state"); v != "v1" {
		t.Errorf("file = %q", v)
	}
	if v := run(t, f.m, "alice", run1.ID, "env", "FOO"); v != "bar\n" {
		t.Errorf("env FOO = %q", v)
	}
	if h := run(t, f.m, "alice", run1.ID, "hostname"); h != run1.ID+"\n" {
		t.Errorf("hostname = %q", h)
	}
	if ms := vmByID(t, f.src, run1.ID).Agent.ClockMs(); ms != f.clock.Now().UnixMilli() {
		t.Errorf("guest clock = %d, want %d", ms, f.clock.Now().UnixMilli())
	}

	// The activity log continues: old cursors stay valid.
	evs, _, truncated, err := f.m.Events("alice", run1.ID, lastSeq, 0)
	if err != nil || truncated || len(evs) == 0 || evs[0].Seq != lastSeq+1 ||
		evs[0].Kind != activity.KindLifecycle || evs[0].Reason != sandbox.ReasonRestored {
		t.Fatalf("events after restart = %+v truncated=%v err=%v", evs, truncated, err)
	}

	pg, err := f.m.Get("bob", paused.ID)
	if err != nil || pg.State != sandbox.StatePaused || !vmByID(t, f.src, paused.ID).Paused() {
		t.Fatalf("paused sandbox = %+v, %v", pg, err)
	}
	if _, err := f.m.Resume(t.Context(), "bob", paused.ID); err != nil {
		t.Fatal(err)
	}
	// Stopped records are not carried over, and ownership still holds.
	if _, err := f.m.Get("alice", stopped.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("stopped sandbox: %v", err)
	}
	if _, err := f.m.Get("bob", run1.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("bob sees alice's sandbox: %v", err)
	}
	if entries, _ := os.ReadDir(f.opts.CheckpointDir); len(entries) != 0 {
		t.Errorf("checkpoint dir not emptied: %v", entries)
	}
	// Quotas count restored sandboxes.
	if got := f.m.Stats()[sandbox.StateRunning]; got != 2 {
		t.Errorf("running = %d, want 2", got)
	}
}

func waitState(t *testing.T, m *sandbox.Manager, owner, id string, want sandbox.State) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := m.Get(owner, id)
		if err == nil && got.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, %v; want %s", got.State, err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCheckpointExpiredTTLIsReaped(t *testing.T) {
	f := checkpointFixture(t, nil)
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	f.restart(t, func(m *sandbox.Manager) {
		if err := m.Checkpoint(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	f.clock.Advance(2 * time.Minute)
	if n := f.m.RestoreCheckpoints(t.Context()); n != 1 {
		t.Fatalf("restored %d", n)
	}
	f.m.Reap(t.Context())
	if got, _ := f.m.Get("alice", sb.ID); got.State != sandbox.StateStopped || got.StopReason != "ttl expired" {
		t.Fatalf("after reap = %+v", got)
	}
}

func TestCheckpointRestoreFailureDropsSandbox(t *testing.T) {
	f := checkpointFixture(t, nil)
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	f.src.SetRestoreErr(errors.New("boom"))
	if n, cerr := f.checkpointRestart(t); cerr != nil || n != 0 {
		t.Fatalf("checkpoint err = %v, restored = %d", cerr, n)
	}
	if _, err := f.m.Get("alice", sb.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Get: %v", err)
	}
	if entries, _ := os.ReadDir(f.opts.CheckpointDir); len(entries) != 0 {
		t.Errorf("checkpoint dir not emptied: %v", entries)
	}
}

func TestCheckpointWithoutDiskSpaceStopsLargest(t *testing.T) {
	f := checkpointFixture(t, func(o *sandbox.Options) {
		// Room for one 256 MiB sandbox above the headroom, not a 512 MiB one.
		o.FreeBytes = func(string) (uint64, error) { return (256 + 300) << 20, nil }
	})
	small, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	big, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice", MemoryMiB: 512})
	if err != nil {
		t.Fatal(err)
	}
	n, cerr := f.checkpointRestart(t)
	if cerr == nil || n != 1 {
		t.Fatalf("checkpoint err = %v, restored = %d", cerr, n)
	}
	if _, err := f.m.Get("alice", small.ID); err != nil {
		t.Errorf("small sandbox lost: %v", err)
	}
	if _, err := f.m.Get("alice", big.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("big sandbox: %v", err)
	}
	if !vmByID(t, f.src, big.ID).Stopped() {
		t.Error("big sandbox's vm still running")
	}
	var reason string
	for _, e := range f.Events() {
		if e.Sandbox == big.ID && e.To == sandbox.StateStopped {
			reason = e.Reason
		}
	}
	if reason != "checkpoint failed: not enough disk space" {
		t.Errorf("stop reason = %q", reason)
	}
}

func TestCheckpointDeadlineStopsTheRest(t *testing.T) {
	f := checkpointFixture(t, nil)
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	f.restart(t, func(m *sandbox.Manager) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := m.Checkpoint(ctx); err == nil {
			t.Error("Checkpoint with an ended context succeeded")
		}
	})
	if !vmByID(t, f.src, sb.ID).Stopped() {
		t.Error("vm still running")
	}
	if n := f.m.RestoreCheckpoints(t.Context()); n != 0 {
		t.Fatalf("restored %d", n)
	}
}

func TestCreateAfterCheckpointIsClosed(t *testing.T) {
	f := checkpointFixture(t, nil)
	if err := f.m.Checkpoint(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"}); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("Create after Checkpoint: %v", err)
	}
}

// crashRestart abandons the manager without Checkpoint or Close, like acd
// being killed: nothing in it runs again, and the next manager sees only
// what is already on disk. (Crashing the fake VMs instead would let the old
// manager react to them, which a dead acd cannot.)
func (f *fixture) crashRestart(t *testing.T) int {
	t.Helper()
	m, err := sandbox.New(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	f.m = m
	return f.m.RestoreCheckpoints(t.Context())
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPausedSandboxesSurviveACrash(t *testing.T) {
	f := checkpointFixture(t, func(o *sandbox.Options) { o.CheckpointPausedAfter = time.Millisecond })
	paused, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.m, "alice", paused.ID, "/work/state", "kept")
	if _, err := f.m.Pause(t.Context(), "alice", paused.ID); err != nil {
		t.Fatal(err)
	}
	running, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(f.opts.CheckpointDir, paused.ID, "meta.json")
	waitFor(t, "the paused sandbox's checkpoint", func() bool { _, err := os.Stat(saved); return err == nil })

	if n := f.crashRestart(t); n != 1 {
		t.Fatalf("restored %d after a crash, want 1", n)
	}
	got, err := f.m.Get("alice", paused.ID)
	if err != nil || got.State != sandbox.StatePaused {
		t.Fatalf("paused sandbox after crash = %+v, %v", got, err)
	}
	if v := readFile(t, f.m, "alice", paused.ID, "/work/state"); v != "kept" {
		t.Fatalf("file = %q", v)
	}
	if _, err := f.m.Get("alice", running.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("running sandbox survived a crash: %v", err)
	}
}

func TestResumeDropsThePausedCheckpoint(t *testing.T) {
	f := checkpointFixture(t, func(o *sandbox.Options) { o.CheckpointPausedAfter = time.Millisecond })
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(t.Context(), "alice", sb.ID); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.opts.CheckpointDir, sb.ID)
	waitFor(t, "the checkpoint", func() bool { _, err := os.Stat(dir); return err == nil })
	// Work done after the resume must not be rolled back by a stale save.
	writeFile(t, f.m, "alice", sb.ID, "/work/state", "after resume")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("checkpoint still there after resume: %v", err)
	}
	if n := f.crashRestart(t); n != 0 {
		t.Fatalf("restored %d stale sandboxes", n)
	}
}

func TestCleanCheckpointReusesThePausedSave(t *testing.T) {
	f := checkpointFixture(t, func(o *sandbox.Options) { o.CheckpointPausedAfter = time.Millisecond })
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice", Metadata: map[string]string{"v": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(t.Context(), "alice", sb.ID); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(f.opts.CheckpointDir, sb.ID, "meta.json")
	waitFor(t, "the checkpoint", func() bool { _, err := os.Stat(meta); return err == nil })
	// Count snapshots of the VMs that existed before the restart: the
	// restored VM gets its own paused save later, which is expected.
	before := f.src.VMs()
	snaps := 0
	for _, vm := range before {
		snaps += vm.Snapshots()
	}

	n, cerr := f.checkpointRestart(t)
	if cerr != nil || n != 1 {
		t.Fatalf("checkpoint err = %v, restored = %d", cerr, n)
	}
	after := 0
	for _, vm := range before {
		after += vm.Snapshots()
	}
	if after != snaps {
		t.Errorf("shutdown snapshotted a sandbox that was already saved (%d -> %d)", snaps, after)
	}
	if got, _ := f.m.Get("alice", sb.ID); got.State != sandbox.StatePaused || got.Metadata["v"] != "1" {
		t.Fatalf("restored = %+v", got)
	}
	// Restored paused sandboxes are saved again, so a later crash keeps them.
	waitFor(t, "the re-save", func() bool { _, err := os.Stat(meta); return err == nil })
}

// adoptFixture keeps state files, and adopts from the fake source's VMs, which
// keep "running" across a manager restart like real VMs outliving acd.
func adoptFixture(t *testing.T) *fixture {
	t.Helper()
	return checkpointFixture(t, func(o *sandbox.Options) {
		o.StateDir = filepath.Join(filepath.Dir(o.SnapshotDir), "state")
	})
}

func (f *fixture) adoptFn(t *testing.T) sandbox.AdoptFunc {
	return func(_ context.Context, id string, key golden.Key) (*pool.Instance, bool, error) {
		for _, vm := range f.src.VMs() {
			if vm.ID() == id && !vm.Stopped() {
				return pool.NewInstance(id, key, vm, vm.Stop), vm.Paused(), nil
			}
		}
		return nil, false, errors.New("no such vm")
	}
}

// crashAdopt abandons the manager without any shutdown and adopts its VMs in
// a new one, like acd being killed while its VMs keep running.
func (f *fixture) crashAdopt(t *testing.T) int {
	t.Helper()
	m, err := sandbox.New(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	f.m = m
	n := f.m.AdoptSandboxes(t.Context(), f.adoptFn(t))
	f.m.RestoreCheckpoints(t.Context())
	f.m.DropStaleRecords()
	return n
}

func TestAdoptAfterCrashKeepsVMsAndRecords(t *testing.T) {
	f := adoptFixture(t)
	running, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice", Metadata: map[string]string{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.m, "alice", running.ID, "/work/state", "kept")
	paused, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(t.Context(), "bob", paused.ID); err != nil {
		t.Fatal(err)
	}
	gone, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := f.m.Events("alice", running.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// This sandbox's VM dies with the old process.
	vmByID(t, f.src, gone.ID).Crash()
	waitState(t, f.m, "alice", gone.ID, sandbox.StateStopped)
	vms := len(f.src.VMs())

	if n := f.crashAdopt(t); n != 2 {
		t.Fatalf("adopted %d, want 2", n)
	}
	if len(f.src.VMs()) != vms {
		t.Fatal("adoption started new vms")
	}
	got, err := f.m.Get("alice", running.ID)
	if err != nil || got.State != sandbox.StateRunning || got.Metadata["k"] != "v" || !got.CreatedAt.Equal(running.CreatedAt) {
		t.Fatalf("running = %+v, %v", got, err)
	}
	if v := readFile(t, f.m, "alice", running.ID, "/work/state"); v != "kept" {
		t.Fatalf("file = %q", v)
	}
	if got, _ := f.m.Get("bob", paused.ID); got.State != sandbox.StatePaused {
		t.Fatalf("paused = %+v", got)
	}
	if _, err := f.m.Get("alice", gone.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("dead sandbox came back: %v", err)
	}
	// Events after the old cursor are flagged: a gap covers what the old
	// process may have handed out after its last flush.
	evs, _, truncated, err := f.m.Events("alice", running.ID, cursor, 0)
	if err != nil || !truncated || len(evs) == 0 || evs[len(evs)-1].Reason != sandbox.ReasonAdopted {
		t.Fatalf("events after adoption = %+v truncated=%v err=%v", evs, truncated, err)
	}
	if entries, _ := os.ReadDir(f.opts.StateDir); len(entries) != 2 {
		t.Fatalf("state files = %v, want 2", entries)
	}
}

func TestDetachHandsOverToTheNextProcess(t *testing.T) {
	f := adoptFixture(t)
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.m, "alice", sb.ID, "/work/a", "1")
	f.m.Detach()
	if vmByID(t, f.src, sb.ID).Stopped() {
		t.Fatal("Detach stopped the vm")
	}
	if _, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"}); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("Create after Detach: %v", err)
	}
	if n := f.crashAdopt(t); n != 1 {
		t.Fatalf("adopted %d", n)
	}
	// A clean detach flushed the log: the old events are all there.
	evs, _, _, err := f.m.Events("alice", sb.ID, 0, 0)
	if err != nil || len(evs) != 2 || evs[0].Reason != "created" || evs[1].Reason != sandbox.ReasonAdopted {
		t.Fatalf("events = %+v, %v", evs, err)
	}
}

func TestStoppedAndDeletedSandboxesLeaveNoRecord(t *testing.T) {
	f := adoptFixture(t)
	a, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Delete(t.Context(), "alice", a.ID); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(2 * time.Hour)
	f.m.Reap(t.Context())
	if got, _ := f.m.Get("alice", b.ID); got.State != sandbox.StateStopped {
		t.Fatalf("b = %+v", got)
	}
	if entries, _ := os.ReadDir(f.opts.StateDir); len(entries) != 0 {
		t.Fatalf("state files left: %v", entries)
	}
}

func TestAdoptedPausedSandboxKeepsItsSave(t *testing.T) {
	f := adoptFixture(t)
	f.opts.CheckpointPausedAfter = time.Millisecond
	f.restart(t, func(m *sandbox.Manager) { m.Close(t.Context()) })
	sb, err := f.m.Create(t.Context(), sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(t.Context(), "alice", sb.ID); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(f.opts.CheckpointDir, sb.ID, "meta.json")
	waitFor(t, "the paused save", func() bool { _, err := os.Stat(meta); return err == nil })
	vm := vmByID(t, f.src, sb.ID)
	vms := len(f.src.VMs())

	if n := f.crashAdopt(t); n != 1 {
		t.Fatalf("adopted %d", n)
	}
	// The running VM was adopted; its save was not restored over it.
	if len(f.src.VMs()) != vms || vm.Stopped() {
		t.Fatalf("vms %d -> %d, adopted vm stopped=%v", vms, len(f.src.VMs()), vm.Stopped())
	}
	if _, err := os.Stat(meta); err != nil {
		t.Fatalf("save of the adopted sandbox was dropped: %v", err)
	}
	if got, _ := f.m.Get("alice", sb.ID); got.State != sandbox.StatePaused {
		t.Fatalf("state = %s", got.State)
	}
}

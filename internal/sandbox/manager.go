package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentdv1 "github.com/mondeep31/agent-comp/gen/go/agentcomp/agentd/v1"
	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/audit"
	"github.com/mondeep31/agent-comp/internal/config"
	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/guest"
	"github.com/mondeep31/agent-comp/internal/pool"
	"github.com/mondeep31/agent-comp/internal/storage"
	"github.com/mondeep31/agent-comp/internal/vmm"
)

const (
	readyTimeout     = 15 * time.Second
	clockSyncTimeout = 2 * time.Second
	stoppedRetention = 10 * time.Minute
	maxEnv           = 128
	maxMetadata      = 16
)

type Options struct {
	Source VMSource
	// Images maps each image name to its rootfs, shape defaults and display.
	Images       map[string]ImageSpec
	DefaultImage string
	// Defaults supplies TTL and idle timeout; shapes come from each ImageSpec.
	Defaults config.SandboxDefaults
	Limits   config.Limits
	// Activity sizes each sandbox's activity log; zero values take defaults.
	Activity config.Activity
	// SnapshotDir holds user snapshots, which survive restarts.
	SnapshotDir string
	// FirecrackerBin is fingerprinted into saved VMs: they only restore in
	// the VMM that wrote them. Empty in tests.
	FirecrackerBin string
	// StateDir holds a state file per live sandbox, so a new acd process can
	// adopt sandboxes whose VMs outlived this one. Empty disables.
	StateDir string
	// CheckpointDir holds sandboxes saved by Checkpoint across a restart.
	// Empty disables checkpoints.
	CheckpointDir string
	// CheckpointConcurrency bounds sandboxes saved or restored at once.
	CheckpointConcurrency int
	// CheckpointPausedAfter saves a sandbox to CheckpointDir once it has
	// stayed paused this long, so it survives a crash or host reboot, not
	// only a clean stop. The delay keeps the save (which holds the sandbox)
	// out of the way of a quick pause and resume. Zero disables it.
	CheckpointPausedAfter time.Duration
	// Audit records what each key does; nil disables it.
	Audit *audit.Log
	// Egress limits the outbound traffic of each key's sandboxes to named
	// hosts; keys not in it keep the default policy. Restrict applies it.
	Egress   map[string][]string
	Restrict func(ctx context.Context, id string, allow []string) error
	// Disk reports how full the data disk is; nil skips the checks. New
	// sandboxes and snapshots are refused while it is critical.
	Disk DiskLevel
	// FreeBytes reports free disk space; nil uses the filesystem. For tests.
	FreeBytes func(path string) (uint64, error)
	Logger    *slog.Logger
	// Events receives lifecycle events; nil disables them.
	Events func(Event)
	// Now is for tests.
	Now func() time.Time
}

// Event is a lifecycle transition, for logs and metrics.
type Event struct {
	Sandbox string
	Owner   string
	From    State
	To      State
	Reason  string
	Warm    bool
	Fork    bool
	Elapsed time.Duration
}

type sandbox struct {
	mu        sync.Mutex
	info      Info
	inst      *pool.Instance
	active    int
	stoppedAt time.Time
	// events never changes after creation and has its own lock.
	events *activity.Log
	// control is a person's hold on the screen; see control.go.
	control control
	// pauses counts pauses, so a background save can tell whether the pause
	// it was started for is still the current one.
	pauses uint64
	// saved is set while CheckpointDir holds this sandbox's paused state.
	saved *savedVM
	// recordSeq is the last activity sequence number in the state file.
	recordSeq uint64
}

// view is the sandbox's Info with its control state and latest activity.
// sb.mu is held.
func (m *Manager) view(sb *sandbox) Info {
	info := sb.info
	info.HumanControl = m.controlledLocked(sb)
	if e, ok := sb.events.Last(); ok {
		info.LastActivity = &e
	}
	return info
}

func (sb *sandbox) lifecycle(state State, reason string) {
	sb.events.Append(activity.Event{Kind: activity.KindLifecycle, State: string(state), Reason: reason})
}

type userSnapshot struct {
	info SnapshotInfo
	snap *golden.Snapshot
	dir  string
}

// Manager owns every sandbox on this host.
//
// Lock order: Manager.mu before sandbox.mu before Manager.smu. Never take
// Manager.mu while holding a sandbox's mu.
type Manager struct {
	opts Options
	log  *slog.Logger

	mu        sync.Mutex
	sandboxes map[string]*sandbox
	pending   map[string]int
	// pendingMiB is the memory of sandboxes reserved but not yet recorded.
	pendingMiB int
	closed     bool

	smu       sync.Mutex
	snapshots map[string]*userSnapshot
}

func New(opts Options) (*Manager, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FreeBytes == nil {
		opts.FreeBytes = storage.FreeBytes
	}
	if opts.Activity.MaxEvents <= 0 {
		opts.Activity.MaxEvents = config.Default().Activity.MaxEvents
	}
	if _, ok := opts.Images[opts.DefaultImage]; !ok {
		return nil, fmt.Errorf("sandbox: default image %q is not configured", opts.DefaultImage)
	}
	m := &Manager{
		opts:      opts,
		log:       opts.Logger.With("component", "sandbox"),
		sandboxes: map[string]*sandbox{},
		snapshots: map[string]*userSnapshot{},
		pending:   map[string]int{},
	}
	if err := m.loadSnapshots(); err != nil {
		return nil, fmt.Errorf("sandbox: loading snapshots: %w", err)
	}
	if opts.StateDir != "" {
		if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Limits exposes the configured limits to adapters.
func (m *Manager) Limits() config.Limits { return m.opts.Limits }

// Images lists the configured images, sorted by name.
func (m *Manager) Images() []ImageInfo {
	out := make([]ImageInfo, 0, len(m.opts.Images))
	for _, name := range slices.Sorted(maps.Keys(m.opts.Images)) {
		img := m.opts.Images[name]
		out = append(out, ImageInfo{
			Name: name, Default: name == m.opts.DefaultImage,
			VCPU: img.Shape.VCPU, MemoryMiB: img.Shape.MemoryMiB, DiskMiB: img.Shape.DiskMiB,
			Display: img.Display,
		})
	}
	return out
}

func (m *Manager) emit(e Event) {
	if m.opts.Events != nil {
		m.opts.Events(e)
	}
}

type plan struct {
	key   golden.Key
	snap  *golden.Snapshot
	ttl   time.Duration
	idle  time.Duration
	fork  string
	image string
}

func (m *Manager) resolve(req CreateRequest) (plan, error) {
	d, l := m.opts.Defaults, m.opts.Limits
	p := plan{
		ttl:  orDefault(req.TTL, d.TTL),
		idle: orDefault(req.IdleTimeout, d.IdleTimeout),
	}
	if p.ttl <= 0 || p.ttl > l.MaxTTL {
		return plan{}, invalid("ttl must be in (0, %v]", l.MaxTTL)
	}
	if p.idle <= 0 {
		return plan{}, invalid("idle_timeout must be > 0")
	}
	if len(req.Env) > maxEnv {
		return plan{}, invalid("at most %d env vars", maxEnv)
	}
	for k := range req.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return plan{}, invalid("invalid env var name %q", k)
		}
	}
	if len(req.Metadata) > maxMetadata {
		return plan{}, invalid("at most %d metadata entries", maxMetadata)
	}
	for k, v := range req.Metadata {
		if k == "" || len(k) > 64 || len(v) > 256 {
			return plan{}, invalid("metadata keys must be 1-64 bytes and values at most 256 bytes")
		}
	}

	if req.FromSnapshot != "" {
		m.smu.Lock()
		us := m.snapshots[req.FromSnapshot]
		m.smu.Unlock()
		if us == nil || us.info.Owner != req.Owner {
			return plan{}, fmt.Errorf("snapshot %s: %w", req.FromSnapshot, ErrNotFound)
		}
		p.snap, p.key, p.fork, p.image = us.snap, us.snap.Key, us.info.ID, us.snap.Key.Image
		return p, nil
	}

	p.image = req.Image
	if p.image == "" {
		p.image = m.opts.DefaultImage
	}
	img, ok := m.opts.Images[p.image]
	if !ok {
		return plan{}, invalid("unknown image %q", p.image)
	}
	shape := golden.Shape{
		VCPU:      orDefault(req.VCPU, img.Shape.VCPU),
		MemoryMiB: orDefault(req.MemoryMiB, img.Shape.MemoryMiB),
		DiskMiB:   orDefault(req.DiskMiB, img.Shape.DiskMiB),
	}
	if shape.VCPU < 1 || shape.VCPU > l.MaxVCPU {
		return plan{}, invalid("vcpu must be in [1, %d]", l.MaxVCPU)
	}
	if shape.MemoryMiB < 128 || shape.MemoryMiB > l.MaxMemoryMiB {
		return plan{}, invalid("memory_mib must be in [128, %d]", l.MaxMemoryMiB)
	}
	if shape.DiskMiB < 64 || shape.DiskMiB > l.MaxDiskMiB {
		return plan{}, invalid("disk_mib must be in [64, %d]", l.MaxDiskMiB)
	}
	if img.Display != nil && shape.MemoryMiB < config.MinDisplayMemoryMiB {
		return plan{}, invalid("image %q has a display and needs memory_mib >= %d", p.image, config.MinDisplayMemoryMiB)
	}
	p.key = golden.Key{Image: p.image, Shape: shape}
	return p, nil
}

func orDefault[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

// reserve counts a sandbox against quotas before its VM exists.
func (m *Manager) reserve(owner string, memoryMiB int) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	total, mine, committed := 0, m.pending[owner], m.pendingMiB
	for _, n := range m.pending {
		total += n
	}
	for _, sb := range m.sandboxes {
		sb.mu.Lock()
		live := sb.info.State != StateStopped
		owned := sb.info.Owner == owner
		mem := sb.info.MemoryMiB
		sb.mu.Unlock()
		if !live {
			continue
		}
		total++
		committed += mem
		if owned {
			mine++
		}
	}
	l := m.opts.Limits
	if total >= l.MaxSandboxes {
		return nil, fmt.Errorf("%w: host is at its limit of %d sandboxes", ErrQuota, l.MaxSandboxes)
	}
	if mine >= l.MaxSandboxesPerKey {
		return nil, fmt.Errorf("%w: at most %d sandboxes per key", ErrQuota, l.MaxSandboxesPerKey)
	}
	if l.MaxCommittedMemoryMiB > 0 && committed+memoryMiB > l.MaxCommittedMemoryMiB {
		return nil, fmt.Errorf("%w: host memory budget of %d MiB is in use", ErrQuota, l.MaxCommittedMemoryMiB)
	}
	m.pending[owner]++
	m.pendingMiB += memoryMiB
	return func() {
		m.mu.Lock()
		m.pending[owner]--
		if m.pending[owner] == 0 {
			delete(m.pending, owner)
		}
		m.pendingMiB -= memoryMiB
		m.mu.Unlock()
	}, nil
}

// Create starts a sandbox and returns once agentd inside it is configured.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (info Info, err error) {
	defer func() {
		detail := req.Image
		if req.FromSnapshot != "" {
			detail = "fork " + req.FromSnapshot
		}
		m.audited(ctx, req.Owner, audit.Entry{Action: audit.ActionCreate, Sandbox: info.ID, Snapshot: req.FromSnapshot, Detail: detail}, &err)
	}()
	p, err := m.resolve(req)
	if err != nil {
		return Info{}, err
	}
	if err := m.checkDisk("new sandboxes"); err != nil {
		return Info{}, err
	}
	release, err := m.reserve(req.Owner, p.key.Shape.MemoryMiB)
	if err != nil {
		return Info{}, err
	}
	defer release()

	start := m.opts.Now()
	var inst *pool.Instance
	if p.snap != nil {
		inst, err = m.opts.Source.Restore(ctx, p.snap)
	} else {
		inst, err = m.opts.Source.Acquire(ctx, p.key)
	}
	if err != nil {
		return Info{}, fmt.Errorf("starting vm: %w", err)
	}
	// Before configure: no command of the owner's can run until then.
	if err := m.restrictEgress(ctx, inst.ID, req.Owner); err != nil {
		_ = inst.Destroy(context.WithoutCancel(ctx))
		return Info{}, err
	}
	if err := m.configure(ctx, inst, req.Env); err != nil {
		_ = inst.Destroy(context.WithoutCancel(ctx))
		return Info{}, err
	}

	now := m.opts.Now()
	sb := &sandbox{inst: inst, info: Info{
		ID:           inst.ID,
		Owner:        req.Owner,
		State:        StateRunning,
		Image:        p.image,
		Display:      m.opts.Images[p.image].Display,
		VCPU:         p.key.Shape.VCPU,
		MemoryMiB:    p.key.Shape.MemoryMiB,
		DiskMiB:      p.key.Shape.DiskMiB,
		CreatedAt:    now,
		ExpiresAt:    now.Add(p.ttl),
		LastActiveAt: now,
		IdleTimeout:  Duration(p.idle),
		FromSnapshot: p.fork,
		Warm:         inst.Warm,
		StartupMs:    now.Sub(start).Milliseconds(),
		Metadata:     maps.Clone(req.Metadata),
	}}
	sb.events = activity.NewLog(m.opts.Activity.MaxEvents, m.opts.Now)
	if p.fork != "" {
		sb.lifecycle(StateRunning, "forked from "+p.fork)
	} else {
		sb.lifecycle(StateRunning, "created")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = inst.Destroy(context.WithoutCancel(ctx))
		return Info{}, ErrClosed
	}
	m.sandboxes[sb.info.ID] = sb
	m.mu.Unlock()
	sb.mu.Lock()
	m.writeRecordLocked(sb)
	sb.mu.Unlock()

	go m.watch(context.WithoutCancel(ctx), sb)
	m.log.Info("sandbox created", "id", sb.info.ID, "owner", req.Owner, "key", p.key.String(),
		"warm", inst.Warm, "fork", p.fork, "startup_ms", sb.info.StartupMs)
	m.emit(Event{Sandbox: sb.info.ID, Owner: req.Owner, From: StateCreating, To: StateRunning, Warm: inst.Warm, Fork: p.fork != "", Elapsed: now.Sub(start)})
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return m.view(sb), nil
}

// configure gives a freshly restored VM its own identity.
func (m *Manager) configure(ctx context.Context, inst *pool.Instance, env map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	if err := inst.Guest.WaitReady(ctx); err != nil {
		return err
	}
	entropy := make([]byte, 64)
	if _, err := rand.Read(entropy); err != nil {
		return err
	}
	err := inst.Guest.Configure(ctx, &agentdv1.Configure{
		Hostname:        inst.ID,
		WallClockUnixMs: m.opts.Now().UnixMilli(),
		Entropy:         entropy,
		Env:             env,
	})
	if err != nil {
		return fmt.Errorf("configuring guest: %w", err)
	}
	return nil
}

// watch marks a sandbox stopped if its VM dies on its own.
func (m *Manager) watch(ctx context.Context, sb *sandbox) {
	<-sb.inst.VM.Done()
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.info.State == StateRunning || sb.info.State == StatePaused {
		m.stopLocked(ctx, sb, "vm exited unexpectedly")
	}
}

// stopLocked destroys the VM and keeps the record for a while. sb.mu is held.
func (m *Manager) stopLocked(ctx context.Context, sb *sandbox, reason string) {
	from := sb.info.State
	sb.info.State = StateStopped
	sb.info.StopReason = reason
	m.dropRecordLocked(sb)
	m.dropCheckpoint(sb)
	sb.stoppedAt = m.opts.Now()
	if err := sb.inst.Destroy(ctx); err != nil {
		m.log.Error("destroying sandbox vm", "id", sb.info.ID, "err", err)
	}
	m.log.Info("sandbox stopped", "id", sb.info.ID, "reason", reason)
	if reason != "deleted" {
		m.audited(ctx, audit.System, audit.Entry{Action: audit.ActionStop, Owner: sb.info.Owner, Sandbox: sb.info.ID, Detail: reason}, nil)
	}
	m.emit(Event{Sandbox: sb.info.ID, Owner: sb.info.Owner, From: from, To: StateStopped, Reason: reason})
	sb.lifecycle(StateStopped, reason)
	// Watchers' streams end here; the events stay readable while the record does.
	sb.events.Close()
}

func (m *Manager) lookup(owner, id string) (*sandbox, error) {
	m.mu.Lock()
	sb := m.sandboxes[id]
	m.mu.Unlock()
	if sb == nil || sb.info.Owner != owner {
		return nil, fmt.Errorf("sandbox %s: %w", id, ErrNotFound)
	}
	return sb, nil
}

func (m *Manager) Get(owner, id string) (Info, error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return Info{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return m.view(sb), nil
}

// List returns the owner's sandboxes, newest first.
func (m *Manager) List(owner string) []Info {
	m.mu.Lock()
	var mine []*sandbox
	for _, sb := range m.sandboxes {
		if sb.info.Owner == owner {
			mine = append(mine, sb)
		}
	}
	m.mu.Unlock()
	out := make([]Info, 0, len(mine))
	for _, sb := range mine {
		sb.mu.Lock()
		out = append(out, m.view(sb))
		sb.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b Info) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out
}

// Use returns the sandbox's guest client for one operation, resuming it if it
// was paused for idleness. Call done when the operation ends; while any
// operation is in flight the sandbox is never considered idle.
func (m *Manager) Use(ctx context.Context, owner, id string) (c *guest.Client, done func(), err error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return nil, nil, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	switch sb.info.State {
	case StateRunning:
	case StatePaused:
		if err := m.resumeLocked(ctx, sb, "resumed on use"); err != nil {
			return nil, nil, err
		}
	case StateStopped:
		return nil, nil, fmt.Errorf("%w: sandbox is stopped (%s)", ErrConflict, sb.info.StopReason)
	case StateCreating, StateDeleted:
		return nil, nil, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	default:
		panic(fmt.Sprintf("unhandled state %q", sb.info.State))
	}
	sb.active++
	sb.info.LastActiveAt = m.opts.Now()
	return sb.inst.Guest, sync.OnceFunc(func() {
		sb.mu.Lock()
		sb.active--
		sb.info.LastActiveAt = m.opts.Now()
		sb.mu.Unlock()
	}), nil
}

// Observe is Use for watchers: it never resumes a paused sandbox and never
// counts as activity, so watching a screen cannot keep a sandbox awake. It
// still holds the sandbox active for the call, so the reaper cannot pause the
// VM under an in-flight read. A sandbox that is not running is ErrConflict.
func (m *Manager) Observe(_ context.Context, owner, id string) (c *guest.Client, done func(), err error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return nil, nil, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.info.State != StateRunning {
		return nil, nil, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	}
	sb.active++
	return sb.inst.Guest, sync.OnceFunc(func() {
		sb.mu.Lock()
		sb.active--
		sb.mu.Unlock()
	}), nil
}

func (m *Manager) resumeLocked(ctx context.Context, sb *sandbox, reason string) error {
	// A running sandbox changes; its paused checkpoint would bring back the
	// past after a crash.
	m.dropCheckpoint(sb)
	if err := sb.inst.VM.Resume(ctx); err != nil {
		m.stopLocked(context.WithoutCancel(ctx), sb, "resume failed: "+err.Error())
		return fmt.Errorf("%w: resume failed", ErrConflict)
	}
	sb.info.State = StateRunning
	sb.info.LastActiveAt = m.opts.Now()
	m.syncClock(ctx, sb)
	m.emit(Event{Sandbox: sb.info.ID, Owner: sb.info.Owner, From: StatePaused, To: StateRunning, Reason: reason})
	sb.lifecycle(StateRunning, reason)
	m.writeRecordLocked(sb)
	return nil
}

// syncClock resets the guest's wall clock after its vCPUs were paused, which
// otherwise leaves it behind by the pause. It also mixes in fresh entropy.
// It is best effort: a slow guest must not fail the operation that resumed it.
func (m *Manager) syncClock(ctx context.Context, sb *sandbox) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clockSyncTimeout)
	defer cancel()
	entropy := make([]byte, 32)
	_, _ = rand.Read(entropy)
	err := sb.inst.Guest.Configure(ctx, &agentdv1.Configure{
		WallClockUnixMs: m.opts.Now().UnixMilli(),
		Entropy:         entropy,
	})
	if err != nil {
		m.log.Warn("clock sync after resume failed", "id", sb.info.ID, "err", err)
	}
}

func (m *Manager) pauseLocked(ctx context.Context, sb *sandbox, reason string) error {
	if err := sb.inst.VM.Pause(ctx); err != nil {
		m.stopLocked(context.WithoutCancel(ctx), sb, "pause failed: "+err.Error())
		return fmt.Errorf("%w: pause failed", ErrConflict)
	}
	sb.info.State = StatePaused
	sb.pauses++
	m.emit(Event{Sandbox: sb.info.ID, Owner: sb.info.Owner, From: StateRunning, To: StatePaused, Reason: reason})
	sb.lifecycle(StatePaused, reason)
	m.writeRecordLocked(sb)
	m.scheduleSave(ctx, sb)
	return nil
}

// Pause freezes a sandbox's vCPUs. Any later operation resumes it.
func (m *Manager) Pause(ctx context.Context, owner, id string) (_ Info, err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionPause, Sandbox: id}, &err)
	sb, err := m.lookup(owner, id)
	if err != nil {
		return Info{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	switch {
	case sb.info.State == StatePaused:
	case sb.info.State != StateRunning:
		return Info{}, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	case sb.active > 0:
		return Info{}, fmt.Errorf("%w: %d operations in flight", ErrConflict, sb.active)
	default:
		if err := m.pauseLocked(ctx, sb, "requested"); err != nil {
			return Info{}, err
		}
	}
	return m.view(sb), nil
}

func (m *Manager) Resume(ctx context.Context, owner, id string) (_ Info, err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionResume, Sandbox: id}, &err)
	sb, err := m.lookup(owner, id)
	if err != nil {
		return Info{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	switch sb.info.State {
	case StateRunning:
	case StatePaused:
		if err := m.resumeLocked(ctx, sb, "requested"); err != nil {
			return Info{}, err
		}
	default:
		return Info{}, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	}
	return m.view(sb), nil
}

// Delete destroys the sandbox and forgets it.
func (m *Manager) Delete(ctx context.Context, owner, id string) (err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionDelete, Sandbox: id}, &err)
	sb, err := m.lookup(owner, id)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	switch sb.info.State {
	case StateDeleted:
		sb.mu.Unlock()
		return fmt.Errorf("sandbox %s: %w", id, ErrNotFound)
	case StateStopped:
	case StateCreating, StateRunning, StatePaused:
		m.stopLocked(ctx, sb, "deleted")
	default:
		panic(fmt.Sprintf("unhandled state %q", sb.info.State))
	}
	sb.info.State = StateDeleted
	sb.mu.Unlock()
	m.mu.Lock()
	delete(m.sandboxes, id)
	m.mu.Unlock()
	return nil
}

// Snapshot captures a running or paused sandbox so new sandboxes can fork it.
func (m *Manager) Snapshot(ctx context.Context, owner, id string) (snapInfo SnapshotInfo, err error) {
	defer func() {
		m.audited(ctx, owner, audit.Entry{Action: audit.ActionSnapshot, Sandbox: id, Snapshot: snapInfo.ID}, &err)
	}()
	sb, err := m.lookup(owner, id)
	if err != nil {
		return SnapshotInfo{}, err
	}
	if err := m.checkDisk("snapshots"); err != nil {
		return SnapshotInfo{}, err
	}
	m.smu.Lock()
	mine := 0
	for _, s := range m.snapshots {
		if s.info.Owner == owner {
			mine++
		}
	}
	m.smu.Unlock()
	if mine >= m.opts.Limits.MaxSnapshotsPerKey {
		return SnapshotInfo{}, fmt.Errorf("%w: at most %d snapshots per key", ErrQuota, m.opts.Limits.MaxSnapshotsPerKey)
	}

	sb.mu.Lock()
	defer sb.mu.Unlock()
	wasRunning := sb.info.State == StateRunning
	if !wasRunning && sb.info.State != StatePaused {
		return SnapshotInfo{}, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	}
	vm := sb.inst.VM
	if wasRunning {
		if err := vm.Pause(ctx); err != nil {
			m.stopLocked(context.WithoutCancel(ctx), sb, "pause failed: "+err.Error())
			return SnapshotInfo{}, fmt.Errorf("%w: pause failed", ErrConflict)
		}
	}
	snapID := "snap-" + randomHex(8)
	dir := filepath.Join(m.opts.SnapshotDir, snapID)
	info := SnapshotInfo{
		ID: snapID, Owner: owner, Sandbox: id, Image: sb.inst.Key.Image,
		VCPU: sb.inst.Key.Shape.VCPU, MemoryMiB: sb.inst.Key.Shape.MemoryMiB, DiskMiB: sb.inst.Key.Shape.DiskMiB,
		CreatedAt: m.opts.Now(),
	}
	// The capture goes to a hidden directory and is renamed into place once
	// complete, so a crash midway never leaves a half-written snapshot.
	tmp := filepath.Join(m.opts.SnapshotDir, ".tmp-"+snapID)
	snap, err := m.capture(ctx, vm, sb.inst.Key, tmp, false)
	if err == nil {
		err = writeJSON(filepath.Join(tmp, metaFile), snapshotMeta{savedVM: snap, Info: info})
	}
	if err == nil {
		err = os.Rename(tmp, dir)
	}
	if wasRunning {
		if rerr := vm.Resume(ctx); rerr != nil {
			m.stopLocked(context.WithoutCancel(ctx), sb, "resume after snapshot failed: "+rerr.Error())
			err = errors.Join(err, rerr)
		} else {
			m.syncClock(ctx, sb)
		}
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		_ = os.RemoveAll(dir)
		return SnapshotInfo{}, fmt.Errorf("snapshot: %w", err)
	}
	files := savedFiles(dir)
	files.Key, files.BuiltAt = snap.Key, snap.SavedAt
	us := &userSnapshot{dir: dir, snap: files, info: info}
	m.smu.Lock()
	m.snapshots[snapID] = us
	m.smu.Unlock()
	m.log.Info("snapshot created", "snapshot", snapID, "sandbox", id, "owner", owner)
	sb.events.Append(activity.Event{Kind: activity.KindLifecycle, State: string(sb.info.State), Reason: "snapshot " + snapID})
	return us.info, nil
}

// capture saves a paused VM to dir: its state, memory, overlay and a link to
// its base disk. moveOverlay takes the overlay instead of copying it, for a VM
// that is about to be destroyed; ext4 has no reflinks, so a copy of a large
// overlay is the slow part of a capture.
func (m *Manager) capture(ctx context.Context, vm vmm.VM, key golden.Key, dir string, moveOverlay bool) (savedVM, error) {
	fp, err := m.vmmFingerprint()
	if err != nil {
		return savedVM{}, err
	}
	if err := vm.Save(ctx, vmm.SavedVM{Dir: dir}, moveOverlay); err != nil {
		return savedVM{}, err
	}
	return savedVM{Version: metaVersion, Key: key, VMM: fp, SavedAt: m.opts.Now()}, nil
}

func (m *Manager) ListSnapshots(owner string) []SnapshotInfo {
	m.smu.Lock()
	defer m.smu.Unlock()
	// Never nil: the API returns [] for none, not null.
	out := []SnapshotInfo{}
	for _, s := range m.snapshots {
		if s.info.Owner == owner {
			out = append(out, s.info)
		}
	}
	slices.SortFunc(out, func(a, b SnapshotInfo) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out
}

// DeleteSnapshot removes a snapshot. Sandboxes already forked from it keep
// running: their VMs hold hard links to the snapshot files.
func (m *Manager) DeleteSnapshot(ctx context.Context, owner, id string) (err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionDeleteSnapshot, Snapshot: id}, &err)
	m.smu.Lock()
	s := m.snapshots[id]
	if s == nil || s.info.Owner != owner {
		m.smu.Unlock()
		return fmt.Errorf("snapshot %s: %w", id, ErrNotFound)
	}
	delete(m.snapshots, id)
	m.smu.Unlock()
	return os.RemoveAll(s.dir)
}

// Reap enforces TTLs and idle timeouts and forgets long-stopped sandboxes.
func (m *Manager) Reap(ctx context.Context) {
	m.mu.Lock()
	all := slices.Collect(maps.Values(m.sandboxes))
	m.mu.Unlock()
	now := m.opts.Now()
	var forget []string
	for _, sb := range all {
		sb.mu.Lock()
		switch sb.info.State {
		case StateRunning, StatePaused:
			m.expireControlLocked(sb)
			if !now.Before(sb.info.ExpiresAt) {
				m.stopLocked(ctx, sb, "ttl expired")
			} else if sb.info.State == StateRunning && sb.active == 0 &&
				now.Sub(sb.info.LastActiveAt) >= time.Duration(sb.info.IdleTimeout) {
				_ = m.pauseLocked(ctx, sb, "idle")
			}
		case StateStopped:
			if now.Sub(sb.stoppedAt) >= stoppedRetention {
				forget = append(forget, sb.info.ID)
			}
		case StateCreating, StateDeleted:
		default:
			panic(fmt.Sprintf("unhandled state %q", sb.info.State))
		}
		sb.mu.Unlock()
	}
	if len(forget) > 0 {
		m.mu.Lock()
		for _, id := range forget {
			delete(m.sandboxes, id)
		}
		m.mu.Unlock()
	}
}

// Run reaps on an interval until ctx ends.
func (m *Manager) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Reap(ctx)
			m.flushRecords()
		}
	}
}

// Stats counts sandboxes by state.
func (m *Manager) Stats() map[State]int {
	m.mu.Lock()
	all := slices.Collect(maps.Values(m.sandboxes))
	m.mu.Unlock()
	out := map[State]int{}
	for _, sb := range all {
		sb.mu.Lock()
		out[sb.info.State]++
		sb.mu.Unlock()
	}
	return out
}

// ReasonKeyRevoked is the stop reason for sandboxes whose owner lost its keys.
const ReasonKeyRevoked = "api key revoked"

// Owners lists every owner with a live sandbox or a snapshot.
func (m *Manager) Owners() []string {
	seen := map[string]bool{}
	m.mu.Lock()
	all := slices.Collect(maps.Values(m.sandboxes))
	m.mu.Unlock()
	for _, sb := range all {
		sb.mu.Lock()
		if sb.info.State != StateStopped && sb.info.State != StateDeleted {
			seen[sb.info.Owner] = true
		}
		sb.mu.Unlock()
	}
	m.smu.Lock()
	for _, s := range m.snapshots {
		seen[s.info.Owner] = true
	}
	m.smu.Unlock()
	return slices.Sorted(maps.Keys(seen))
}

// RevokeOwner stops every sandbox and deletes every snapshot of owner, whose
// API keys were all revoked: nobody can reach them any more, so they would
// only hold resources until their TTL. It returns how many of each it removed.
func (m *Manager) RevokeOwner(ctx context.Context, owner string) (sandboxes, snapshots int) {
	m.mu.Lock()
	var mine []*sandbox
	for _, sb := range m.sandboxes {
		if sb.info.Owner == owner {
			mine = append(mine, sb)
		}
	}
	m.mu.Unlock()
	for _, sb := range mine {
		sb.mu.Lock()
		if sb.info.State == StateRunning || sb.info.State == StatePaused || sb.info.State == StateCreating {
			m.stopLocked(ctx, sb, ReasonKeyRevoked)
			sandboxes++
		}
		sb.mu.Unlock()
	}
	m.smu.Lock()
	var dirs []string
	for id, s := range m.snapshots {
		if s.info.Owner == owner {
			delete(m.snapshots, id)
			dirs = append(dirs, s.dir)
		}
	}
	m.smu.Unlock()
	for _, dir := range dirs {
		if err := os.RemoveAll(dir); err != nil {
			m.log.Error("deleting revoked owner's snapshot", "dir", dir, "err", err)
		}
	}
	if sandboxes > 0 || len(dirs) > 0 {
		m.log.Warn("removed a revoked owner's resources", "owner", owner, "sandboxes", sandboxes, "snapshots", len(dirs))
		m.audited(ctx, audit.System, audit.Entry{
			Action: audit.ActionRevoke, Owner: owner,
			Detail: fmt.Sprintf("%d sandboxes, %d snapshots", sandboxes, len(dirs)),
		}, nil)
	}
	return sandboxes, len(dirs)
}

// Close destroys every sandbox. User snapshots stay on disk.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	all := slices.Collect(maps.Values(m.sandboxes))
	m.sandboxes = map[string]*sandbox{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, sb := range all {
		wg.Go(func() {
			sb.mu.Lock()
			defer sb.mu.Unlock()
			if sb.info.State != StateStopped {
				m.stopLocked(ctx, sb, "shutdown")
			}
		})
	}
	wg.Wait()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

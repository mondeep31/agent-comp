package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/mondeep31/agent-comp/internal/audit"
	"github.com/mondeep31/agent-comp/internal/auth"
	"github.com/mondeep31/agent-comp/internal/config"
	"github.com/mondeep31/agent-comp/internal/diskguard"
	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/metrics"
	"github.com/mondeep31/agent-comp/internal/network"
	"github.com/mondeep31/agent-comp/internal/pool"
	"github.com/mondeep31/agent-comp/internal/sandbox"
	"github.com/mondeep31/agent-comp/internal/vmm"
	"github.com/mondeep31/agent-comp/internal/vmm/firecracker"
	"github.com/mondeep31/agent-comp/internal/vmm/remote"
)

const (
	// goldenReadyTimeout covers a cold boot plus, for display images, the
	// desktop session start and a snapshot of a larger memory file.
	goldenReadyTimeout = 90 * time.Second
)

// bootArgs is the image's kernel command line, plus ac.display=WxH for images
// with a screen. golden fingerprints boot args, so changing the display
// rebuilds the snapshot.
func bootArgs(img config.Image) string {
	args := img.BootArgs
	if args == "" {
		args = golden.DefaultBootArgs
	}
	if d := img.Display; d != nil {
		args += fmt.Sprintf(" ac.display=%dx%d", d.Width, d.Height)
	}
	return args
}

// New builds and starts every component. Golden snapshots build lazily in the
// background as the pool fills.
func New(ctx context.Context, cfg config.Config, log *slog.Logger) (_ *Daemon, err error) {
	keys, err := auth.Load(cfg.Auth.APIKeysFile)
	if err != nil {
		return nil, err
	}
	if keys.Len() == 0 {
		log.Warn("no api keys configured; every request will be rejected", "file", cfg.Auth.APIKeysFile)
	}

	ctx, cancel := context.WithCancel(ctx)
	d := &Daemon{cfg: cfg, log: log, keys: keys, cancel: cancel, metrics: metrics.New()}
	defer func() {
		if err != nil {
			_ = d.Close(context.WithoutCancel(ctx))
		}
	}()

	fc := cfg.Firecracker
	driver, netProvider, err := vmBackend(ctx, cfg, log)
	if err != nil {
		return nil, err
	}
	adopter := driver.(vmm.Adopter) //nolint:forcetypeassert // both backends adopt

	images := make([]golden.Image, 0, len(cfg.Images))
	specs := map[string]sandbox.ImageSpec{}
	warm := map[golden.Key]int{}
	for _, img := range cfg.Images {
		images = append(images, golden.Image{Name: img.Name, Kernel: img.Kernel, Rootfs: img.Rootfs, BootArgs: bootArgs(img)})
		s := cfg.ImageShape(img)
		shape := golden.Shape{VCPU: s.VCPU, MemoryMiB: s.MemoryMiB, DiskMiB: s.DiskMiB}
		specs[img.Name] = sandbox.ImageSpec{Rootfs: img.Rootfs, Shape: shape, Display: img.Display}
		warm[golden.Key{Image: img.Name, Shape: shape}] = cfg.ImagePoolSize(img)
	}
	snapshots, err := golden.New(golden.Options{
		Driver:         driver,
		Network:        netProvider,
		Dir:            filepath.Join(cfg.DataDir, "golden"),
		Images:         images,
		FirecrackerBin: fc.Binary,
		ReadyTimeout:   goldenReadyTimeout,
		Logger:         log,
	})
	if err != nil {
		return nil, err
	}

	vms, err := pool.New(pool.Options{
		Driver:             driver,
		Snapshots:          snapshots,
		Network:            netProvider,
		Warm:               warm,
		RefillConcurrency:  cfg.Pool.RefillConcurrency,
		DiskBandwidthMiBps: cfg.Limits.DiskBandwidthMiBps,
		Logger:             log,
	})
	if err != nil {
		return nil, err
	}
	d.disk = diskguard.New(cfg.DataDir, uint64(cfg.Disk.WarnFree), uint64(cfg.Disk.ReserveFree), log)
	d.disk.Check()
	if cfg.Audit.Enabled {
		if d.audit, err = audit.Open(filepath.Join(cfg.DataDir, "audit"), cfg.Audit.Retention, log); err != nil {
			return nil, fmt.Errorf("audit: %w", err)
		}
	}
	d.manager, err = sandbox.New(sandbox.Options{
		Source:         vms,
		Images:         specs,
		DefaultImage:   cfg.Images[0].Name,
		Defaults:       cfg.Sandbox,
		Limits:         cfg.Limits,
		Activity:       cfg.Activity,
		SnapshotDir:    filepath.Join(cfg.DataDir, "snapshots"),
		StateDir:       filepath.Join(cfg.DataDir, "state"),
		FirecrackerBin: fc.Binary,
		// Restored in either mode, so switching to destroy still brings
		// back what the last run saved.
		CheckpointDir:         filepath.Join(cfg.DataDir, "checkpoints"),
		CheckpointConcurrency: cfg.Shutdown.Concurrency,
		CheckpointPausedAfter: cfg.Shutdown.CheckpointPausedAfter,
		Audit:                 d.audit,
		Disk:                  d.disk,
		Egress:                cfg.EgressAllow(),
		Restrict:              restrictFunc(netProvider),
		Logger:                log,
		Events:                d.metrics.SandboxEvent,
	})
	if err != nil {
		_ = vms.Close(ctx)
		return nil, err
	}
	// Before the pool fills, so existing sandboxes get memory first. VMs that
	// kept running are adopted; sandboxes saved to disk are restored; any
	// other leftover VM (a warm pool VM, a half-created sandbox) is stopped.
	d.manager.AdoptSandboxes(ctx, func(ctx context.Context, id string, key golden.Key) (*pool.Instance, bool, error) {
		// A VM whose namespace could not be taken over would hold an
		// address the allocator could hand out again: leave it to be
		// stopped.
		if np, ok := netProvider.(*network.Provider); ok {
			if _, attached := np.Attached(id); !attached {
				return nil, false, errors.New("its network could not be taken over")
			}
		}
		return vms.Adopt(ctx, id, key)
	})
	d.manager.RestoreCheckpoints(ctx)
	d.manager.DropStaleRecords()
	for _, id := range adopter.ReleaseUnadopted(ctx) {
		if _, local := netProvider.(*network.Provider); local {
			_ = netProvider.Detach(ctx, id)
		}
	}
	// Keys revoked while acd was down.
	d.removeRevokedOwners(ctx)
	vms.Start(ctx)
	d.metrics.Watch(d.manager.Stats, vms.Stats)
	d.metrics.WatchDisk(d.disk.Usage)
	go d.disk.Run(ctx, 30*time.Second)
	go d.manager.Run(ctx, reapInterval)
	closeManager := func(ctx context.Context) error {
		mode := cfg.Shutdown.Mode
		if mode == config.ShutdownAuto {
			mode = config.ShutdownDetach
			if hostStopping(ctx) {
				mode = config.ShutdownCheckpoint
			}
		}
		log.Info("shutting down", "mode", mode)
		switch mode {
		case config.ShutdownDetach:
			d.manager.Detach()
		case config.ShutdownCheckpoint:
			return d.manager.Checkpoint(ctx)
		default:
			d.manager.Close(ctx)
		}
		return nil
	}
	d.closers = []func(context.Context) error{closeManager, vms.Close, func(context.Context) error { return d.audit.Close() }}
	newAPI(d)
	log.Info("acd ready", "images", len(images), "warm", cfg.TotalPoolSize(), "network", cfg.Network.Enabled, "keys", keys.Len())
	return d, nil
}

// vmBackend runs VMs in this process, or, with helper.socket set, in acvmm.
func vmBackend(ctx context.Context, cfg config.Config, log *slog.Logger) (vmm.Driver, vmm.NetworkProvider, error) {
	if cfg.Helper.Socket != "" {
		c, err := remote.Dial(ctx, cfg.Helper.Socket, VMRoots(cfg))
		if err != nil {
			return nil, nil, err
		}
		log.Info("running vms through acvmm", "socket", cfg.Helper.Socket)
		if n := c.Network(); n != nil {
			return c, n, nil
		}
		log.Warn("sandbox networking is disabled")
		return c, nil, nil
	}
	fc := cfg.Firecracker
	driver, err := firecracker.New(firecracker.Options{
		FirecrackerBin: fc.Binary,
		JailerBin:      fc.JailerBinary,
		ChrootBase:     fc.ChrootBase,
		UIDBase:        fc.UIDBase,
		CgroupParent:   fc.CgroupParent,
		MaxVMs:         MaxVMs(cfg),
		MemoryMaxMiB:   fc.CgroupMemoryMaxMiB,
		CPUWeight:      fc.CgroupCPUWeight,
		// Every mode keeps leftover VMs to adopt at startup: a crash
		// leaves them running whatever the shutdown mode.
		Adopt:  true,
		Logger: log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("vmm driver: %w", err)
	}
	if !cfg.Network.Enabled {
		log.Warn("sandbox networking is disabled")
		return driver, nil, nil
	}
	n := cfg.Network
	ncfg, err := network.ParseConfig(n.Instance, n.CIDR, n.Uplink, n.Nameservers, n.DenyCIDRs, cfg.Limits.NetBandwidthMbps)
	if err != nil {
		return nil, nil, err
	}
	ncfg.StateDir = EgressDir(cfg)
	p, err := network.New(ctx, ncfg, log, driver.Adoptable()...)
	if err != nil {
		return nil, nil, fmt.Errorf("network: %w", err)
	}
	return driver, p, nil
}

// restrictFunc returns how to restrict a VM's egress, or nil without
// networking.
func restrictFunc(n vmm.NetworkProvider) func(context.Context, string, []string) error {
	if r, ok := n.(vmm.EgressRestricter); ok {
		return r.Restrict
	}
	return nil
}

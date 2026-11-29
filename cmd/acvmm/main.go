//go:build linux

// Command acvmm is agent-comp's privileged VM helper. It runs as root, owns
// every Firecracker VM and its network, and serves the unprivileged acd over
// a unix socket (see internal/vmm/remote). It reads the same configuration
// file as acd.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/mondeep31/agent-comp/internal/config"
	"github.com/mondeep31/agent-comp/internal/daemon"
	"github.com/mondeep31/agent-comp/internal/network"
	"github.com/mondeep31/agent-comp/internal/version"
	"github.com/mondeep31/agent-comp/internal/vmm"
	"github.com/mondeep31/agent-comp/internal/vmm/firecracker"
	"github.com/mondeep31/agent-comp/internal/vmm/remote"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "acvmm:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "/etc/agent-comp/acd.yaml", "path to the config file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Version)
		return nil
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	h := cfg.Helper
	if h.Socket == "" {
		return errors.New("helper.socket is not set: acd runs its VMs itself")
	}
	acd, err := user.Lookup(h.User)
	if err != nil {
		return fmt.Errorf("helper.user: %w", err)
	}
	uid, _ := strconv.Atoi(acd.Uid)
	gid, _ := strconv.Atoi(acd.Gid)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fc := cfg.Firecracker
	driver, err := firecracker.New(firecracker.Options{
		FirecrackerBin: fc.Binary,
		JailerBin:      fc.JailerBinary,
		ChrootBase:     fc.ChrootBase,
		UIDBase:        fc.UIDBase,
		CgroupParent:   fc.CgroupParent,
		MaxVMs:         daemon.MaxVMs(cfg),
		MemoryMaxMiB:   fc.CgroupMemoryMaxMiB,
		CPUWeight:      fc.CgroupCPUWeight,
		Adopt:          true,
		Logger:         log,
	})
	if err != nil {
		return fmt.Errorf("vmm driver: %w", err)
	}
	var netProvider *network.Provider
	var np vmm.NetworkProvider
	if cfg.Network.Enabled {
		n := cfg.Network
		ncfg, err := network.ParseConfig(n.Instance, n.CIDR, n.Uplink, n.Nameservers, n.DenyCIDRs, cfg.Limits.NetBandwidthMbps)
		if err != nil {
			return err
		}
		ncfg.StateDir = daemon.EgressDir(cfg)
		if netProvider, err = network.New(ctx, ncfg, log, driver.Adoptable()...); err != nil {
			return fmt.Errorf("network: %w", err)
		}
		np = netProvider
	}
	// A sandboxing option can block openat2 (systemd's RestrictSUIDSGID
	// did, with ENOSYS), which would make every restore fail later on.
	if err := remote.CheckOpenat2(cfg.DataDir); err != nil {
		return fmt.Errorf("openat2 is not usable (check the unit's sandboxing options): %w", err)
	}
	images := map[string]remote.Image{}
	for _, img := range cfg.Images {
		images[img.Name] = remote.Image{Kernel: img.Kernel, Rootfs: img.Rootfs}
	}
	srv, err := remote.NewServer(remote.ServerOptions{
		Driver:    driver,
		Network:   np,
		Images:    images,
		Roots:     daemon.VMRoots(cfg),
		Staging:   filepath.Join(cfg.DataDir, "acvmm"),
		ClientUID: uid,
		ClientGID: gid,
		Logger:    log,
	})
	if err != nil {
		return err
	}
	srv.AdoptAll(ctx, func(id string) (*vmm.Network, bool) {
		if netProvider == nil {
			return nil, true
		}
		return netProvider.Attached(id)
	})

	// The unit's UMask (0077) would leave the directory closed to acd's
	// group, so set its mode explicitly, as for the socket below.
	sockDir := filepath.Dir(h.Socket)
	if err := os.MkdirAll(sockDir, 0o750); err != nil {
		return err
	}
	if err := os.Chown(sockDir, 0, gid); err != nil {
		return err
	}
	if err := os.Chmod(sockDir, 0o750); err != nil { //nolint:gosec // acd reaches the socket through the group
		return err
	}
	_ = os.Remove(h.Socket)
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "unix", h.Socket)
	if err != nil {
		return err
	}
	if err := os.Chown(h.Socket, 0, gid); err != nil {
		return err
	}
	if err := os.Chmod(h.Socket, 0o660); err != nil { //nolint:gosec // acd connects through the group
		return err
	}
	log.Info("acvmm ready", "version", version.Version, "socket", h.Socket, "client", h.User, "network", cfg.Network.Enabled)
	// VMs keep running when acvmm stops; the next acvmm adopts them.
	return srv.Serve(ctx, l.(*net.UnixListener)) //nolint:forcetypeassert // unix listener
}

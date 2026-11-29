// Package daemon assembles acd: VMM driver, network, golden snapshots, warm
// pool, sandbox manager and API.
package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/mondeep31/agent-comp/internal/api"
	"github.com/mondeep31/agent-comp/internal/audit"
	"github.com/mondeep31/agent-comp/internal/auth"
	"github.com/mondeep31/agent-comp/internal/config"
	"github.com/mondeep31/agent-comp/internal/diskguard"
	"github.com/mondeep31/agent-comp/internal/mcpserver"
	"github.com/mondeep31/agent-comp/internal/metrics"
	"github.com/mondeep31/agent-comp/internal/sandbox"
	"github.com/mondeep31/agent-comp/internal/version"
)

const reapInterval = 10 * time.Second

// Daemon is a running acd.
type Daemon struct {
	cfg     config.Config
	log     *slog.Logger
	keys    *auth.Keys
	manager *sandbox.Manager
	handler http.Handler
	metrics *metrics.Metrics
	audit   *audit.Log
	disk    *diskguard.Guard
	// closers run in order on Close.
	closers []func(context.Context) error
	cancel  context.CancelFunc
}

// Handler is the API handler, for serving on a custom listener.
func (d *Daemon) Handler() http.Handler { return d.handler }

func (d *Daemon) Manager() *sandbox.Manager { return d.manager }

// MetricsHandler serves Prometheus metrics.
func (d *Daemon) MetricsHandler() http.Handler { return d.metrics.Handler() }

// ReloadKeys re-reads the API keys file. Owners left with no key lose their
// sandboxes and snapshots; owners that still have a key (a rotation) keep them.
func (d *Daemon) ReloadKeys(ctx context.Context) error {
	if err := d.keys.Reload(); err != nil {
		return err
	}
	d.log.Info("api keys reloaded", "keys", d.keys.Len())
	d.removeRevokedOwners(ctx)
	return nil
}

// removeRevokedOwners removes the sandboxes and snapshots of owners that no
// longer have an API key.
func (d *Daemon) removeRevokedOwners(ctx context.Context) {
	for _, owner := range d.manager.Owners() {
		if !d.keys.Has(owner) {
			d.manager.RevokeOwner(ctx, owner)
		}
	}
}

// Serve serves the API on ln until ctx ends, then shuts down gracefully.
func (d *Daemon) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           d.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(d.log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		// Long-lived streams (MCP SSE, exec WebSockets) never go idle.
		err = srv.Close()
	}
	if serr := <-errc; !errors.Is(serr, http.ErrServerClosed) {
		err = errors.Join(err, serr)
	}
	return err
}

// Close destroys every sandbox and pooled VM.
func (d *Daemon) Close(ctx context.Context) error {
	d.cancel()
	var errs []error
	for _, c := range d.closers {
		errs = append(errs, c(ctx))
	}
	return errors.Join(errs...)
}

// goldenHeadroom covers golden builds that run alongside a full host.
const goldenHeadroom = 4

// MaxVMs is how many VMs the driver must have room for.
func MaxVMs(cfg config.Config) int {
	return cfg.Limits.MaxSandboxes + cfg.TotalPoolSize() + goldenHeadroom
}

// EgressDir keeps restricted sandboxes' egress policies for whoever runs
// their network (acvmm, or acd itself), so a restart restores them.
func EgressDir(cfg config.Config) string { return filepath.Join(cfg.DataDir, "egress") }

// VMRoots are the directories saved VMs live in, by the names acvmm knows.
func VMRoots(cfg config.Config) map[string]string {
	return map[string]string{
		"golden":      filepath.Join(cfg.DataDir, "golden"),
		"snapshots":   filepath.Join(cfg.DataDir, "snapshots"),
		"checkpoints": filepath.Join(cfg.DataDir, "checkpoints"),
	}
}

func newAPI(d *Daemon) {
	mcpServer := mcpserver.New(mcpserver.Local(d.manager), version.Version, d.log)
	d.handler = api.New(api.Options{
		Manager:           d.manager,
		Auth:              d.keys,
		RequestsPerSecond: d.cfg.Limits.RequestsPerSecond,
		Burst:             d.cfg.Limits.RequestBurst,
		Logger:            d.log,
		Extra:             map[string]http.Handler{"/v1/mcp": mcpserver.HTTPHandler(mcpServer)},
		Metrics:           d.metrics,
		Audit:             d.audit,
		Disk:              d.diskUsage(),
	}).Handler()
}

// diskUsage is the guard's last reading, or nil without a guard.
func (d *Daemon) diskUsage() func() diskguard.Usage {
	if d.disk == nil {
		return nil
	}
	return d.disk.Usage
}

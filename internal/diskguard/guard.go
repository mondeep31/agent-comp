// Package diskguard watches the free space on the disk that holds acd's
// data (golden snapshots, user snapshots, checkpoints, VM disks, the audit
// log) and says when it is running low, so acd can warn early and stop the
// optional large writes before the ones that keep sandboxes safe fail.
package diskguard

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Level is how full the disk is.
type Level int

const (
	// OK: more than the warning threshold is free.
	OK Level = iota
	// Low: below the warning threshold; everything still works.
	Low
	// Critical: below the reserve; new sandboxes and snapshots are refused
	// so the remaining space goes to saving the sandboxes that exist.
	Critical
)

func (l Level) String() string {
	switch l {
	case Low:
		return "low"
	case Critical:
		return "critical"
	default:
		return "ok"
	}
}

// Usage is one reading.
type Usage struct {
	Free, Total uint64
	Level       Level
}

// Guard polls one path's filesystem.
type Guard struct {
	path          string
	warn, reserve uint64
	log           *slog.Logger
	// statfs is for tests.
	statfs func(path string) (free, total uint64, err error)

	mu   sync.Mutex
	last Usage
	err  error
}

// New makes a guard; call Check or Run before relying on Level.
func New(path string, warn, reserve uint64, log *slog.Logger) *Guard {
	if log == nil {
		log = slog.Default()
	}
	return &Guard{path: path, warn: warn, reserve: reserve, log: log.With("component", "disk", "path", path), statfs: statfs}
}

// SetStatfs is for tests.
func (g *Guard) SetStatfs(f func(path string) (free, total uint64, err error)) { g.statfs = f }

func statfs(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize) //nolint:gosec,unconvert // positive; its type differs by OS
	return st.Bavail * bs, st.Blocks * bs, nil
}

// Check reads the disk now, logging once whenever the level changes.
func (g *Guard) Check() Usage {
	free, total, err := g.statfs(g.path)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		if g.err == nil {
			g.log.Error("cannot read free disk space", "err", err)
		}
		g.err = err
		return g.last
	}
	g.err = nil
	u := Usage{Free: free, Total: total, Level: g.levelFor(free)}
	if u.Level != g.last.Level {
		args := []any{"free_mib", free >> 20, "warn_mib", g.warn >> 20, "reserve_mib", g.reserve >> 20}
		switch u.Level {
		case Critical:
			g.log.Error("disk space critical: refusing new sandboxes and snapshots", args...)
		case Low:
			g.log.Warn("disk space low", args...)
		default:
			g.log.Info("disk space ok again", args...)
		}
	}
	g.last = u
	return u
}

func (g *Guard) levelFor(free uint64) Level {
	switch {
	case free < g.reserve:
		return Critical
	case free < g.warn:
		return Low
	default:
		return OK
	}
}

// Usage returns the last reading.
func (g *Guard) Usage() Usage {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.last
}

// Level reads the disk now and returns its level, so a refusal never acts
// on a stale reading.
func (g *Guard) Level() Level { return g.Check().Level }

// Critical reads the disk now and reports whether it is critically full.
func (g *Guard) Critical() bool { return g.Level() == Critical }

// Run checks every interval until ctx ends.
func (g *Guard) Run(ctx context.Context, interval time.Duration) {
	g.Check()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.Check()
		}
	}
}

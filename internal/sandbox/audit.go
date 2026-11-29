package sandbox

import (
	"context"
	"fmt"

	"github.com/mondeep31/agent-comp/internal/audit"
)

type requestIDKey struct{}

// WithRequestID tags ctx so audit entries can be matched to request logs.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// audited records one action taken by key on a resource of owner. Call it
// deferred with a pointer to the method's error, so the entry carries the
// outcome: defer m.audited(ctx, owner, audit.Entry{...}, &err).
func (m *Manager) audited(ctx context.Context, key string, e audit.Entry, err *error) {
	if m.opts.Audit == nil {
		return
	}
	e.Key = key
	if e.Owner == key {
		e.Owner = ""
	}
	if err != nil && *err != nil {
		e.Error = (*err).Error()
	}
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		e.RequestID = id
	}
	m.opts.Audit.Record(e)
}

// restrictEgress applies the owner's egress allowlist, if it has one, to a VM
// that has not run any of the owner's code yet.
func (m *Manager) restrictEgress(ctx context.Context, id, owner string) error {
	allow := m.opts.Egress[owner]
	if len(allow) == 0 {
		return nil
	}
	if m.opts.Restrict == nil {
		return fmt.Errorf("%w: key %q has an egress allowlist but sandbox networking is off", ErrInvalid, owner)
	}
	if err := m.opts.Restrict(ctx, id, allow); err != nil {
		return fmt.Errorf("restricting egress: %w", err)
	}
	return nil
}

// DiskLevel is satisfied by *diskguard.Guard: true while the data disk is
// critically full.
type DiskLevel interface {
	Critical() bool
}

// checkDisk refuses an operation that writes a lot to the data disk while it
// is critically full, so what is left goes to keeping existing sandboxes
// saved. Paused saves and shutdown checkpoints are not refused here: they
// check real free space themselves.
func (m *Manager) checkDisk(what string) error {
	if m.opts.Disk == nil || !m.opts.Disk.Critical() {
		return nil
	}
	return fmt.Errorf("%w: the host is low on disk space, so %s are paused", ErrQuota, what)
}

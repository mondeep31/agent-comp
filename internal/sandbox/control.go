package sandbox

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/audit"
)

// ControlTTL is how long a human keeps control of a screen without a
// heartbeat. A closed browser tab hands control back within this time.
const ControlTTL = 30 * time.Second

// ErrHumanControl is returned for agent input while a person controls the
// screen. It wraps ErrConflict.
var ErrHumanControl = fmt.Errorf("%w: a person is controlling this screen; screenshots still work, retry input later", ErrConflict)

// Control is a person's hold on a sandbox's screen. Holder is a secret: it
// is what lets a live view send input.
type Control struct {
	Holder    string    `json:"holder"`
	ExpiresAt time.Time `json:"expires_at"`
}

type control struct {
	holder  string
	expires time.Time
}

// controlledLocked reports whether someone holds control now. sb.mu is held.
func (m *Manager) controlledLocked(sb *sandbox) bool {
	return sb.control.holder != "" && m.opts.Now().Before(sb.control.expires)
}

func (m *Manager) holdsLocked(sb *sandbox, holder string) bool {
	return holder != "" && m.controlledLocked(sb) &&
		subtle.ConstantTimeCompare([]byte(holder), []byte(sb.control.holder)) == 1
}

// TakeControl gives a person the screen: until they release it or stop
// sending heartbeats, agents' input actions fail with ErrHumanControl.
func (m *Manager) TakeControl(ctx context.Context, owner, id string) (_ Control, err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionTakeControl, Sandbox: id}, &err)
	if _, err := m.display(owner, id); err != nil {
		return Control{}, err
	}
	sb, err := m.lookup(owner, id)
	if err != nil {
		return Control{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.info.State != StateRunning && sb.info.State != StatePaused {
		return Control{}, fmt.Errorf("%w: sandbox is %s", ErrConflict, sb.info.State)
	}
	if m.controlledLocked(sb) {
		return Control{}, fmt.Errorf("%w: someone else already controls this screen", ErrConflict)
	}
	sb.control = control{holder: randomHex(16), expires: m.opts.Now().Add(ControlTTL)}
	sb.events.Append(activity.Event{Kind: activity.KindControl, State: "taken", Reason: "a person took control; agent input is paused"})
	return Control{Holder: sb.control.holder, ExpiresAt: sb.control.expires}, nil
}

// Heartbeat extends a person's control.
func (m *Manager) Heartbeat(owner, id, holder string) (Control, error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return Control{}, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !m.holdsLocked(sb, holder) {
		return Control{}, fmt.Errorf("%w: you do not control this screen (it may have expired)", ErrConflict)
	}
	sb.control.expires = m.opts.Now().Add(ControlTTL)
	return Control{Holder: holder, ExpiresAt: sb.control.expires}, nil
}

// ReleaseControl hands the screen back to agents.
func (m *Manager) ReleaseControl(ctx context.Context, owner, id, holder string) (err error) {
	defer m.audited(ctx, owner, audit.Entry{Action: audit.ActionReleaseControl, Sandbox: id}, &err)
	sb, err := m.lookup(owner, id)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !m.holdsLocked(sb, holder) {
		return fmt.Errorf("%w: you do not control this screen (it may have expired)", ErrConflict)
	}
	sb.control = control{}
	sb.events.Append(activity.Event{Kind: activity.KindControl, State: "released", Reason: "agent input resumes"})
	return nil
}

// HoldsControl reports whether holder currently controls the screen.
func (m *Manager) HoldsControl(owner, id, holder string) bool {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return false
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return m.holdsLocked(sb, holder)
}

// checkAgentInput refuses agent input while a person controls the screen.
func (m *Manager) checkAgentInput(owner, id string) error {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if m.controlledLocked(sb) {
		return ErrHumanControl
	}
	return nil
}

// expireControlLocked clears control whose heartbeats stopped. sb.mu is held.
func (m *Manager) expireControlLocked(sb *sandbox) {
	if sb.control.holder != "" && !m.controlledLocked(sb) {
		sb.control = control{}
		sb.events.Append(activity.Event{Kind: activity.KindControl, State: "expired", Reason: "no heartbeat; agent input resumes"})
	}
}

// VNC opens the sandbox's live view: a raw RFB stream to the guest's VNC
// server. With a holder that controls the screen, it counts as activity
// (the sandbox stays awake while the person works) and control reports true;
// the caller lets input through only then. Without one it is a watcher: it
// fails with ErrConflict if the sandbox is not running, and does not keep
// it from pausing (the picture just freezes). Call done when the view ends.
func (m *Manager) VNC(ctx context.Context, owner, id, holder string) (conn net.Conn, done func(), control bool, err error) {
	if _, err := m.display(owner, id); err != nil {
		return nil, nil, false, err
	}
	if holder != "" {
		if !m.HoldsControl(owner, id, holder) {
			return nil, nil, false, fmt.Errorf("%w: you do not control this screen (it may have expired)", ErrConflict)
		}
		c, done, err := m.Use(ctx, owner, id)
		if err != nil {
			return nil, nil, false, err
		}
		conn, err := c.Tunnel(ctx, "vnc")
		if err != nil {
			done()
			return nil, nil, false, guestErr(err)
		}
		return conn, done, true, nil
	}
	sb, err := m.lookup(owner, id)
	if err != nil {
		return nil, nil, false, err
	}
	sb.mu.Lock()
	running, g := sb.info.State == StateRunning, sb.inst.Guest
	sb.mu.Unlock()
	if !running {
		return nil, nil, false, fmt.Errorf("%w: sandbox is not running", ErrConflict)
	}
	conn, err = g.Tunnel(ctx, "vnc")
	if err != nil {
		return nil, nil, false, guestErr(err)
	}
	return conn, func() {}, false, nil
}

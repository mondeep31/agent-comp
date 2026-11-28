package sandbox

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"

	"github.com/mondeep31/agent-comp/internal/activity"
)

// MaxRecordedText bounds the typed text kept in a computer event, in runes.
const MaxRecordedText = 256

// MaxEventsPage bounds one Events call.
const MaxEventsPage = 1000

// Events returns the sandbox's activity after seq `after`; see activity.Log.Since.
func (m *Manager) Events(owner, id string, after uint64, limit int) (events []activity.Event, next uint64, truncated bool, err error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return nil, 0, false, err
	}
	if limit <= 0 || limit > MaxEventsPage {
		limit = MaxEventsPage
	}
	events, next, truncated = sb.events.Since(after, limit)
	return events, next, truncated, nil
}

// Activity returns the sandbox's activity log, for streaming to watchers.
func (m *Manager) Activity(owner, id string) (*activity.Log, error) {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return nil, err
	}
	return sb.events, nil
}

// record appends to a sandbox's log. A sandbox deleted meanwhile is ignored.
func (m *Manager) record(owner, id string, e activity.Event) activity.Event {
	sb, err := m.lookup(owner, id)
	if err != nil {
		return e
	}
	return sb.events.Append(e)
}

// errText is what the log says about a failure. Like the API, it shows only
// errors meant for callers: others can contain host paths.
func errText(err error) string {
	if err == nil {
		return ""
	}
	for _, public := range []error{ErrNotFound, ErrInvalid, ErrQuota, ErrConflict, ErrPermission, ErrTooLarge, ErrUnavailable, ErrClosed} {
		if errors.Is(err, public) {
			return activity.Truncate(err.Error(), 256)
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	default:
		return "internal error"
	}
}

// commandText describes an exec for the log.
func commandText(req *ExecRequest) string {
	s := req.Command
	if s == "" {
		s = shellJoin(req.Argv)
	}
	return activity.Truncate(s, activity.MaxCommandBytes)
}

func shellJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && !strings.ContainsAny(a, " \t\n'\"\\$`;&|<>()*?[]{}!#~") {
			parts[i] = a
			continue
		}
		parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(parts, " ")
}

// computerEvent describes a computer-use action for the log.
func (m *Manager) computerEvent(a *ComputerAction) activity.Event {
	e := activity.Event{Kind: activity.KindComputer, Action: a.Action, Coordinate: a.Coordinate, Start: a.StartCoordinate}
	switch a.Action {
	case ActionType:
		r := []rune(a.Text)
		e.TextLen = len(r)
		if !m.opts.Activity.RedactText {
			if len(r) > MaxRecordedText {
				e.Text = string(r[:MaxRecordedText]) + "…"
			} else {
				e.Text = a.Text
			}
		}
	case ActionZoom:
		e.Coordinate = a.Region
	default:
		// Key names, chords and click modifiers, never free text.
		e.Text = activity.Truncate(a.Text, 64)
	}
	return e
}

// countingWriter counts bytes on their way to w, which may be nil.
type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	if c.w == nil {
		return len(p), nil
	}
	return c.w.Write(p)
}

// Package activity keeps a bounded, in-memory log of what happened in one
// sandbox: commands, file transfers, screen actions and lifecycle changes.
//
// The log is for people watching an agent. It never blocks the agent: a
// subscriber that falls behind is dropped, and it resumes from the last
// sequence number it saw.
package activity

import (
	"sync"
	"time"
)

// Kinds of events.
const (
	KindExec      = "exec"
	KindExecExit  = "exec_exit"
	KindFileRead  = "file_read"
	KindFileWrite = "file_write"
	KindComputer  = "computer"
	KindLifecycle = "lifecycle"
	KindControl   = "control"
)

// MaxCommandBytes bounds the command recorded for an exec.
const MaxCommandBytes = 1024

// Event is one thing that happened. Only the fields for its Kind are set.
type Event struct {
	Seq  uint64    `json:"seq"`
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	// Ref links an exec_exit to its exec event.
	Ref uint64 `json:"ref,omitempty"`
	// Error is set when the operation failed.
	Error string `json:"error,omitempty"`

	// exec
	Command   string `json:"command,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Streaming bool   `json:"streaming,omitempty"`
	// exec_exit
	ExitCode    *int32 `json:"exit_code,omitempty"`
	Signal      int32  `json:"signal,omitempty"`
	TimedOut    bool   `json:"timed_out,omitempty"`
	DurationMs  uint64 `json:"duration_ms,omitempty"`
	StdoutBytes int64  `json:"stdout_bytes,omitempty"`
	StderrBytes int64  `json:"stderr_bytes,omitempty"`

	// file_read, file_write
	Path string `json:"path,omitempty"`
	Size int64  `json:"size,omitempty"`

	// computer
	Action     string `json:"action,omitempty"`
	Coordinate []int  `json:"coordinate,omitempty"`
	Start      []int  `json:"start_coordinate,omitempty"`
	Text       string `json:"text,omitempty"`
	// TextLen is the length of typed text in characters, set even when the
	// text itself is redacted or truncated.
	TextLen int `json:"text_len,omitempty"`

	// lifecycle and control
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// subBuffer is how many events a subscriber may fall behind before it is
// dropped.
const subBuffer = 256

// Log is a ring of a sandbox's most recent events.
type Log struct {
	mu     sync.Mutex
	buf    []Event
	start  int // index of the oldest event in buf once full
	size   int
	next   uint64
	subs   map[chan Event]struct{}
	closed bool
	now    func() time.Time
}

// NewLog keeps the last size events. now may be nil.
func NewLog(size int, now func() time.Time) *Log {
	if size < 1 {
		size = 1
	}
	if now == nil {
		now = time.Now
	}
	return &Log{buf: make([]Event, 0, min(size, 64)), size: size, next: 1, subs: map[chan Event]struct{}{}, now: now}
}

// NewLogFrom is NewLog seeded with events saved from an earlier log, oldest
// first, such as across a restart. Sequence numbers continue after the last
// one, so readers' cursors stay valid.
func NewLogFrom(size int, now func() time.Time, events []Event) *Log {
	l := NewLog(size, now)
	if len(events) > l.size {
		events = events[len(events)-l.size:]
	}
	l.buf = append(l.buf, events...)
	if n := len(events); n > 0 {
		l.next = events[n-1].Seq + 1
	}
	return l
}

// Skip advances the next sequence number by n without recording events, so
// numbers that may have been handed out before a crash are never reused.
func (l *Log) Skip(n uint64) {
	l.mu.Lock()
	l.next += n
	l.mu.Unlock()
}

// Append records e, filling in Seq and Time, and returns it.
func (l *Log) Append(e Event) Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.Seq = l.next
	l.next++
	if e.Time.IsZero() {
		e.Time = l.now().UTC()
	}
	if len(l.buf) < l.size {
		l.buf = append(l.buf, e)
	} else {
		l.buf[l.start] = e
		l.start = (l.start + 1) % l.size
	}
	for ch := range l.subs {
		select {
		case ch <- e:
		default:
			// Too slow: drop it rather than hold up the agent.
			delete(l.subs, ch)
			close(ch)
		}
	}
	return e
}

// Since returns up to limit events with Seq > after, oldest first (limit <= 0
// means all retained). next is the Seq to pass as after to continue, and
// truncated reports whether events after `after` are missing: overwritten,
// or lost in a restart (see Skip).
func (l *Log) Since(after uint64, limit int) (events []Event, next uint64, truncated bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.buf)
	prev := after
	for i := range n {
		e := l.at(i)
		if e.Seq <= after {
			continue
		}
		if limit > 0 && len(events) == limit {
			break
		}
		if e.Seq != prev+1 {
			truncated = true
		}
		prev = e.Seq
		events = append(events, e)
	}
	next = after
	if len(events) > 0 {
		next = events[len(events)-1].Seq
	}
	return events, next, truncated
}

// Tail returns the last n events, oldest first.
func (l *Log) Tail(n int) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	n = min(n, len(l.buf))
	out := make([]Event, 0, n)
	for i := len(l.buf) - n; i < len(l.buf); i++ {
		out = append(out, l.at(i))
	}
	return out
}

// Last returns the newest event, if any.
func (l *Log) Last() (Event, bool) {
	t := l.Tail(1)
	if len(t) == 0 {
		return Event{}, false
	}
	return t[0], true
}

func (l *Log) at(i int) Event { return l.buf[(l.start+i)%len(l.buf)] }

// Subscribe streams events appended from now on. The channel is closed when
// cancel is called, when the log closes, or when the subscriber falls more
// than a buffer behind; callers then catch up with Since.
func (l *Log) Subscribe() (events <-chan Event, cancel func()) {
	ch := make(chan Event, subBuffer)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		close(ch)
		return ch, func() {}
	}
	l.subs[ch] = struct{}{}
	return ch, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if _, ok := l.subs[ch]; ok {
			delete(l.subs, ch)
			close(ch)
		}
	}
}

// Close ends every subscription. Appends after Close are still kept, so the
// final events of a stopped sandbox stay readable.
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for ch := range l.subs {
		delete(l.subs, ch)
		close(ch)
	}
}

// Closed reports whether Close was called.
func (l *Log) Closed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Truncate shortens s to at most n bytes without splitting a UTF-8 sequence.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

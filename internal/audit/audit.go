// Package audit keeps a durable, per-day log of what each API key did:
// sandboxes created, deleted, paused, snapshotted, commands run, files
// written, screen actions, human control, key revocations.
//
// Unlike a sandbox's activity log, it outlives the sandbox and acd
// restarts. It records what happened and to which resource, never command
// text or file contents: a command is kept as its length and a short hash.
package audit

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Actions.
const (
	ActionCreate         = "create"
	ActionDelete         = "delete"
	ActionPause          = "pause"
	ActionResume         = "resume"
	ActionSnapshot       = "snapshot"
	ActionDeleteSnapshot = "delete_snapshot"
	ActionExec           = "exec"
	ActionWriteFile      = "write_file"
	ActionReadFile       = "read_file"
	ActionComputer       = "computer"
	ActionTakeControl    = "take_control"
	ActionReleaseControl = "release_control"
	ActionRevoke         = "revoke"
	ActionStop           = "stop"
)

// System is the actor for things acd does on its own (TTLs, revocations).
const System = "system"

// Entry is one audited action.
type Entry struct {
	Time time.Time `json:"time"`
	// Key is the name of the API key that acted, or System.
	Key string `json:"key"`
	// Owner is the key name that owns the resource, when it differs.
	Owner    string `json:"owner,omitempty"`
	Action   string `json:"action"`
	Sandbox  string `json:"sandbox,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	// Detail is short and never holds secrets: a file path, an image, a
	// screen action, a stop reason, or a command's length and hash.
	Detail    string `json:"detail,omitempty"`
	Error     string `json:"error,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// Log appends entries to one file per UTC day under a directory.
type Log struct {
	dir       string
	retention time.Duration
	log       *slog.Logger
	now       func() time.Time

	mu   sync.Mutex
	day  string
	file *os.File
}

// Open prepares dir and removes files older than retention (0 keeps all).
func Open(dir string, retention time.Duration, logger *slog.Logger) (*Log, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	l := &Log{dir: dir, retention: retention, log: logger.With("component", "audit"), now: time.Now}
	l.prune()
	return l, nil
}

// SetClock is for tests.
func (l *Log) SetClock(now func() time.Time) { l.now = now }

// Record appends e, stamping its time. Write failures are logged: an action
// must not fail because its audit line could not be written.
func (l *Log) Record(e Entry) {
	if l == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = l.now().UTC()
	}
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	data = append(data, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.rotate(e.Time); err != nil {
		l.log.Error("opening audit file", "err", err)
		return
	}
	if _, err := l.file.Write(data); err != nil {
		l.log.Error("writing audit entry", "err", err)
		return
	}
	if err := l.file.Sync(); err != nil {
		l.log.Error("syncing audit file", "err", err)
	}
}

func (l *Log) rotate(t time.Time) error {
	day := t.UTC().Format(time.DateOnly)
	if day == l.day && l.file != nil {
		return nil
	}
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	f, err := os.OpenFile(filepath.Join(l.dir, day+".jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640) //nolint:gosec // root reads it through the group
	if err != nil {
		return err
	}
	l.file, l.day = f, day
	go l.prune()
	return nil
}

// prune deletes day files older than the retention.
func (l *Log) prune() {
	if l.retention <= 0 {
		return
	}
	cutoff := l.now().UTC().Add(-l.retention).Format(time.DateOnly)
	entries, _ := os.ReadDir(l.dir)
	for _, e := range entries {
		day, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if ok && day < cutoff {
			_ = os.Remove(filepath.Join(l.dir, e.Name()))
		}
	}
}

// Close closes the current file.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Query returns up to limit entries about key (as actor or owner) at or
// after since, oldest first.
func (l *Log) Query(_ context.Context, key string, since time.Time, limit int) ([]Entry, error) {
	if l == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, err
	}
	var days []string
	for _, e := range entries {
		day, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if ok && day >= since.UTC().Format(time.DateOnly) {
			days = append(days, day)
		}
	}
	slices.Sort(days)
	out := []Entry{}
	for _, day := range days {
		f, err := os.Open(filepath.Join(l.dir, day+".jsonl"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			var e Entry
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			if e.Time.Before(since) || (e.Key != key && e.Owner != key) {
				continue
			}
			out = append(out, e)
			if limit > 0 && len(out) == limit {
				f.Close()
				return out, nil
			}
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("audit: reading %s: %w", day, err)
		}
	}
	return out, nil
}

// CommandDigest describes a command without recording it.
func CommandDigest(cmd string) string {
	sum := sha256.Sum256([]byte(cmd))
	return fmt.Sprintf("%d bytes sha256:%s", len(cmd), hex.EncodeToString(sum[:6]))
}

package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecordQueryAndRotation(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	day1 := time.Date(2026, 11, 1, 23, 59, 0, 0, time.UTC)
	l.Record(Entry{Time: day1, Key: "alice", Action: ActionCreate, Sandbox: "sb-1"})
	l.Record(Entry{Time: day1.Add(2 * time.Minute), Key: "bob", Action: ActionCreate, Sandbox: "sb-2"})
	l.Record(Entry{Time: day1.Add(3 * time.Minute), Key: System, Owner: "alice", Action: ActionStop, Sandbox: "sb-1"})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 2 {
		t.Fatalf("files = %v, want one per day", files)
	}
	// Reopened, it reads everything back: the log survives restarts.
	l, _ = Open(dir, 0, nil)
	got, err := l.Query(t.Context(), "alice", day1.Add(-time.Hour), 0)
	if err != nil || len(got) != 2 || got[0].Action != ActionCreate || got[1].Key != System {
		t.Fatalf("alice = %+v, %v", got, err)
	}
	if got, _ := l.Query(t.Context(), "alice", day1.Add(time.Minute), 0); len(got) != 1 {
		t.Fatalf("since filter = %+v", got)
	}
	if got, _ := l.Query(t.Context(), "bob", day1.Add(-time.Hour), 0); len(got) != 1 || got[0].Sandbox != "sb-2" {
		t.Fatalf("bob = %+v", got)
	}
	if st, _ := os.Stat(filepath.Join(dir, "2026-11-01.jsonl")); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", st.Mode())
	}
}

func TestRetentionPrunesOldDays(t *testing.T) {
	dir := t.TempDir()
	for _, day := range []string{"2026-01-01", "2026-11-28"} {
		if err := os.WriteFile(filepath.Join(dir, day+".jsonl"), nil, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	l, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.SetClock(func() time.Time { return time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC) })
	l.retention = 30 * 24 * time.Hour
	l.prune()
	files, _ := os.ReadDir(dir)
	if len(files) != 1 || files[0].Name() != "2026-11-28.jsonl" {
		t.Fatalf("after prune: %v", files)
	}
}

func TestCommandDigestHidesTheCommand(t *testing.T) {
	d := CommandDigest("curl -H 'Authorization: Bearer abc' https://x")
	if strings.Contains(d, "Bearer") || !strings.HasPrefix(d, "45 bytes sha256:") {
		t.Fatalf("digest = %q", d)
	}
}

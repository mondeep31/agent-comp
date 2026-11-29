package diskguard

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestLevelsAndTransitionLogging(t *testing.T) {
	var logs bytes.Buffer
	g := New("/data", 10<<30, 4<<30, slog.New(slog.NewTextHandler(&logs, nil)))
	free := uint64(20 << 30)
	g.SetStatfs(func(string) (uint64, uint64, error) { return free, 77 << 30, nil })

	for _, step := range []struct {
		free uint64
		want Level
	}{
		{20 << 30, OK},
		{20 << 30, OK},
		{8 << 30, Low},
		{7 << 30, Low},
		{3 << 30, Critical},
		{1 << 30, Critical},
		{12 << 30, OK},
	} {
		free = step.free
		if got := g.Level(); got != step.want {
			t.Fatalf("free %d GiB: level %v, want %v", step.free>>30, got, step.want)
		}
	}
	out := logs.String()
	// One line per change: low, critical, ok again; repeats are not logged.
	for word, n := range map[string]int{"disk space low": 1, "disk space critical": 1, "disk space ok again": 1} {
		if c := strings.Count(out, word); c != n {
			t.Errorf("%q logged %d times, want %d:\n%s", word, c, n, out)
		}
	}
	if u := g.Usage(); u.Free != 12<<30 || u.Total != 77<<30 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestStatfsErrorKeepsTheLastReading(t *testing.T) {
	g := New("/data", 10<<30, 4<<30, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	g.SetStatfs(func(string) (uint64, uint64, error) { return 1 << 30, 77 << 30, nil })
	if g.Level() != Critical {
		t.Fatal("not critical")
	}
	g.SetStatfs(func(string) (uint64, uint64, error) { return 0, 0, errors.New("boom") })
	if g.Level() != Critical {
		t.Fatal("an unreadable disk reset the level")
	}
}

func TestRealFilesystem(t *testing.T) {
	g := New(t.TempDir(), 0, 0, nil)
	if u := g.Check(); u.Total == 0 || u.Free > u.Total || u.Level != OK {
		t.Fatalf("usage = %+v", u)
	}
}

package activity_test

import (
	"testing"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
)

func seqs(evs []activity.Event) []uint64 {
	out := make([]uint64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

func equal(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRingAndSince(t *testing.T) {
	l := activity.NewLog(3, nil)
	for range 5 {
		l.Append(activity.Event{Kind: activity.KindExec})
	}
	tests := []struct {
		name      string
		after     uint64
		limit     int
		want      []uint64
		next      uint64
		truncated bool
	}{
		{name: "from start", after: 0, want: []uint64{3, 4, 5}, next: 5, truncated: true},
		{name: "contiguous", after: 2, want: []uint64{3, 4, 5}, next: 5},
		{name: "partial", after: 3, want: []uint64{4, 5}, next: 5},
		{name: "limit", after: 2, limit: 2, want: []uint64{3, 4}, next: 4},
		{name: "caught up", after: 5, want: []uint64{}, next: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evs, next, trunc := l.Since(tt.after, tt.limit)
			if !equal(seqs(evs), tt.want) || next != tt.next || trunc != tt.truncated {
				t.Fatalf("Since(%d, %d) = %v next %d truncated %v; want %v next %d truncated %v",
					tt.after, tt.limit, seqs(evs), next, trunc, tt.want, tt.next, tt.truncated)
			}
		})
	}
	if got := seqs(l.Tail(2)); !equal(got, []uint64{4, 5}) {
		t.Fatalf("Tail(2) = %v", got)
	}
	if last, ok := l.Last(); !ok || last.Seq != 5 {
		t.Fatalf("Last = %v %v", last, ok)
	}
}

func TestAppendStampsTime(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := activity.NewLog(4, func() time.Time { return at })
	if e := l.Append(activity.Event{Kind: activity.KindLifecycle}); !e.Time.Equal(at) || e.Seq != 1 {
		t.Fatalf("event = %+v", e)
	}
}

func TestSubscribe(t *testing.T) {
	l := activity.NewLog(1000, nil)
	ch, cancel := l.Subscribe()
	l.Append(activity.Event{Kind: activity.KindExec})
	if e := <-ch; e.Seq != 1 {
		t.Fatalf("got %+v", e)
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel open after cancel")
	}
	cancel() // idempotent
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	l := activity.NewLog(10000, nil)
	ch, cancel := l.Subscribe()
	defer cancel()
	// Never read: the log must not block, and drops the subscriber.
	for range 1000 {
		l.Append(activity.Event{Kind: activity.KindComputer})
	}
	n := 0
	for range ch {
		n++
	}
	if n == 0 || n >= 1000 {
		t.Fatalf("slow subscriber received %d events before being dropped", n)
	}
}

func TestCloseEndsSubscriptions(t *testing.T) {
	l := activity.NewLog(10, nil)
	ch, _ := l.Subscribe()
	l.Close()
	if _, ok := <-ch; ok {
		t.Fatal("open after Close")
	}
	late, _ := l.Subscribe()
	if _, ok := <-late; ok {
		t.Fatal("subscription after Close is open")
	}
	l.Append(activity.Event{Kind: activity.KindLifecycle})
	if evs, _, _ := l.Since(0, 0); len(evs) != 1 {
		t.Fatalf("events after close = %d", len(evs))
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 3, "hel…"},
		{"héllo", 2, "h…"}, // never splits é
		{"", 0, ""},
	}
	for _, tt := range tests {
		if got := activity.Truncate(tt.in, tt.n); got != tt.want {
			t.Errorf("Truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
	}
}

func TestNewLogFromContinuesSequence(t *testing.T) {
	old := activity.NewLog(3, nil)
	for range 5 {
		old.Append(activity.Event{Kind: activity.KindExec})
	}
	saved := old.Tail(3)

	for name, size := range map[string]int{"same size": 3, "smaller": 2} {
		t.Run(name, func(t *testing.T) {
			l := activity.NewLogFrom(size, nil, saved)
			want := []uint64{3, 4, 5}[3-size:]
			if got := seqs(l.Tail(10)); !equal(got, want) {
				t.Fatalf("restored = %v, want %v", got, want)
			}
			if e := l.Append(activity.Event{Kind: activity.KindLifecycle}); e.Seq != 6 {
				t.Fatalf("next seq = %d, want 6", e.Seq)
			}
			evs, _, truncated := l.Since(4, 0)
			if got := seqs(evs); !equal(got, []uint64{5, 6}) || truncated {
				t.Fatalf("Since(4) = %v truncated=%v", got, truncated)
			}
		})
	}
	if e := activity.NewLogFrom(3, nil, nil).Append(activity.Event{}); e.Seq != 1 {
		t.Fatalf("empty seed: seq = %d", e.Seq)
	}
}

func TestSkipLeavesAGapThatReadsAsTruncated(t *testing.T) {
	l := activity.NewLog(10, nil)
	l.Append(activity.Event{})
	l.Append(activity.Event{})
	l.Skip(100)
	if e := l.Append(activity.Event{}); e.Seq != 103 {
		t.Fatalf("seq after skip = %d", e.Seq)
	}
	if evs, _, truncated := l.Since(2, 0); len(evs) != 1 || !truncated {
		t.Fatalf("Since(2) across the gap = %v truncated=%v", seqs(evs), truncated)
	}
	if evs, _, truncated := l.Since(0, 0); len(evs) != 3 || !truncated {
		t.Fatalf("Since(0) = %v truncated=%v", seqs(evs), truncated)
	}
	if _, _, truncated := l.Since(103, 0); truncated {
		t.Fatal("caught-up reader reported truncated")
	}
}

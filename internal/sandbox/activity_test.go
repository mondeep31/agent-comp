package sandbox_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	agentdv1 "github.com/mondeep31/agent-comp/gen/go/agentcomp/agentd/v1"
	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

func kinds(evs []activity.Event) string {
	parts := make([]string, len(evs))
	for i, e := range evs {
		parts[i] = e.Kind
		if e.Action != "" {
			parts[i] += ":" + e.Action
		}
		if e.State != "" {
			parts[i] += ":" + e.State
		}
	}
	return strings.Join(parts, " ")
}

func allEvents(t *testing.T, m *sandbox.Manager, owner, id string) []activity.Event {
	t.Helper()
	evs, _, _, err := m.Events(owner, id, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestActivityRecordsWhatTheAgentDid(t *testing.T) {
	f := newDesktopFixture(t)
	ctx := t.Context()
	desk, err := f.m.Create(ctx, sandbox.CreateRequest{Owner: "alice", Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Exec(ctx, "alice", desk.ID, &sandbox.ExecRequest{Command: "echo hello", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.WriteFile(ctx, "alice", desk.ID, "/work/a.txt", 0o644, false, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := f.m.ReadFile(ctx, "alice", desk.ID, "/work/a.txt", &buf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ReadFile(ctx, "alice", desk.ID, "/missing", &buf); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := f.m.Computer(ctx, "alice", desk.ID, &sandbox.ComputerAction{Action: "left_click", Coordinate: []int{10, 20}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Computer(ctx, "alice", desk.ID, &sandbox.ComputerAction{Action: "type", Text: "secret"}); err != nil {
		t.Fatal(err)
	}
	// Watching is not part of the story.
	if _, err := f.m.Screenshot(ctx, "alice", desk.ID, sandbox.ScreenshotOptions{Observe: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Pause(ctx, "alice", desk.ID); err != nil {
		t.Fatal(err)
	}

	evs := allEvents(t, f.m, "alice", desk.ID)
	want := "lifecycle:running exec exec_exit file_write file_read file_read computer:left_click computer:type lifecycle:paused"
	if got := kinds(evs); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	exec, exit := evs[1], evs[2]
	if exec.Command != "echo hello" || exec.Cwd != "/tmp" || exit.Ref != exec.Seq || exit.ExitCode == nil || *exit.ExitCode != 0 || exit.StdoutBytes != 6 {
		t.Fatalf("exec = %+v, exit = %+v", exec, exit)
	}
	if evs[3].Path != "/work/a.txt" || evs[3].Size != 3 || evs[4].Size != 3 {
		t.Fatalf("files = %+v %+v", evs[3], evs[4])
	}
	if evs[5].Error == "" || !strings.Contains(evs[5].Error, "not found") {
		t.Fatalf("failed read = %+v", evs[5])
	}
	if c := evs[6]; len(c.Coordinate) != 2 || c.Coordinate[0] != 10 {
		t.Fatalf("click = %+v", c)
	}
	if typ := evs[7]; typ.Text != "secret" || typ.TextLen != 6 {
		t.Fatalf("type = %+v", typ)
	}

	got, _ := f.m.Get("alice", desk.ID)
	if got.LastActivity == nil || got.LastActivity.State != "paused" {
		t.Fatalf("last_activity = %+v", got.LastActivity)
	}
	// Other owners cannot read the log.
	if _, _, _, err := f.m.Events("bob", desk.ID, 0, 0); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("bob: %v", err)
	}
}

func TestActivityRedactsTypedText(t *testing.T) {
	f := newFixture(t, func(o *sandbox.Options) {
		withDesktop(o)
		o.Activity.RedactText = true
	})
	f.src.Displays = map[string]*agentdv1.Display{"desktop": {Width: 1280, Height: 800, Ready: true}}
	ctx := t.Context()
	desk, err := f.m.Create(ctx, sandbox.CreateRequest{Owner: "alice", Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Computer(ctx, "alice", desk.ID, &sandbox.ComputerAction{Action: "type", Text: "hunter2"}); err != nil {
		t.Fatal(err)
	}
	evs := allEvents(t, f.m, "alice", desk.ID)
	if e := evs[len(evs)-1]; e.Text != "" || e.TextLen != 7 {
		t.Fatalf("redacted type = %+v", e)
	}
}

func TestActivityStreamEndsWhenStopped(t *testing.T) {
	f := newFixture(t, nil)
	ctx := t.Context()
	info, err := f.m.Create(ctx, sandbox.CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	log, err := f.m.Activity("alice", info.ID)
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel := log.Subscribe()
	defer cancel()
	if _, err := f.m.Exec(ctx, "alice", info.ID, &sandbox.ExecRequest{Argv: []string{"echo", "a b"}}); err != nil {
		t.Fatal(err)
	}
	if e := <-ch; e.Kind != activity.KindExec || e.Command != "echo 'a b'" {
		t.Fatalf("live event = %+v", e)
	}
	if e := <-ch; e.Kind != activity.KindExecExit {
		t.Fatalf("live event = %+v", e)
	}
	if err := f.m.Delete(ctx, "alice", info.ID); err != nil {
		t.Fatal(err)
	}
	for range ch { //nolint:revive // drain until closed
	}
	if !log.Closed() {
		t.Fatal("log not closed after delete")
	}
}

func TestControlExpiresWithoutHeartbeat(t *testing.T) {
	f := newDesktopFixture(t)
	ctx := t.Context()
	desk, err := f.m.Create(ctx, sandbox.CreateRequest{Owner: "alice", Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := f.m.TakeControl(t.Context(), "alice", desk.ID)
	if err != nil {
		t.Fatal(err)
	}
	click := &sandbox.ComputerAction{Action: "left_click", Coordinate: []int{1, 1}}
	if _, err := f.m.Computer(ctx, "alice", desk.ID, click); !errors.Is(err, sandbox.ErrHumanControl) || !errors.Is(err, sandbox.ErrConflict) {
		t.Fatalf("agent input while controlled: %v", err)
	}
	if evs := allEvents(t, f.m, "alice", desk.ID); !strings.Contains(evs[len(evs)-1].Error, "person is controlling") {
		t.Fatalf("refused action not recorded: %+v", evs[len(evs)-1])
	}
	f.clock.Advance(sandbox.ControlTTL / 2)
	if _, err := f.m.Heartbeat("alice", desk.ID, ctl.Holder); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(sandbox.ControlTTL - time.Second)
	if !f.m.HoldsControl("alice", desk.ID, ctl.Holder) {
		t.Fatal("heartbeat did not extend control")
	}
	f.clock.Advance(2 * time.Second)
	f.m.Reap(ctx)
	if f.m.HoldsControl("alice", desk.ID, ctl.Holder) {
		t.Fatal("control outlived its heartbeats")
	}
	if _, err := f.m.Computer(ctx, "alice", desk.ID, click); err != nil {
		t.Fatalf("agent input after expiry: %v", err)
	}
	if _, err := f.m.Heartbeat("alice", desk.ID, ctl.Holder); !errors.Is(err, sandbox.ErrConflict) {
		t.Fatalf("late heartbeat: %v", err)
	}
	var states []string
	for _, e := range allEvents(t, f.m, "alice", desk.ID) {
		if e.Kind == activity.KindControl {
			states = append(states, e.State)
		}
	}
	if strings.Join(states, ",") != "taken,expired" {
		t.Fatalf("control events = %v", states)
	}
}

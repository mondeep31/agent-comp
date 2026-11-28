package api_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/api"
	"github.com/mondeep31/agent-comp/internal/client"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

func TestEventsAPI(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	sb, err := e.alice.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.alice.Exec(ctx, sb.ID, &sandbox.ExecRequest{Command: "echo hi"}); err != nil {
		t.Fatal(err)
	}
	page, err := e.alice.Events(ctx, sb.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 3 || page.Events[1].Command != "echo hi" || page.Next != page.Events[2].Seq {
		t.Fatalf("events = %+v", page)
	}
	page, err = e.alice.Events(ctx, sb.ID, page.Next, 0)
	if err != nil || len(page.Events) != 0 {
		t.Fatalf("caught up = %+v, %v", page, err)
	}
	limited, err := e.alice.Events(ctx, sb.ID, 0, 1)
	if err != nil || len(limited.Events) != 1 {
		t.Fatalf("limit 1 = %+v, %v", limited, err)
	}
	got, err := e.alice.Get(ctx, sb.ID)
	if err != nil || got.LastActivity == nil || got.LastActivity.Kind != activity.KindExecExit {
		t.Fatalf("last_activity = %+v, %v", got.LastActivity, err)
	}

	var ce *client.Error
	if _, err := e.bob.Events(ctx, sb.ID, 0, 0); !errors.As(err, &ce) || ce.Status != http.StatusNotFound {
		t.Fatalf("bob: %v", err)
	}
	err = e.bob.FollowEvents(ctx, sb.ID, 0, func(activity.Event) error { return nil }, nil)
	if !errors.As(err, &ce) || ce.Status != http.StatusNotFound {
		t.Fatalf("bob follow: %v", err)
	}
}

func TestFollowEvents(t *testing.T) {
	e := setup(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sb, err := e.alice.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan activity.Event, 64)
	done := make(chan error, 1)
	go func() {
		done <- e.alice.FollowEvents(ctx, sb.ID, 0, func(ev activity.Event) error {
			got <- ev
			return nil
		}, nil)
	}()
	next := func() activity.Event {
		t.Helper()
		select {
		case ev := <-got:
			return ev
		case <-ctx.Done():
			t.Fatal("timed out waiting for an event")
			return activity.Event{}
		}
	}
	// Backlog first, then live events in order.
	if ev := next(); ev.Kind != activity.KindLifecycle || ev.State != "running" {
		t.Fatalf("backlog = %+v", ev)
	}
	if _, err := e.alice.Exec(ctx, sb.ID, &sandbox.ExecRequest{Command: "echo live"}); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.Kind != activity.KindExec || ev.Command != "echo live" {
		t.Fatalf("live = %+v", ev)
	}
	if ev := next(); ev.Kind != activity.KindExecExit {
		t.Fatalf("live = %+v", ev)
	}
	// Deleting the sandbox ends the stream cleanly, after its last event.
	if err := e.alice.Delete(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.State != "stopped" {
		t.Fatalf("final = %+v", ev)
	}
	if err := <-done; err != nil {
		t.Fatalf("follow ended with %v", err)
	}
}

func TestFollowEventsResumesAfter(t *testing.T) {
	e := setup(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sb, err := e.alice.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := e.alice.Exec(ctx, sb.ID, &sandbox.ExecRequest{Command: "echo x"}); err != nil {
			t.Fatal(err)
		}
	}
	// Seqs are 1 (created) then 2..7; after=5 must yield 6 and 7 only.
	var seqs []uint64
	stop := errors.New("stop")
	err = e.alice.FollowEvents(ctx, sb.ID, 5, func(ev activity.Event) error {
		seqs = append(seqs, ev.Seq)
		if len(seqs) == 2 {
			return stop
		}
		return nil
	}, nil)
	if !errors.Is(err, stop) || len(seqs) != 2 || seqs[0] != 6 || seqs[1] != 7 {
		t.Fatalf("seqs = %v, err = %v", seqs, err)
	}
}

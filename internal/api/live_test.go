package api_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mondeep31/agent-comp/internal/api"
	"github.com/mondeep31/agent-comp/internal/client"
	"github.com/mondeep31/agent-comp/internal/guest/guesttest"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

func TestControlLocksOutAgentInput(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	desk, err := e.alice.Create(ctx, &api.CreateSandboxRequest{Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := e.alice.Control(ctx, desk.ID, "take", "")
	if err != nil || ctl.Holder == "" {
		t.Fatalf("take = %+v, %v", ctl, err)
	}
	var ce *client.Error
	if _, err := e.alice.Control(ctx, desk.ID, "take", ""); !errors.As(err, &ce) || ce.Status != http.StatusConflict {
		t.Fatalf("second take: %v", err)
	}
	if got, _ := e.alice.Get(ctx, desk.ID); !got.HumanControl {
		t.Fatal("human_control not reported")
	}

	// The agent's input is refused; looking still works.
	_, err = e.alice.Computer(ctx, desk.ID, &sandbox.ComputerAction{Action: "left_click", Coordinate: []int{1, 1}})
	if !errors.As(err, &ce) || ce.Status != http.StatusConflict || !strings.Contains(ce.Message, "person is controlling") {
		t.Fatalf("agent click during control: %v", err)
	}
	if _, err := e.alice.Computer(ctx, desk.ID, &sandbox.ComputerAction{Action: "screenshot"}); err != nil {
		t.Fatalf("agent screenshot during control: %v", err)
	}

	if _, err := e.alice.Control(ctx, desk.ID, "heartbeat", "wrong"); !errors.As(err, &ce) || ce.Status != http.StatusConflict {
		t.Fatalf("heartbeat with wrong holder: %v", err)
	}
	if _, err := e.bob.Control(ctx, desk.ID, "take", ""); !errors.As(err, &ce) || ce.Status != http.StatusNotFound {
		t.Fatalf("bob: %v", err)
	}
	if _, err := e.alice.Control(ctx, desk.ID, "heartbeat", ctl.Holder); err != nil {
		t.Fatal(err)
	}
	if _, err := e.alice.Control(ctx, desk.ID, "release", ctl.Holder); err != nil {
		t.Fatal(err)
	}
	if _, err := e.alice.Computer(ctx, desk.ID, &sandbox.ComputerAction{Action: "left_click", Coordinate: []int{1, 1}}); err != nil {
		t.Fatalf("agent click after release: %v", err)
	}
	if _, err := e.alice.Control(ctx, desk.ID, "dance", ""); !errors.As(err, &ce) || ce.Status != http.StatusBadRequest {
		t.Fatalf("bad action: %v", err)
	}

	base, err := e.alice.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.alice.Control(ctx, base.ID, "take", ""); !errors.As(err, &ce) || ce.Status != http.StatusBadRequest {
		t.Fatalf("headless take: %v", err)
	}
}

var (
	hello  = []byte("RFB 003.008\n\x01\x01")
	update = []byte{3, 0, 0, 0, 0, 0, 0, 10, 0, 10}
	keyA   = []byte{4, 1, 0, 0, 0, 0, 0, 'a'}
)

func pointerAt(x, y uint16) []byte {
	b := []byte{5, 1, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:], x)
	binary.BigEndian.PutUint16(b[4:], y)
	return b
}

// liveView connects to the VNC bridge, checks the greeting, sends msgs and
// waits until the fake server has received want bytes in total.
func liveView(t *testing.T, e *env, id, holder string, msgs ...[]byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/sandboxes/" + id + "/vnc/ws"
	if holder != "" {
		u += "?control=" + holder
	}
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer ac_alice"}},
		Subprotocols: []string{"binary"},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	if ws.Subprotocol() != "binary" {
		t.Errorf("subprotocol = %q", ws.Subprotocol())
	}
	_, greeting, err := ws.Read(ctx)
	if err != nil || string(greeting) != guesttest.VNCGreeting {
		t.Fatalf("greeting = %q, %v", greeting, err)
	}
	for _, m := range msgs {
		if err := ws.Write(ctx, websocket.MessageBinary, m); err != nil {
			t.Fatal(err)
		}
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLiveViewIsViewOnlyWithoutControl(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	desk, err := e.alice.Create(ctx, &api.CreateSandboxRequest{Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	agent := e.src.VMs()[0].Agent

	// A watcher's keys and clicks never reach the guest.
	liveView(t, e, desk.ID, "", hello, update, keyA, pointerAt(5, 5), update)
	want := bytes.Join([][]byte{hello, update, update}, nil)
	waitFor(t, func() bool { return len(agent.VNCInput()) >= len(want) })
	time.Sleep(50 * time.Millisecond)
	if got := agent.VNCInput(); !bytes.Equal(got, want) {
		t.Fatalf("guest got %q, want %q", got, want)
	}

	// With control, input passes.
	ctl, err := e.alice.Control(ctx, desk.ID, "take", "")
	if err != nil {
		t.Fatal(err)
	}
	liveView(t, e, desk.ID, ctl.Holder, hello, keyA, pointerAt(7, 8))
	want = append(want, bytes.Join([][]byte{hello, keyA, pointerAt(7, 8)}, nil)...)
	waitFor(t, func() bool { return len(agent.VNCInput()) >= len(want) })
	if got := agent.VNCInput(); !bytes.Equal(got, want) {
		t.Fatalf("guest got %q, want %q", got, want)
	}
}

func TestLiveViewErrors(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	desk, err := e.alice.Create(ctx, &api.CreateSandboxRequest{Image: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	base, err := e.alice.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.alice.Pause(ctx, desk.ID); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, token, id, query string
		want                   int
	}{
		{name: "paused, view only", token: "ac_alice", id: desk.ID, want: http.StatusConflict},
		{name: "stale holder", token: "ac_alice", id: desk.ID, query: "?control=nope", want: http.StatusConflict},
		{name: "headless", token: "ac_alice", id: base.ID, want: http.StatusBadRequest},
		{name: "other owner", token: "ac_bob", id: desk.ID, want: http.StatusNotFound},
		{name: "no key", id: desk.ID, want: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/sandboxes/" + tt.id + "/vnc/ws" + tt.query
			h := http.Header{}
			if tt.token != "" {
				h.Set("Authorization", "Bearer "+tt.token)
			}
			_, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if err == nil || resp == nil || resp.StatusCode != tt.want {
				status := 0
				if resp != nil {
					status = resp.StatusCode
				}
				t.Fatalf("status = %d (%v), want %d", status, err, tt.want)
			}
		})
	}
	// The watcher did not wake the paused sandbox.
	if got, _ := e.alice.Get(ctx, desk.ID); got.State != sandbox.StatePaused {
		t.Fatalf("state = %s", got.State)
	}
}

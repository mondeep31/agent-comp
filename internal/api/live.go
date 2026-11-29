package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/coder/websocket"

	"github.com/mondeep31/agent-comp/internal/rfb"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

// ControlRequest is the body of POST /v1/sandboxes/{id}/control.
type ControlRequest struct {
	// Action is take, heartbeat or release.
	Action string `json:"action"`
	// Holder is the value take returned; required for heartbeat and release.
	Holder string `json:"holder,omitempty"`
}

// control takes, renews or releases a person's control of the screen.
func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	var req ControlRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	owner, id := Owner(r.Context()), r.PathValue("id")
	switch req.Action {
	case "take":
		c, err := s.m.TakeControl(r.Context(), owner, id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, c)
	case "heartbeat":
		c, err := s.m.Heartbeat(owner, id, req.Holder)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, c)
	case "release":
		if err := s.m.ReleaseControl(r.Context(), owner, id, req.Holder); err != nil {
			s.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		s.fail(w, r, fmt.Errorf("%w: action must be take, heartbeat or release", sandbox.ErrInvalid))
	}
}

// vncWS bridges a WebSocket (binary frames, as noVNC speaks) to the guest's
// VNC server. Viewer input passes only while ?control=HOLDER holds control.
func (s *Server) vncWS(w http.ResponseWriter, r *http.Request) {
	owner, id := Owner(r.Context()), r.PathValue("id")
	holder := r.URL.Query().Get("control")
	tunnel, done, control, err := s.m.VNC(r.Context(), owner, id, holder)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer done()
	defer func() { _ = tunnel.Close() }()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(rfb.MaxCutText + 64<<10)
	if s.opts.Metrics != nil {
		defer s.opts.Metrics.LiveView(control)()
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	viewer := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	go keepalive(ctx, ws)

	allow := func() bool { return control && s.m.HoldsControl(owner, id, holder) }
	errc := make(chan error, 2)
	go func() {
		_, err := io.Copy(viewer, tunnel)
		errc <- err
	}()
	var st rfb.Stats
	go func() { errc <- rfb.Filter(tunnel, viewer, allow, &st) }()
	err = <-errc
	cancel()
	_ = tunnel.Close()
	if errors.Is(err, rfb.ErrProtocol) {
		s.log.Warn("live view closed: unsupported client message", "sandbox", id, "owner", owner, "err", err)
		ws.Close(websocket.StatusPolicyViolation, "unsupported RFB message")
		return
	}
	ws.Close(websocket.StatusNormalClosure, "")
}

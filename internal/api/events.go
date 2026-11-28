package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/sandbox"
)

func parseAfter(r *http.Request) (after uint64, limit int, err error) {
	q := r.URL.Query()
	if v := q.Get("after"); v != "" {
		if after, err = strconv.ParseUint(v, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("%w: after must be a sequence number", sandbox.ErrInvalid)
		}
	}
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return 0, 0, fmt.Errorf("%w: limit must be a positive number", sandbox.ErrInvalid)
		}
	}
	return after, limit, nil
}

// events serves a page of the sandbox's activity log.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	after, limit, err := parseAfter(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	evs, next, truncated, err := s.m.Events(Owner(r.Context()), r.PathValue("id"), after, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if evs == nil {
		evs = []activity.Event{}
	}
	writeJSON(w, http.StatusOK, EventList{Events: evs, Next: next, Truncated: truncated})
}

// eventsWS streams the activity log: the backlog after `after`, then live
// events, until the client goes away or the sandbox stops.
func (s *Server) eventsWS(w http.ResponseWriter, r *http.Request) {
	after, _, err := parseAfter(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	log, err := s.m.Activity(Owner(r.Context()), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	// The client only listens; CloseRead handles its pings and close frame.
	ctx := conn.CloseRead(r.Context())
	go keepalive(ctx, conn)

	last := after
	send := func(e activity.Event) error {
		if e.Seq <= last {
			return nil
		}
		last = e.Seq
		return wsjson.Write(ctx, conn, WSActivity{Type: WSEvent, Event: &e})
	}
	catchUp := func(first bool) error {
		for {
			evs, _, truncated := log.Since(last, sandbox.MaxEventsPage)
			if first && truncated {
				if err := wsjson.Write(ctx, conn, WSActivity{Type: WSTruncated}); err != nil {
					return err
				}
			}
			first = false
			if len(evs) == 0 {
				return nil
			}
			for _, e := range evs {
				if err := send(e); err != nil {
					return err
				}
			}
		}
	}

	first := true
	for {
		// Subscribe before catching up, so nothing falls between the two.
		ch, cancel := log.Subscribe()
		if err := catchUp(first); err != nil {
			cancel()
			return
		}
		first = false
	live:
		for {
			select {
			case <-ctx.Done():
				cancel()
				return
			case e, ok := <-ch:
				if !ok {
					break live
				}
				if err := send(e); err != nil {
					cancel()
					return
				}
			}
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if log.Closed() {
			// The sandbox stopped: deliver its last events and say so.
			if catchUp(false) != nil {
				return
			}
			_ = wsjson.Write(ctx, conn, WSActivity{Type: WSEnd})
			conn.Close(websocket.StatusNormalClosure, "sandbox stopped")
			return
		}
		// Dropped for falling behind: loop to catch up and resubscribe.
	}
}

func keepalive(ctx context.Context, conn *websocket.Conn) {
	t := time.NewTicker(wsKeepalive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, wsKeepalive)
			_ = conn.Ping(pctx)
			cancel()
		}
	}
}

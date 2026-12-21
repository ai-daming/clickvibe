package server

// The single-issue SSE progress stream for the console: authenticated like
// every other console route, scoped to exactly one (project, issue), and
// read-only. The hub is a per-subscriber capacity-1 wake channel: a
// notification coalesces into at most one pending wake and never blocks —
// a slow or stuck stream reader can never delay a Log, a tick or a
// shutdown. Frames carry no facts, only the instruction to re-poll the
// views the console already reads; the immediate first update bridges the
// window between a console's last poll and its subscription.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"
)

const (
	// ssePingEvery keeps an idle stream alive through proxies and lets a
	// console notice a silent connection.
	ssePingEvery = 15 * time.Second
	// sseWriteTimeout bounds one frame's write: a client that stops
	// reading is torn down instead of pinning the stream — and with it a
	// shutdown's drain — for longer than this.
	sseWriteTimeout = 10 * time.Second
)

type eventStream struct {
	key  [2]string
	wake chan struct{}
}

// subscribe registers one stream for the issue. Callers must unsubscribe.
func (s *Server) subscribe(project, issue string) *eventStream {
	sub := &eventStream{key: [2]string{project, issue}, wake: make(chan struct{}, 1)}
	s.subsMu.Lock()
	s.subs[sub.key] = append(s.subs[sub.key], sub)
	s.subsMu.Unlock()
	return sub
}

// unsubscribe removes one stream; the channel is never reused afterwards.
func (s *Server) unsubscribe(sub *eventStream) {
	s.subsMu.Lock()
	list := s.subs[sub.key]
	list = slices.DeleteFunc(list, func(x *eventStream) bool { return x == sub })
	if len(list) == 0 {
		delete(s.subs, sub.key)
	} else {
		s.subs[sub.key] = list
	}
	s.subsMu.Unlock()
}

// notifyEvents wakes every subscriber of the issue without ever blocking:
// a subscriber that has not consumed its pending wake misses nothing — the
// wake already means "re-poll".
func (s *Server) notifyEvents(project, issue string) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for _, sub := range s.subs[[2]string{project, issue}] {
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

// serveEvents answers GET /api/events/stream?project=&issue=. The scope
// rules are the collaboration view's: both parameters are mandatory and
// the project must exist — the endpoint never streams a whole project.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, issue := q.Get("project"), q.Get("issue")
	if _, ok := s.projects[project]; !ok || issue == "" {
		http.NotFound(w, r)
		return
	}
	sub := s.subscribe(project, issue)
	defer s.unsubscribe(sub)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	write := func(frame string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		// Interrupt a blocked socket on drain. Join the callback before
		// returning the writer to net/http.
		interrupted := make(chan struct{})
		stop := context.AfterFunc(r.Context(), func() {
			_ = rc.SetWriteDeadline(time.Now())
			close(interrupted)
		})
		_, err := fmt.Fprintf(w, "data: %s\n\n", frame)
		if err == nil {
			err = rc.Flush()
		}
		if !stop() {
			<-interrupted
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return err == nil && r.Context().Err() == nil
	}
	if !write(`{"type":"update"}`) {
		return
	}
	tick := time.NewTicker(ssePingEvery)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.wake:
			if !write(`{"type":"update"}`) {
				return
			}
		case <-tick.C:
			if !write(`{"type":"ping"}`) {
				return
			}
		}
	}
}

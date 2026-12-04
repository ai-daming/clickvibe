package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
)

type controlHTTP struct {
	*http.Server
	mu       sync.Mutex
	stopping bool
	idle     map[net.Conn]struct{}
}

func (s *controlHTTP) trackConnection(conn net.Conn, state http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch state {
	case http.StateNew, http.StateIdle:
		if s.stopping {
			_ = conn.Close()
			return
		}
		s.idle[conn] = struct{}{}
	default:
		delete(s.idle, conn)
	}
}

func (s *controlHTTP) drain(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	for conn := range s.idle {
		_ = conn.Close()
	}
	clear(s.idle)
	s.mu.Unlock()
	// net/http normally allows a peer holding a connection in StateNew
	// five seconds to send headers. Those peers have no admitted request
	// to drain and must not delay a hot handoff.
	if err := s.Shutdown(ctx); err != nil {
		return errors.Join(err, s.Close())
	}
	return nil
}

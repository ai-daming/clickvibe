package server

import "context"

// WaitBackground blocks until every already-scheduled background task that
// can still write through the Server has finished: queued channel
// notification callbacks, serialized progress sends, committed-decision
// wakes, and asynchronous finish-notice / terminal-receipt settlement.
// Callers stop producing new work before waiting (normal test teardown);
// the wait uses the Server's wake channel rather than polling or sleeping.
func (s *Server) WaitBackground(ctx context.Context) error {
	for {
		ch := s.backgroundWaitChan()
		if s.backgroundIdle() {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Server) backgroundWaitChan() <-chan struct{} {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	if s.idleCh == nil {
		s.idleCh = make(chan struct{})
	}
	return s.idleCh
}

// notifyBackgroundChanged wakes WaitBackground after any pending counter or
// map changes; callers may hold notifyMu or finishMu because this takes only
// idleMu, and WaitBackground never holds idleMu while inspecting those locks.
func (s *Server) notifyBackgroundChanged() {
	s.idleMu.Lock()
	if s.idleCh != nil {
		close(s.idleCh)
		s.idleCh = nil
	}
	s.idleMu.Unlock()
}

func (s *Server) backgroundIdle() bool {
	s.notifyMu.Lock()
	idleNotify := len(s.pendingProgress) == 0 && s.notifyPending == 0 && s.decisionPending == 0
	s.notifyMu.Unlock()
	if !idleNotify {
		return false
	}
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	return len(s.finishPending) == 0 && len(s.receiptPending) == 0
}

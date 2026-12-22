package team

import (
	"fmt"
	"strconv"
)

// Pi steering entry (#737). The extension claims the member's pending
// inbox input at a native turn boundary and confirms it only when the
// message actually entered the model context. The claim window itself is
// the #735 mailbox; an unconfirmed batch is always handed back by the
// round's own close (releaseInput, sealInput or finishInput). The launch's
// own input record stays untouched: confirmed steering evidence is kept as
// an independent spool fragment, bodies/pi-input-<id>.txt, next to the
// original bodies/input.txt.

// steerTake claims pending input for the extension. It runs on the
// endpoint's request goroutine, so the session mutex guards the closed
// flag and the session context before the mailbox claim (#735) moves the
// batch. An empty id means nothing to steer. Only one batch may be
// outstanding: the extension continues the turn with it before claiming
// again.
func (s *toolSession) steerTake() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return "", ""
	}
	id, body := s.takeNativeInput()
	if id == 0 {
		return "", ""
	}
	return strconv.FormatUint(id, 10), body
}

// steerConfirm records the claimed batch as actually entered into the
// model context: the batch is confirmed in the mailbox (#735) and its
// rendered body is spooled as an independent fragment of the current
// launch. Unknown, late, replayed or post-run ids are no-ops; a batch
// claimed but never confirmed is returned by the round's close, never
// counted as covered.
func (s *toolSession) steerConfirm(id string) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return
	}
	seen := s.confirmInput(n)
	if len(seen) == 0 {
		return
	}
	body := renderInbox(seen)
	if s.launch == nil || s.launch.capture == nil || s.launch.capture.fragments == nil {
		return
	}
	if err := s.launch.capture.fragments.SpoolFragment(s.launch.ident, fmt.Sprintf("bodies/pi-input-%d.txt", n), []byte(body)); err != nil {
		s.team.logBestEffort(s.ctx, s.me.id, s.me.role, "note", "", "Pi steering: input capture failed")
	}
}

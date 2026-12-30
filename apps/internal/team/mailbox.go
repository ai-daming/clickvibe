package team

import (
	"slices"
	"strings"
	"time"
)

// One member's ordered claim window over the team inbox (#735).
//
// The team inbox under t.mu stays the single storage of undelivered
// messages: the mailbox itself keeps no locks and no copies of storage.
// A live session holds at most one unconfirmed batch — pending — claimed
// atomically out of the inbox (cv_inbox, an appendable cv_exec result, or
// a native adapter), numbered by mb.seq. Confirming moves the batch to
// mb.read, the record of what the model actually saw this round. A failed
// or uncovered round hands everything back, in order, to the front of the
// inbox. Every state change checks, under t.mu, that this session is still
// the member's live one (m.mbActive == s.mb) and that the member was not
// stopped: a late receipt from a replaced or withdrawn session never moves
// delivery progress. Session-local facts (s.closed, s.next) are never read
// under t.mu.

type sessionMailbox struct {
	seq     uint64        // 1-based batch sequence; 0 = nothing claimed yet
	pending []msg         // the single unconfirmed batch, in delivery order
	read    []msg         // batches the model confirmed it saw, in order
	sealed  bool          // no further takes or confirms: round is closing
	ready   chan struct{} // buffered signal for native adapters waiting on input
}

func newSessionMailbox() *sessionMailbox {
	return &sessionMailbox{ready: make(chan struct{}, 1)}
}

// ping signals a waiting adapter that inbox content may be available.
func (mb *sessionMailbox) ping() {
	select {
	case mb.ready <- struct{}{}:
	default:
	}
}

// renderInbox is the shared body format for claimed message batches. A
// group post carries a visible group marker and its explicit @s.
func renderInbox(msgs []msg) string {
	lines := make([]string, 0, len(msgs))
	for _, v := range msgs {
		lines = append(lines, v.From+groupLabel(v)+" — "+v.Text)
	}
	return strings.Join(lines, "\n")
}

// groupLabel marks a group post in inbox and prompt rendering; private
// messages get no marker.
func groupLabel(v msg) string {
	if !v.Group {
		return ""
	}
	s := " [group all"
	if len(v.Mentions) > 0 {
		s += " @" + strings.Join(v.Mentions, " @")
	}
	return s + "]"
}

// takeInput atomically claims the member's currently pending inbox as this
// session's next batch and returns (id, body). Id 0 with an empty body
// means nothing to take: another unconfirmed batch is outstanding, the
// round recorded its handoff, the session was replaced, the member is
// stopped, the history rotated, the session context ended, or the inbox is
// empty. The team inbox stays authoritative — a claim that is never
// confirmed is released back, so delivery progress is never lost with a
// failed attempt. renderInbox runs outside t.mu.
func (s *toolSession) takeInput() (uint64, string) {
	return s.claimInput(false)
}

// takeNativeInput is the native adapter claim path: unlike a plain
// cv_inbox take, a batch of pure system notifications (no direct input
// from a person or another member) is never claimed, so a run does not
// wake itself up over its own bookkeeping (#737).
func (s *toolSession) takeNativeInput() (uint64, string) {
	return s.claimInput(true)
}

// hasDirectInput reports whether at least one message in delivery order is
// direct input for member id (not a system notification, and a group post
// only when it explicitly at-marks id).
func hasDirectInput(msgs []msg, id string) bool {
	for _, v := range msgs {
		if v.From == "system" {
			continue
		}
		if v.Group && !slices.Contains(v.Mentions, id) {
			continue
		}
		return true
	}
	return false
}

func (s *toolSession) claimInput(native bool) (uint64, string) {
	if s.mb == nil || s.reviewReply || s.idleBoard {
		return 0, ""
	}
	t, m := s.team, s.me
	t.mu.Lock()
	mb := m.mbActive
	if mb != s.mb || m.stopped || mb.sealed || m.histGen != s.gen || s.ctx.Err() != nil || len(mb.pending) != 0 || len(t.inbox[m.id]) == 0 {
		t.mu.Unlock()
		return 0, ""
	}
	// Discussion turns can read only the prefix before a formal follow-up.
	// Test that prefix, not any held messages, before waking a native CLI.
	fresh := t.drainLocked(m.id)
	if len(fresh) == 0 || native && !hasDirectInput(fresh, m.id) {
		if len(fresh) > 0 {
			t.inbox[m.id] = append(fresh, t.inbox[m.id]...)
		}
		t.mu.Unlock()
		return 0, ""
	}
	mb.seq++
	mb.pending = fresh
	id := mb.seq
	t.mu.Unlock()
	return id, renderInbox(fresh)
}

// confirmInput marks the claimed batch as seen by the actual model. Only
// the session that holds the batch can confirm it: a late or foreign
// receipt is a no-op returning nil. The messages stay in mb.read until
// the round's decision covers them; a failed round hands them back
// (#735). The
// confirmed batch is returned so the caller can attribute the real model
// input (Pi steering keeps its own spool evidence, #737).
func (s *toolSession) confirmInput(id uint64) []msg {
	t, m := s.team, s.me
	t.mu.Lock()
	mb := m.mbActive
	if id == 0 || mb != s.mb || m.stopped || mb.sealed || m.histGen != s.gen || s.ctx.Err() != nil || id != mb.seq || len(mb.pending) == 0 {
		t.mu.Unlock()
		return nil
	}
	seen := mb.pending
	mb.read = append(mb.read, seen...)
	mb.pending = nil
	if hasDirectInput(t.inbox[m.id], m.id) {
		mb.ping()
	}
	t.mu.Unlock()
	for _, v := range seen {
		// A group post records its single delivery event at send and carries
		// no per-recipient received record; private chat keeps its receipt log.
		if v.From != "system" && !v.Group {
			_ = t.logf(s.ctx, m.id, m.role, "received", v.From, v.Text)
		}
	}
	s.emitReceivedEvidence(seen)
	return seen
}

// emitReceivedEvidence closes one received message evidence record per
// private message that actually entered the model's context: each gets its
// own sequence, duplicate texts stay individually pairable with their send,
// and only a confirmed claim reaches here. A group post already owns its one
// team-wide delivery record at send, so recipient confirmation adds none.
// System notes are synthetic prompt guidance, not a received peer message:
// like the received event above, they emit no receipt evidence whose
// background archive originals could overtake the member's own work events.
func (s *toolSession) emitReceivedEvidence(msgs []msg) {
	t, m := s.team, s.me
	if t == nil || m == nil {
		return
	}
	for _, v := range msgs {
		if v.Group || v.From == "system" {
			continue
		}
		text, _ := t.evidenceBody(v.Text)
		now := time.Now()
		t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceMessage, m),
			Outcome: "received", StartedAt: now, EndedAt: now,
			Bodies: map[string]string{"bodies/from.txt": v.From, "bodies/message.txt": text}})
	}
}

// releaseInput returns the session's single unconfirmed batch to the front
// of the member's inbox, in delivery order, and seals the round so the
// same batch can never be claimed again by this session. Only a matching
// id from the still-live session releases anything; a confirmed batch is a
// no-op here and is returned by finishInput on a failed round.
func (s *toolSession) releaseInput(id uint64) {
	t, m := s.team, s.me
	t.mu.Lock()
	mb := m.mbActive
	if id == 0 || mb != s.mb || m.stopped || id != mb.seq || len(mb.pending) == 0 {
		t.mu.Unlock()
		return
	}
	t.inbox[m.id] = append(mb.pending, t.inbox[m.id]...)
	mb.pending = nil
	mb.sealed = true
	t.mu.Unlock()
}

// sealInput closes the round for further takes: the handoff is being
// recorded. An unconfirmed batch was never presented as covered, so it
// goes back to the inbox front — a recorded decision never claims messages
// the model did not see.
func (s *toolSession) sealInput() {
	t, m := s.team, s.me
	t.mu.Lock()
	mb := m.mbActive
	if mb != s.mb || m.stopped {
		t.mu.Unlock()
		return
	}
	if len(mb.pending) != 0 {
		t.inbox[m.id] = append(mb.pending, t.inbox[m.id]...)
		mb.pending = nil
	}
	mb.sealed = true
	t.mu.Unlock()
}

// finishInput closes the session's mailbox once its CLI run ended. Only
// the member's live session processes it; a replaced or withdrawn session
// neither returns messages nor clears the live pointer. On failure the
// confirmed read batches — requirements the model saw but the round's
// decision never covered — go back to the inbox front, in claim order,
// so the next attempt rebuilds its actual input from them.
func (s *toolSession) finishInput(failed bool) []msg {
	t, m := s.team, s.me
	t.mu.Lock()
	mb := m.mbActive
	if mb != s.mb || m.stopped {
		t.mu.Unlock()
		return nil
	}
	mb.sealed = true
	var back []msg
	if failed {
		back = append(back, mb.read...)
	}
	back = append(back, mb.pending...)
	read := mb.read
	mb.read, mb.pending = nil, nil
	if len(back) != 0 {
		t.inbox[m.id] = append(back, t.inbox[m.id]...)
	}
	m.mbActive = nil
	t.mu.Unlock()
	return read
}

// claimNow is the short take-and-confirm step for cv_inbox and cv_exec:
// the returned body travels straight back to the model as the tool result,
// so the batch is confirmed as seen on the spot. An empty string means
// nothing was pending.
func (s *toolSession) claimNow() string {
	id, body := s.takeInput()
	if id != 0 {
		s.confirmInput(id)
	}
	return body
}

// inputReady exposes the buffered input signal for native CLI adapters that
// wait for member input instead of polling cv_inbox.
func (s *toolSession) inputReady() <-chan struct{} {
	if s.mb == nil || s.reviewReply || s.idleBoard {
		return nil
	}
	return s.mb.ready
}

package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Group talk bounds: the shared team-wide history stays bounded by entry
// count and rendered size; the oldest posts drop first. A single oversized
// newest post is truncated rather than dropping the history entirely.
const (
	groupLogMaxEntries = 20
	groupLogMaxBytes   = 8192
)

// groupLogEntryLen is the prompt cost of one group history entry, including
// its sender and group/@ label. Caller holds t.mu or works on a snapshot.
func groupLogEntryLen(v msg) int {
	return len(v.From) + len(groupLabel(v)) + len(v.Text) + 8
}

func groupLogSize(hist []msg) int {
	n := 0
	for _, v := range hist {
		n += groupLogEntryLen(v)
	}
	return n
}

// appendGroupLogLocked records one immutable group post in the bounded
// shared history. Caller holds t.mu.
func (t *team) appendGroupLogLocked(g msg) {
	g.Mentions = append([]string(nil), g.Mentions...)
	t.groupLog = append(t.groupLog, g)
	for len(t.groupLog) > 1 && (len(t.groupLog) > groupLogMaxEntries || groupLogSize(t.groupLog) > groupLogMaxBytes) {
		t.groupLog = t.groupLog[1:]
	}
	if len(t.groupLog) == 1 && groupLogSize(t.groupLog) > groupLogMaxBytes {
		g = t.groupLog[0]
		overhead := groupLogEntryLen(msg{Group: true, From: g.From, Mentions: g.Mentions})
		budget := groupLogMaxBytes - overhead
		if budget < 0 {
			budget = 0
		}
		g.Text = boundIdleBytes(g.Text, budget)
		t.groupLog[0] = g
		if groupLogSize(t.groupLog) > groupLogMaxBytes {
			t.groupLog = nil
		}
	}
	if len(t.groupLog) > groupLogMaxEntries {
		t.groupLog = t.groupLog[len(t.groupLog)-groupLogMaxEntries:]
	}
}

// initGroupHistoryForNewcomerLocked snapshots the bounded group talk a
// genuinely new Worker/Reviewer has not seen in its inbox. The reserved
// default reviewer name exists before its first invitation, and a queued
// member may already have post-join entries in its inbox; comparing the
// post order keeps a single group post from appearing in both the history
// section and the inbox of the same first prompt. Caller holds t.mu.
func (t *team) initGroupHistoryForNewcomerLocked(m *member) {
	if m == nil || (m.role != "worker" && m.role != "reviewer") {
		return
	}
	if len(t.groupLog) == 0 {
		return
	}
	seen := map[uint64]bool{}
	for _, v := range t.inbox[m.id] {
		if v.Group && v.groupSeq != 0 {
			seen[v.groupSeq] = true
		}
	}
	hist := make([]msg, 0, len(t.groupLog))
	for _, v := range t.groupLog {
		if v.groupSeq != 0 && seen[v.groupSeq] {
			continue
		}
		cp := v
		cp.Mentions = append([]string(nil), v.Mentions...)
		hist = append(hist, cp)
	}
	if len(hist) > 0 {
		m.groupHistory = hist
	}
}

// deliverGroup posts one team-wide message: every non-stopped member except
// the sender sees it in its inbox, exactly one "message" event with To
// "all" (and Mentions when at-marked) is recorded, and only explicitly
// mentioned members are woken for a discussion-only reply — a Lead in
// cv_wait only through "@lead", an idle Lead only through the existing wake
// decision gate. Validation is atomic under the team mutex: duplicates are
// folded in order; "all", the sender itself, an unknown or stopped id, or a
// reserved-but-absent id refuses the whole call before anything is queued,
// logged or evidenced. A plain group post never pings a live session,
// interrupts a busy member or starts an idle discussion.
func (t *team) deliverGroup(ctx context.Context, from, text string, mentions []string) error {
	return t.postGroup(ctx, from, text, mentions, true)
}

// postGroup is deliverGroup with wake control. A reply round passes wake
// false: like its private cv_talk path it only enqueues the post and its
// single delivery record, so a discussion answer that is @-mentioned cannot
// synchronously start another answer turn and nest or ping-pong deeply.
func (t *team) postGroup(ctx context.Context, from, text string, mentions []string, wake bool) error {
	if text == "" {
		return nil
	}
	// Fold duplicate mentions before validation so one member is pinged and
	// woken once, in the order given.
	var unique []string
	seen := map[string]bool{}
	for _, id := range mentions {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	mentions = unique
	t.mu.Lock()
	for _, id := range mentions {
		if id == "all" {
			t.mu.Unlock()
			return fmt.Errorf("mentions must name individual members; @all is not supported")
		}
		if id == from {
			t.mu.Unlock()
			return fmt.Errorf("mentions must not include the sender (%s)", id)
		}
		if m := t.members[id]; m != nil {
			if m.stopped {
				t.mu.Unlock()
				return stoppedMemberMsg(id)
			}
		} else if id != "lead" && id != "review" {
			t.mu.Unlock()
			return fmt.Errorf("unknown teammate in mentions: %q", id)
		}
	}
	recipients := map[string]bool{}
	add := func(id string) {
		if m := t.members[id]; id != from && (m == nil || !m.stopped) {
			recipients[id] = true
		}
	}
	add("lead")
	add("review")
	for id := range t.members {
		add(id)
	}
	for _, id := range t.revOrder {
		add(id)
	}
	delete(recipients, "")
	t.groupSeq++
	g := msg{From: from, Text: text, Group: true, Mentions: mentions, groupSeq: t.groupSeq}
	t.appendGroupLogLocked(g)
	for id := range recipients {
		t.inbox[id] = append(t.inbox[id], g)
	}
	// Only an explicit @ interrupts an idle board visit and pings a live
	// native session; a plain group post stays visible without interrupting
	// anyone.
	for _, id := range mentions {
		if !recipients[id] {
			continue // stopped after validation under the same lock: not deliverable
		}
		t.interruptBoardLocked(id)
		if mm := t.members[id]; mm != nil && mm.mbActive != nil {
			mm.mbActive.ping()
		}
	}
	t.mu.Unlock()
	// One event for the whole post, after it actually queued; a refused
	// send must not read back as a delivered message.
	_ = t.logEvent(ctx, protocol.Event{Agent: from, Role: t.roleOf(from), Kind: "message", To: "all", Text: text, Mentions: mentions})
	for _, id := range mentions {
		if !recipients[id] {
			continue
		}
		if id == "lead" {
			// A Lead waiting in cv_wait wakes through the shared wake
			// channel and reads the post on its next formal turn.
			select {
			case t.wake <- struct{}{}:
			default:
			}
		}
		if !wake {
			continue
		}
		// A Lead outside cv_wait keeps the existing decision gate: only a
		// reviewer's message can start its idle discussion reply; a worker's
		// @lead still waits for the Lead's next formal turn.
		t.wakeFor(ctx, from, id, false)
	}
	return nil
}

// leadInboxPending reports whether the Lead inbox holds anything a cv_wait
// must yield to. Private messages and system notes count; a group post
// without @lead stays visible without ending the wait or resetting the
// idle counter. Caller holds no lock; the slice is read under the caller's.
func leadInboxPending(msgs []msg) bool {
	for _, v := range msgs {
		if v.Group && !slices.Contains(v.Mentions, "lead") {
			continue
		}
		return true
	}
	return false
}

// parseTalkMentions validates the optional cv_talk mentions field against
// its schema (an array of member-ID strings). It reports whether the field
// was present at all: a private message carrying the field — even [] or
// null — is refused by the caller, while a group post accepts an omitted
// field or an explicit empty array. Explicit null, non-array values and
// null or non-string elements are refused here.
func parseTalkMentions(fields map[string]json.RawMessage) (bool, []string, error) {
	raw, ok := fields["mentions"]
	if !ok {
		return false, nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return true, nil, fmt.Errorf("mentions must be an array of member ID strings")
	}
	var rawEls []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawEls); err != nil {
		return true, nil, fmt.Errorf("mentions must be an array of member ID strings")
	}
	mentions := make([]string, 0, len(rawEls))
	for i, el := range rawEls {
		el = bytes.TrimSpace(el)
		if len(el) == 0 || el[0] != '"' {
			return true, nil, fmt.Errorf("mentions[%d] must be a string member ID", i)
		}
		var id string
		if err := json.Unmarshal(el, &id); err != nil {
			return true, nil, fmt.Errorf("mentions[%d] must be a string member ID", i)
		}
		mentions = append(mentions, id)
	}
	return true, mentions, nil
}

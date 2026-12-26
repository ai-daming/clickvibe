package server

// The team chat projection (#948): the issue's group statements (To "all"),
// group @mentions and true private messages, read from the same archived
// team events the collaboration report already holds, into one bounded,
// time-ordered list for the console's live view. The projection invents
// nothing: "all" is a broadcast target, never a member instance or a
// private counterparty, and the existing member/link derivation keeps
// treating it that way. Every displayed body passes through the same
// display redaction as every other collaboration text; private
// configuration and raw credentials never leave the Server.

import (
	"sort"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxTeamChatMessages bounds the returned window: the most recent 200
// messages, oldest first, so a large issue never balloons the response or
// the page render. total counts every filtered Team message, so a truncated
// window is always visible as such.
const maxTeamChatMessages = 200

// collabTeamChat is the bounded chat stream: the most recent messages in
// chronological order, the total number of filtered Team messages and
// whether the window was cut. Messages is always a non-nil array.
type collabTeamChat struct {
	Messages  []collabTeamChatMessage `json:"messages"`
	Total     int                     `json:"total"`
	Truncated bool                    `json:"truncated"`
}

// collabTeamChatMessage is one archived message's display fact. Session is the
// recorded run marker and may be empty (a legacy record whose run cannot
// be told apart); Mentions is absent when the record predates the field or
// names nobody; Time is the recorded instant as recorded, empty when the
// clock is unreadable.
type collabTeamChatMessage struct {
	ID       string   `json:"id"`
	Time     string   `json:"time"`
	Session  string   `json:"session"`
	From     string   `json:"from"`
	Role     string   `json:"role,omitempty"`
	To       string   `json:"to"`
	Mentions []string `json:"mentions,omitempty"`
	Text     string   `json:"text"`
}

// collabTeamChatMessage reports whether one archived event is a displayable Team
// message: authored by a member, addressed to a real party — a private
// counterparty or the "all" broadcast — and never to the reserved
// team/system targets or nobody.
func teamChatMessageEvent(e p.Event) bool {
	if e.Kind != "message" || !memberActionInitiator(e) {
		return false
	}
	switch e.To {
	case "", "team", "system":
		return false
	}
	return true
}

// teamChatCandidate is one displayable event's lightweight index into the
// archived trail: its position, the pre-parsed instant and whether the
// clock was readable. Bodies are redacted only after the sort has cut the
// window, so a large trail never pays the display cost for dropped rows.
type teamChatCandidate struct {
	at    time.Time
	index int
	timed bool
	dup   bool // an earlier slot a later duplicate copy replaces
}

// projectTeamChat projects the issue's archived messages into the bounded
// chat stream. One linear pass collects a lightweight index (position and
// pre-parsed time); a duplicate archived copy of one event (same session
// and ID) keeps the later copy, mirroring the per-member activity
// projection. The index is then stably sorted oldest to newest — equal
// clocks keep their recorded order — and only the resulting most recent
// maxTeamChatMessages entries are materialized and redacted.
func projectTeamChat(es []p.Event, secrets ...string) *collabTeamChat {
	// One forward pass: a duplicate archived copy (same session and ID)
	// keeps the later copy at the later copy's own recorded position, and
	// the superseded earlier slot is dropped, mirroring the per-member
	// activity projection.
	seen := map[[2]string]int{}
	var collected []teamChatCandidate
	for i, e := range es {
		if !teamChatMessageEvent(e) {
			continue
		}
		if e.ID != "" {
			key := [2]string{e.Session, e.ID}
			if prev, ok := seen[key]; ok {
				collected[prev].dup = true
			}
		}
		at, timed := memberEventTime(e)
		collected = append(collected, teamChatCandidate{at: at, index: i, timed: timed})
		if e.ID != "" {
			seen[[2]string{e.Session, e.ID}] = len(collected) - 1
		}
	}
	sort.SliceStable(collected, func(i, j int) bool {
		return collected[i].at.Before(collected[j].at)
	})
	total := 0
	for _, c := range collected {
		if !c.dup {
			total++
		}
	}
	truncated := total > maxTeamChatMessages
	// Cut the window on the sorted index, then materialize and redact only
	// the surviving entries; duplicates and dropped rows never reach the
	// display path.
	kept := make([]teamChatCandidate, 0, min(total, maxTeamChatMessages))
	for _, c := range collected {
		if !c.dup {
			kept = append(kept, c)
		}
	}
	if truncated {
		kept = kept[len(kept)-maxTeamChatMessages:]
	}
	messages := make([]collabTeamChatMessage, 0, len(kept))
	for _, c := range kept {
		e := es[c.index]
		messages = append(messages, collabTeamChatMessage{
			ID: e.ID, Time: e.Time, Session: e.Session,
			From: e.Agent, Role: e.Role, To: e.To,
			Mentions: e.Mentions, Text: collaborationSummary(e.Text, secrets),
		})
	}
	return &collabTeamChat{Messages: messages, Total: total, Truncated: truncated}
}

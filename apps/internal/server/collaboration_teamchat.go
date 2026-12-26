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
	"strings"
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

// projectTeamChat projects the issue's archived messages into the bounded
// chat stream. Duplicate archived copies of one event (same session and ID)
// count once; the stream is ordered oldest to newest and cut to the most
// recent maxTeamChatMessages entries.
func projectTeamChat(es []p.Event, secrets ...string) *collabTeamChat {
	// Walk backwards so an identical archive residue keeps the later copy,
	// mirroring the per-member activity projection, and prepend so the
	// collected slice stays in recorded order before the time sort.
	var collected []collabTeamChatMessage
	seen := map[[2]string]bool{}
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		if !teamChatMessageEvent(e) {
			continue
		}
		if e.ID != "" {
			key := [2]string{e.Session, e.ID}
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		msg := collabTeamChatMessage{
			ID: e.ID, Time: e.Time, Session: e.Session,
			From: e.Agent, Role: e.Role, To: e.To,
			Mentions: e.Mentions, Text: collaborationSummary(e.Text, secrets),
		}
		collected = append([]collabTeamChatMessage{msg}, collected...)
	}
	sort.SliceStable(collected, func(i, j int) bool {
		ti, tj := teamChatTime(collected[i].Time), teamChatTime(collected[j].Time)
		return ti.Before(tj)
	})
	total := len(collected)
	truncated := total > maxTeamChatMessages
	if truncated {
		collected = collected[total-maxTeamChatMessages:]
	}
	if collected == nil {
		collected = []collabTeamChatMessage{}
	}
	return &collabTeamChat{Messages: collected, Total: total, Truncated: truncated}
}

// teamChatTime parses one recorded instant; an unreadable clock sorts
// first and keeps its recorded string, missing rather than guessed.
func teamChatTime(s string) time.Time {
	if strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return at
}

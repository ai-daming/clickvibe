package server

// The per-member activity projection: each member instance's own recent
// actions and the viewable messages it took part in, read from the same
// archived team events the collaboration report already holds. Nothing is
// collected or summarized here — it is a second read of existing records.
//
// Attribution follows the recorded initiator: an action is filed under the
// (session, member id) that actually performed it, never under a same-named
// member of another run. Received messages, system actions (recorded by the
// team as a system), model input and output, executor failures and archived
// duplicate copies of an event never occupy a member's action slots. A
// message body stays in the archive exactly as before: the conversation
// carries the parties, the recorded time and the event locator
// (/api/logs/event), through which the console reads the readable text —
// long content keeps its existing expansion path and the display keeps its
// existing redaction boundary.

import (
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxMemberActions bounds each member's recent-action list: the newest
// valid actions, never padded from other rounds or other members.
const maxMemberActions = 3

// collabAction is one member's own recorded action: the event locator, the
// recorded instant, the kind and a bounded, display-redacted summary where
// the event carries one. Text is empty where the event's text must not be
// displayed (a command execution carries raw command/output, a sent message
// carries private body) or no summary was recorded; ID is empty for older
// records that predate event IDs — both stay honestly missing, never
// guessed.
type collabAction struct {
	ID    string `json:"id,omitempty"` // event locator: /api/logs/event?project=&issue=&id=
	Time  string `json:"time"`         // recorded instant, RFC3339Nano UTC
	Kind  string `json:"kind"`
	Text  string `json:"text,omitempty"` // display-redacted summary; empty = no displayable text
	To    string `json:"to,omitempty"`   // the target member or counterparty the event names, if any
	Round int    `json:"round,omitempty"`
}

// collabMessage is one viewable message's display fact: the parties, the
// recorded time and the event locator. The body stays in the archive and
// is read through the same authorized /api/logs/event detail the log list
// already uses. Missing marks a record whose readable body is unavailable:
// the event predates event IDs (no locator), or its recorded body is empty
// (for example a legacy compacted archive stripped it). Empty Time marks a
// record whose clock is unreadable — missing, never guessed.
type collabMessage struct {
	ID      string `json:"id,omitempty"`
	Time    string `json:"time,omitempty"`
	From    string `json:"from"`
	To      string `json:"to"`
	Missing bool   `json:"missing,omitempty"`
}

// memberActionKinds are the event kinds a member can have initiated and
// whose display summary is safe to project. Failure is deliberately absent:
// the Team logs worker/executor failures whose text can carry raw executor
// output, so those remain counted in the delegation rounds and never become
// a member action. Messages are handled separately (sent only, no body).
var memberActionKinds = map[string]bool{
	"assign": true, "asked": true, "command": true, "done": true,
	"stop": true, "artifact": true, "decision": true,
}

// memberEventTime parses one event's recorded instant. An event whose
// clock is not RFC3339 has no usable time and is stepped over for
// ordering, exactly like the newest-event projection.
func memberEventTime(e p.Event) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, e.Time)
	return at, err == nil
}

// memberActionInitiator reports whether an event was authored by a team
// member rather than a system, runner or human audit record. A record is
// excluded by its recorded role — the same names ("runner", "human") are
// valid Worker IDs (protocol.ValidID), so a member's own event filed under
// such an ID is never filtered by its name. The reserved team and system
// authors stay excluded by name.
func memberActionInitiator(e p.Event) bool {
	switch e.Role {
	case "system", "runner", "human":
		return false
	}
	switch e.Agent {
	case "", "team", "system":
		return false
	}
	return true
}

// collaborationSummary applies the display text boundary used by the
// collaboration projection: the same pattern redaction and bounded
// single-line collapse as every other displayed summary, plus the exact
// configured console credentials this request serves (carriesCredential,
// never the word-limited snapshot filter). A summary carrying a configured
// credential is withheld whole rather than partially leaked.
func collaborationSummary(text string, secrets []string) string {
	token, password := "", ""
	if len(secrets) > 0 {
		token = secrets[0]
	}
	if len(secrets) > 1 {
		password = secrets[1]
	}
	if carriesCredential(text, token, password) {
		return "[redacted]"
	}
	summary := p.Diagnostic(text)
	if carriesCredential(summary, token, password) {
		return "[redacted]"
	}
	return summary
}

// archiveIncomplete reports whether the read trail includes a legacy
// compacted archive cycle. The old compaction removed some events and
// stripped some bodies, so a missing action or message in such a trail is
// incomplete history, never proof that no work happened; surviving records
// stay fully usable.
func archiveIncomplete(es []p.Event) bool {
	for _, e := range es {
		if e.ArchivePhase == "compacted" {
			return true
		}
	}
	return false
}

// Activity candidates are collected before ordering, so input order can
// never decide the newest three or the message direction order.
type actionCandidate struct {
	action collabAction
	at     time.Time
}

type messageCandidate struct {
	message collabMessage
	at      time.Time
	timed   bool
}

// projectMemberActivity fills every member's own recent actions and
// viewable messages from the run's archived events, newest first. It runs
// after the identity and link passes, so an action or a conversation entry
// only ever binds a member instance the run itself registered — a message
// to a queued reviewer invents no participant, and a system or runner
// record is nobody's action. An archived duplicate copy of one event (same
// session and ID) is processed once: the sender's action and both parties'
// conversation entries each occupy one slot, never two.
func projectMemberActivity(es []p.Event, members map[[2]string]*collabMember, secrets ...string) {
	actions := map[*collabMember][]actionCandidate{}
	conversations := map[*collabMember][]messageCandidate{}
	seen := map[[2]string]bool{}
	// Walk backwards so an identical archive residue keeps the later copy,
	// and so equal timestamps keep the later recorded occurrence first.
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		if e.Session == "" {
			continue // already counted unattributed; history stays insufficient
		}
		if e.ID != "" {
			key := [2]string{e.Session, e.ID}
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		if e.Kind == "message" {
			// System and runner records are never a member's conversation
			// or action, and a message to a reserved non-member target is
			// not a viewable team message. The recipient excludes the
			// reserved team and system names only: "runner" and "human"
			// are valid Worker IDs and stay valid counterparties.
			if !memberActionInitiator(e) || e.To == "team" || e.To == "system" {
				continue
			}
			at, timed := memberEventTime(e)
			from := members[[2]string{e.Session, e.Agent}]
			if from != nil && timed {
				// Only the sender's own action list names the message;
				// the receiver's conversation entry is never a received
				// action, and the private body stays in the archive.
				actions[from] = append(actions[from], actionCandidate{collabAction{
					ID: e.ID, Time: at.UTC().Format(time.RFC3339Nano), Kind: "message",
					To: e.To, Round: e.Delegation,
				}, at})
			}
			// A broadcast to "all" is a group statement, not a private
			// exchange: the sender's activity above stays, but no
			// conversation entry is built — the group stream lives in the
			// centralized team chat projection (#948), so the console never
			// renders "all" as a real private counterparty.
			if e.To == "all" {
				continue
			}
			to := members[[2]string{e.Session, e.To}]
			if from != nil {
				conversations[from] = append(conversations[from], messageCandidate{conversationEntry(e), at, timed})
			}
			if to != nil && to != from {
				conversations[to] = append(conversations[to], messageCandidate{conversationEntry(e), at, timed})
			}
			continue
		}
		if !memberActionKinds[e.Kind] {
			continue
		}
		// A reviewer's conclusion projects only when the event links its
		// formal round — the same rule as the member projection; a
		// decision without the linkage stays honestly absent. System and
		// runner records are nobody's action.
		if e.Kind == "decision" {
			if e.Role != "reviewer" || e.ReviewRound <= 0 {
				continue
			}
		}
		if !memberActionInitiator(e) {
			continue
		}
		m := members[[2]string{e.Session, e.Agent}]
		if m == nil {
			continue
		}
		at, ok := memberEventTime(e)
		if !ok {
			continue // a broken clock is stepped over, never surfaced
		}
		actions[m] = append(actions[m], actionCandidate{actionForEvent(e, at, secrets), at})
	}
	for _, m := range members {
		as := actions[m]
		sort.SliceStable(as, func(i, j int) bool { return as[i].at.After(as[j].at) })
		if len(as) > maxMemberActions {
			as = as[:maxMemberActions]
		}
		if len(as) > 0 {
			m.Actions = make([]collabAction, len(as))
			for i := range as {
				m.Actions[i] = as[i].action
			}
		}
		msgs := conversations[m]
		sort.SliceStable(msgs, func(i, j int) bool {
			if msgs[i].timed != msgs[j].timed {
				return msgs[i].timed
			}
			if msgs[i].timed && !msgs[i].at.Equal(msgs[j].at) {
				return msgs[i].at.After(msgs[j].at)
			}
			return false
		})
		if len(msgs) > 0 {
			m.Conversation = make([]collabMessage, len(msgs))
			for i := range msgs {
				m.Conversation[i] = msgs[i].message
			}
		}
	}
}

// conversationEntry projects one message event's display metadata. An
// unreadable clock keeps the entry with an empty time — missing, shown as
// such. A record without an event ID cannot be located through
// /api/logs/event, and an empty recorded body has nothing to read there;
// both are marked missing rather than presented as readable.
func conversationEntry(e p.Event) collabMessage {
	out := collabMessage{
		ID: e.ID, From: e.Agent, To: e.To,
		Missing: e.ID == "" || strings.TrimSpace(e.Text) == "",
	}
	if at, ok := memberEventTime(e); ok {
		out.Time = at.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// actionForEvent projects one event as the member's own action. The
// summary is the same display redaction every other displayed text passes
// through. Command text (raw command and output) and a message's private
// body never enter it; a missing summary stays empty, never guessed.
func actionForEvent(e p.Event, at time.Time, secrets []string) collabAction {
	text := ""
	switch e.Kind {
	case "assign", "done", "asked", "artifact", "decision", "stop":
		text = collaborationSummary(e.Text, secrets)
	}
	return collabAction{
		ID: e.ID, Time: at.UTC().Format(time.RFC3339Nano), Kind: e.Kind,
		Text: text, To: e.To, Round: e.Delegation,
	}
}

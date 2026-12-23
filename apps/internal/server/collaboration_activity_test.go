package server

// Unit coverage for #831: the per-member activity projection reuses the
// archived team events — source order decides nothing, same-named members of
// different runs stay separate, only the recorded initiator's own meaningful
// actions occupy the three slots, and viewable messages carry direction,
// time and the event locator without exposing private bodies.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func activityAt(base time.Time, sec int) string {
	return base.Add(time.Duration(sec) * time.Second).UTC().Format(time.RFC3339Nano)
}

func activityEvent(id, session, agent, role, kind, to, text string, at time.Time, round int) p.Event {
	return p.Event{ID: id, Session: session, Agent: agent, Role: role, Kind: kind,
		To: to, Text: text, Time: at.UTC().Format(time.RFC3339Nano), Delegation: round}
}

func activityProfile(id, session, agent, role string, at time.Time) p.Event {
	return p.Event{ID: id, Session: session, Agent: agent, Role: role, Kind: "profile", Time: at.UTC().Format(time.RFC3339Nano)}
}

func memberOf(t *testing.T, members []collabMember, session, id string) collabMember {
	t.Helper()
	for _, m := range members {
		if m.Session == session && m.ID == id {
			return m
		}
	}
	t.Fatalf("member (%s, %s) missing from %+v", session, id, members)
	return collabMember{}
}

func TestCollaborationMemberActivityAttributesOwnActionsAndMessages(t *testing.T) {
	t.Parallel()
	const s1, s2 = "run-one", "run-two"
	base := time.Date(2025, 10, 1, 8, 0, 0, 0, time.UTC)
	events := []p.Event{
		activityProfile("p-lead", s1, "lead", "lead", base),
		activityProfile("p-dev", s1, "dev", "worker", base),
		activityProfile("p-ops", s1, "ops", "worker", base),
		activityProfile("p-rev", s1, "review", "reviewer", base),
		// A second run's same-named worker keeps its own facts.
		activityProfile("p-lead2", s2, "lead", "lead", base),
		activityProfile("p-dev2", s2, "dev", "worker", base),
		activityEvent("a1", s1, "lead", "lead", "assign", "dev",
			"task with ghp_assignsecret", base.Add(1*time.Second), 1),
		activityEvent("c1", s1, "dev", "worker", "command", "",
			"completed go test — RAW_CMD_OUTPUT", base.Add(2*time.Second), 1),
		activityEvent("m-dev-ops", s1, "dev", "worker", "message", "ops",
			"psst private body hunter2", base.Add(3*time.Second), 0),
		activityEvent("m-ops-dev-1", s1, "ops", "worker", "message", "dev",
			"reply private body hunter2", base.Add(4*time.Second), 0),
		activityEvent("d1", s1, "dev", "worker", "done", "",
			"export ready ghp_donesecret", base.Add(5*time.Second), 1),
		activityEvent("ask1", s1, "lead", "lead", "asked", "",
			"needs_input: choose an option", base.Add(6*time.Second), 0),
		activityEvent("ar1", s1, "dev", "worker", "artifact", strings.Repeat("e", 64),
			"shared/report.md", base.Add(7*time.Second), 1),
		// Executor failure text may carry raw output: count stays in the
		// round, never a member action.
		activityEvent("f1", s1, "dev", "worker", "failure", "",
			"executor RAW_FAILURE_OUTPUT", base.Add(8*time.Second), 1),
		activityEvent("ad1", s1, "team", "system", "adopt", "dev",
			"adopted ghp_adoptsecret", base.Add(9*time.Second), 1),
		activityEvent("mi1", s1, "dev", "worker", "model_in", "part 1/1",
			"RAW_MODEL_INPUT", base.Add(10*time.Second), 1),
		activityEvent("mo1", s1, "dev", "worker", "model_out", "part 1/1",
			"RAW_MODEL_OUTPUT", base.Add(10*time.Second+time.Millisecond), 1),
		activityEvent("m-ops-dev-2", s1, "ops", "worker", "message", "dev",
			"latest reply body", base.Add(11*time.Second), 0),
		activityEvent("n1", s1, "system", "system", "note", "dev",
			"system note", base.Add(12*time.Second), 0),
		activityEvent("st1", s1, "lead", "lead", "stop", "dev",
			"withdrawn summary", base.Add(13*time.Second), 1),
		// A system-authored stop is nobody's action.
		activityEvent("st-sys", s1, "team", "system", "stop", "dev",
			"system stop", base.Add(14*time.Second), 1),
		func() p.Event {
			e := activityEvent("dec1", s1, "review", "reviewer", "decision", "",
				"approve: looks good", base.Add(15*time.Second), 0)
			e.ReviewRound = 1
			return e
		}(),
		activityEvent("dec-no-round", s1, "review", "reviewer", "decision", "",
			"unlinked", base.Add(16*time.Second), 0),
		activityEvent("dec-lead", s1, "lead", "lead", "decision", "",
			"lead bookkeeping", base.Add(17*time.Second), 0),
		// The same run's older run has an unrelated latest action.
		activityEvent("a2", s2, "lead", "lead", "assign", "dev",
			"other run task", base.Add(20*time.Second), 1),
		activityEvent("d2", s2, "dev", "worker", "done", "",
			"other run done", base.Add(21*time.Second), 1),
	}

	members, unattributed := projectMembers(events, s1, nil)
	if unattributed != 0 {
		t.Fatalf("sessioned events are never unattributed: %d", unattributed)
	}

	dev := memberOf(t, members, s1, "dev")
	if got := kindsOfActions(dev.Actions); strings.Join(got, ",") != "artifact,done,message" {
		t.Fatalf("dev keeps the newest three own valid actions, got %v: %+v", got, dev.Actions)
	}
	if dev.Actions[0].ID != "ar1" || dev.Actions[0].Round != 1 || dev.Actions[0].To != strings.Repeat("e", 64) ||
		dev.Actions[0].Text != "shared/report.md" || dev.Actions[0].Time != activityAt(base, 7) {
		t.Fatalf("artifact action carries its recorded facts: %+v", dev.Actions[0])
	}
	if dev.Actions[1].ID != "d1" || !strings.Contains(dev.Actions[1].Text, "export ready") ||
		strings.Contains(dev.Actions[1].Text, "ghp_") || dev.Actions[1].Time != activityAt(base, 5) {
		t.Fatalf("done action is redacted and located: %+v", dev.Actions[1])
	}
	if dev.Actions[2].Kind != "message" || dev.Actions[2].ID != "m-dev-ops" ||
		dev.Actions[2].To != "ops" || dev.Actions[2].Text != "" ||
		dev.Actions[2].Time != activityAt(base, 3) {
		t.Fatalf("sent message is an own action without its private body: %+v", dev.Actions[2])
	}

	// Two workers messaging each other: each sees both directions, newest
	// first, but only the sender names the message in its actions.
	ops := memberOf(t, members, s1, "ops")
	if got := kindsOfActions(ops.Actions); strings.Join(got, ",") != "message,message" {
		t.Fatalf("ops actions are only its own sends, got %v: %+v", got, ops.Actions)
	}
	if ops.Actions[0].ID != "m-ops-dev-2" || ops.Actions[1].ID != "m-ops-dev-1" {
		t.Fatalf("ops actions newest first: %+v", ops.Actions)
	}
	wantDevConv := []string{"m-ops-dev-2", "m-ops-dev-1", "m-dev-ops"}
	if got := idsOfMessages(dev.Conversation); strings.Join(got, ",") != strings.Join(wantDevConv, ",") {
		t.Fatalf("dev conversation newest first both directions, got %v: %+v", got, dev.Conversation)
	}
	if got := idsOfMessages(ops.Conversation); strings.Join(got, ",") != strings.Join(wantDevConv, ",") {
		t.Fatalf("ops conversation sees the same bidirectional events, got %v: %+v", got, ops.Conversation)
	}
	for _, msg := range dev.Conversation {
		if msg.Missing || msg.Time == "" || msg.ID == "" || msg.From == "" || msg.To == "" {
			t.Fatalf("viewable message locates both parties, time and id: %+v", msg)
		}
	}
	if dev.Conversation[0].From != "ops" || dev.Conversation[0].To != "dev" ||
		dev.Conversation[2].From != "dev" || dev.Conversation[2].To != "ops" {
		t.Fatalf("message direction follows the recorded sender/receiver: %+v", dev.Conversation)
	}
	// Existing link counts stay intact and ignore the archived residue.
	if len(dev.Messages) != 1 || dev.Messages[0].With != "ops" ||
		dev.Messages[0].Sent != 1 || dev.Messages[0].Received != 2 {
		t.Fatalf("dev link counts keep directions once: %+v", dev.Messages)
	}

	lead := memberOf(t, members, s1, "lead")
	if got := kindsOfActions(lead.Actions); strings.Join(got, ",") != "stop,asked,assign" {
		t.Fatalf("lead actions newest first: %v %+v", got, lead.Actions)
	}
	if lead.Actions[1].Kind != "asked" || lead.Actions[1].To != "" ||
		!strings.Contains(lead.Actions[1].Text, "needs_input:") {
		t.Fatalf("asked action keeps production empty target and summary: %+v", lead.Actions[1])
	}
	if lead.Actions[2].ID != "a1" || lead.Actions[2].To != "dev" || lead.Actions[2].Round != 1 ||
		!strings.Contains(lead.Actions[2].Text, "task with") || strings.Contains(lead.Actions[2].Text, "ghp_") {
		t.Fatalf("assign action is attributed to the initiating lead, redacted: %+v", lead.Actions[2])
	}
	if lead.Actions[0].Kind != "stop" || lead.Actions[0].To != "dev" {
		t.Fatalf("only the actively initiated stop is a lead action: %+v", lead.Actions[0])
	}

	review := memberOf(t, members, s1, "review")
	if got := kindsOfActions(review.Actions); strings.Join(got, ",") != "decision" {
		t.Fatalf("only a round-linked reviewer decision is an action, got %v: %+v", got, review.Actions)
	}
	if review.Actions[0].ID != "dec1" || review.Actions[0].Text != "approve: looks good" {
		t.Fatalf("review conclusion action: %+v", review.Actions[0])
	}
	if len(review.Conversation) != 0 || len(lead.Conversation) != 0 {
		t.Fatalf("uninvolved members carry no conversation: lead=%+v review=%+v", lead.Conversation, review.Conversation)
	}

	// Same-named member of another run stays separate and never receives
	// the first run's actions.
	dev2 := memberOf(t, members, s2, "dev")
	if got := kindsOfActions(dev2.Actions); strings.Join(got, ",") != "done" || dev2.Actions[0].ID != "d2" {
		t.Fatalf("other run's same-named worker keeps its own action: %+v", dev2.Actions)
	}
	lead2 := memberOf(t, members, s2, "lead")
	if got := kindsOfActions(lead2.Actions); strings.Join(got, ",") != "assign" || lead2.Actions[0].ID != "a2" {
		t.Fatalf("other run's assign is attributed to its own lead: %+v", lead2.Actions)
	}
	// Failure stays a round count, never an action; command text never
	// surfaces; private bodies and command/failure/model text stay out of
	// every projected field.
	if len(dev.Rounds) != 1 || dev.Rounds[0].Failures != 1 || dev.Rounds[0].Commands != 1 {
		t.Fatalf("existing round counts stay intact: %+v", dev.Rounds)
	}
	blob, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"psst", "private body", "hunter2", "RAW_CMD_OUTPUT", "RAW_FAILURE_OUTPUT",
		"RAW_MODEL_INPUT", "RAW_MODEL_OUTPUT", "ghp_assignsecret", "ghp_donesecret", "ghp_adoptsecret",
	} {
		if strings.Contains(string(blob), forbidden) {
			t.Fatalf("activity projection leaks %q: %s", forbidden, blob)
		}
	}
}

func TestCollaborationMemberActivityMissingAndLegacyStates(t *testing.T) {
	t.Parallel()
	const s = "run-legacy"
	base := time.Date(2025, 10, 2, 9, 0, 0, 0, time.UTC)
	events := []p.Event{
		activityProfile("p-dev", s, "dev", "worker", base),
		activityProfile("p-ops", s, "ops", "worker", base),
		activityProfile("p-rev", s, "review", "reviewer", base),
		// A pre-session message is insufficient history: counted once as
		// unattributed and never merged into a member.
		{ID: "old-no-session", Agent: "dev", Role: "worker", Kind: "message", To: "ops",
			Text: "old body", Time: activityAt(base, 1)},
		// A legacy message without an event ID can be listed but cannot be
		// located through /api/logs/event.
		activityEvent("", s, "dev", "worker", "message", "ops", "body without id", base.Add(2*time.Second), 0),
		// An archived record whose body was stripped/empty.
		activityEvent("empty-body", s, "dev", "worker", "message", "ops", "", base.Add(3*time.Second), 0),
		// A surviving compacted message keeps its readable body despite the
		// incomplete archive cycle.
		func() p.Event {
			e := activityEvent("compact-full", s, "ops", "worker", "message", "dev",
				"surviving compacted body", base.Add(4*time.Second), 0)
			e.ArchivePhase = "compacted"
			return e
		}(),
		func() p.Event {
			e := activityEvent("compact-stripped", s, "ops", "worker", "message", "dev",
				"", base.Add(5*time.Second), 0)
			e.ArchivePhase = "compacted"
			return e
		}(),
		// A message whose clock is unreadable stays in the conversation
		// with its missing time, and cannot take a newest-action slot.
		activityEvent("bad-clock", s, "ops", "worker", "message", "dev",
			"body with bad clock", base.Add(0), 0),
	}
	events[len(events)-1].Time = "not-a-clock"

	members, unattributed := projectMembers(events, "", nil)
	if unattributed != 1 {
		t.Fatalf("only the pre-session event is unattributed, got %d", unattributed)
	}
	dev := memberOf(t, members, s, "dev")
	ops := memberOf(t, members, s, "ops")
	review := memberOf(t, members, s, "review")

	// The no-session message never enters the member's list.
	for _, m := range []collabMember{dev, ops} {
		for _, msg := range m.Conversation {
			if msg.ID == "old-no-session" {
				t.Fatalf("pre-session message leaked into %s conversation: %+v", m.ID, msg)
			}
		}
	}
	// No action was padded from another round: dev has exactly its two
	// valid sends, ops only its two compacted valid-clock sends (the bad
	// clock is stepped over).
	if got := kindsOfActions(dev.Actions); strings.Join(got, ",") != "message,message" {
		t.Fatalf("dev has honest action count, got %v: %+v", got, dev.Actions)
	}
	if got := kindsOfActions(ops.Actions); strings.Join(got, ",") != "message,message" ||
		ops.Actions[0].ID != "compact-stripped" || ops.Actions[1].ID != "compact-full" {
		t.Fatalf("ops keeps only its valid-clock sends, got %+v", ops.Actions)
	}
	for _, a := range append(append([]collabAction{}, dev.Actions...), ops.Actions...) {
		if a.ID == "bad-clock" {
			t.Fatalf("broken clock is stepped over for ordering: %+v", a)
		}
	}
	if len(review.Actions) != 0 || len(review.Conversation) != 0 {
		t.Fatalf("a profiled member with no work stays empty, never padded: %+v", review)
	}

	byID := map[string]collabMessage{}
	for _, msg := range dev.Conversation {
		byID[msg.ID] = msg
	}
	if m := byID[""]; !m.Missing || m.Time == "" || m.From != "dev" || m.To != "ops" {
		t.Fatalf("missing-ID record is listed but marked missing: %+v", m)
	}
	if m := byID["empty-body"]; !m.Missing || m.ID != "empty-body" || m.Time == "" {
		t.Fatalf("empty body is marked missing, locator kept: %+v", m)
	}
	if m := byID["compact-full"]; m.Missing || m.ID != "compact-full" || m.Time == "" {
		t.Fatalf("surviving compacted body is not falsely marked missing: %+v", m)
	}
	if m := byID["compact-stripped"]; !m.Missing {
		t.Fatalf("stripped compacted body is marked missing: %+v", m)
	}
	if m := byID["bad-clock"]; m.Missing || m.Time != "" || m.ID != "bad-clock" {
		t.Fatalf("unreadable clock keeps the entry with missing time, not missing body: %+v", m)
	}
	if len(dev.Conversation) != 5 {
		t.Fatalf("all movable messages remain listed: %+v", dev.Conversation)
	}
	// Valid clocks order newest first; the unreadable clock stays last.
	if dev.Conversation[len(dev.Conversation)-1].ID != "bad-clock" {
		t.Fatalf("untimed message sorts after timed ones: %+v", dev.Conversation)
	}
	if !archiveIncomplete(events) {
		t.Fatal("a trail containing compacted events reports incomplete history")
	}
	if archiveIncomplete([]p.Event{{ID: "online", ArchivePhase: "online"}, {ID: "compressed", ArchivePhase: "compressed"}}) {
		t.Fatal("online/compressed trails are complete history")
	}
}

func TestCollaborationMemberActivityIgnoresDuplicateArchiveCopy(t *testing.T) {
	t.Parallel()
	const s = "run-dup"
	base := time.Date(2025, 10, 3, 10, 0, 0, 0, time.UTC)
	dev := &collabMember{ID: "dev", Session: s}
	ops := &collabMember{ID: "ops", Session: s}
	members := map[[2]string]*collabMember{{s, "dev"}: dev, {s, "ops"}: ops}
	msg := activityEvent("m1", s, "dev", "worker", "message", "ops", "private body",
		base.Add(2*time.Second), 0)
	dup := msg
	done := activityEvent("d1", s, "dev", "worker", "done", "", "delivered", base.Add(3*time.Second), 1)
	events := []p.Event{msg, dup, done, done}
	projectMemberActivity(events, members)
	if got := kindsOfActions(dev.Actions); strings.Join(got, ",") != "done,message" {
		t.Fatalf("duplicate archive copy occupied no extra action slot, got %v: %+v", got, dev.Actions)
	}
	if len(dev.Actions) != 2 || dev.Actions[1].ID != "m1" {
		t.Fatalf("duplicated sender action appears once: %+v", dev.Actions)
	}
	if len(dev.Conversation) != 1 || len(ops.Conversation) != 1 {
		t.Fatalf("duplicate message appears once for both parties: dev=%+v ops=%+v", dev.Conversation, ops.Conversation)
	}
}

func TestCollaborationMemberInitiatorsAndCredentialBoundary(t *testing.T) {
	t.Parallel()
	base := time.Date(2025, 10, 4, 11, 0, 0, 0, time.UTC)
	// Assign and asked without any profile event still identify their Lead
	// initiator, and the assigned target stays recorded; an asked-only run
	// projects its Lead member and action.
	events := []p.Event{
		activityEvent("a1", "run-lead", "lead", "lead", "assign", "dev",
			"delegate using secretvalue", base.Add(1*time.Second), 1),
		activityEvent("ask1", "run-ask", "lead", "lead", "asked", "",
			"needs_input: clarify", base.Add(2*time.Second), 0),
		activityEvent("st1", "run-lead", "lead", "lead", "stop", "dev",
			"withdrawn", base.Add(3*time.Second), 1),
	}
	members, unattributed := projectMembers(events, "", nil, "secretvalue", "pass")
	if unattributed != 0 {
		t.Fatalf("sessioned events are attributed: %d", unattributed)
	}
	lead := memberOf(t, members, "run-lead", "lead")
	if got := kindsOfActions(lead.Actions); strings.Join(got, ",") != "stop,assign" {
		t.Fatalf("assign/stop initiator lead exists without a profile: %v %+v", got, lead.Actions)
	}
	if lead.Actions[1].Text != "[redacted]" {
		t.Fatalf("configured credential withholds the whole summary: %q", lead.Actions[1].Text)
	}
	if dev := memberOf(t, members, "run-lead", "dev"); len(dev.Actions) != 0 {
		t.Fatalf("the assigned target is no action initiator: %+v", dev.Actions)
	}
	askLead := memberOf(t, members, "run-ask", "lead")
	if len(askLead.Actions) != 1 || askLead.Actions[0].Kind != "asked" ||
		askLead.Actions[0].Text != "needs_input: clarify" || askLead.Actions[0].To != "" {
		t.Fatalf("asked-only run creates its Lead action: %+v", askLead.Actions)
	}

	// A message-only sender creates its own member; the recipient is never
	// invented, and system/runner messages are excluded from conversation
	// and actions while the sender remains a real participant.
	msgEvents := []p.Event{
		activityEvent("m1", "run-msg", "dev", "worker", "message", "queued",
			"hello", base.Add(4*time.Second), 0),
		activityEvent("sys-msg", "run-msg", "system", "system", "message", "dev",
			"system note body", base.Add(5*time.Second), 0),
		activityEvent("runner-msg", "run-msg", "runner", "runner", "message", "dev",
			"runner body", base.Add(6*time.Second), 0),
		activityEvent("to-system", "run-msg", "dev", "worker", "message", "system",
			"to system", base.Add(7*time.Second), 0),
	}
	msgMembers, _ := projectMembers(msgEvents, "", nil)
	dev := memberOf(t, msgMembers, "run-msg", "dev")
	if got := kindsOfActions(dev.Actions); strings.Join(got, ",") != "message" || dev.Actions[0].ID != "m1" {
		t.Fatalf("message sender has one own action, system/runner excluded: %+v", dev.Actions)
	}
	if len(dev.Conversation) != 1 || dev.Conversation[0].ID != "m1" {
		t.Fatalf("conversation excludes system/runner messages: %+v", dev.Conversation)
	}
	for _, m := range msgMembers {
		if m.ID == "queued" || m.ID == "system" || m.ID == "runner" {
			t.Fatalf("unregistered/system target invented as member: %+v", m)
		}
	}

	// The display boundary keeps readable summaries while redacting
	// credential-shaped text and withholding configured secrets.
	if got := collaborationSummary("fix ghp_abc", nil); got != "fix [redacted]" {
		t.Fatalf("credential-shaped pattern redacted in readable summary: %q", got)
	}
	if got := collaborationSummary("use secretvalue now", []string{"secretvalue", "pass"}); got != "[redacted]" {
		t.Fatalf("configured credential withholds summary: %q", got)
	}
	if got := collaborationSummary("passed checks", []string{"tok", "pw"}); got != "passed checks" {
		t.Fatalf("short non-matching configured credentials do not censor prose: %q", got)
	}
}

func TestCollaborationActivityCompactedArchiveReportsIncompleteAndKeepsSurvivors(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	const session = "run-compacted"
	base := time.Date(2025, 10, 5, 12, 0, 0, 0, time.UTC)
	scope := func(e p.Event) p.Event {
		e.Project, e.Issue = pr.Name, j.Issue.ID
		return e
	}
	full := scope(p.Event{ID: "old-full", Session: session, Agent: "dev", Role: "worker",
		Kind: "message", To: "ops", Text: "surviving compacted body", Time: activityAt(base, 2)})
	empty := scope(p.Event{ID: "old-empty", Session: session, Agent: "ops", Role: "worker",
		Kind: "message", To: "dev", Text: "", Time: activityAt(base, 3)})
	done := scope(p.Event{ID: "old-done", Session: session, Agent: "dev", Role: "worker",
		Kind: "done", Text: "surviving summary", Delegation: 1, Time: activityAt(base, 1)})
	writeCompactedArchive(t, s, pr.Name, j.Issue.ID, []p.Event{
		scope(activityProfile("p-dev", session, "dev", "worker", base)),
		scope(activityProfile("p-ops", session, "ops", "worker", base)),
		done, full, empty,
	}, nil)

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("compacted collaboration report: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if !rep.ArchiveIncomplete {
		t.Fatalf("a compacted trail is flagged incomplete: %+v", rep)
	}
	dev := memberOf(t, rep.Members, session, "dev")
	ops := memberOf(t, rep.Members, session, "ops")
	if len(dev.Conversation) != 2 {
		t.Fatalf("surviving compacted messages stay listed: %+v", dev.Conversation)
	}
	if dev.Conversation[0].ID != "old-empty" || !dev.Conversation[0].Missing {
		t.Fatalf("stripped compacted body is missing: %+v", dev.Conversation[0])
	}
	if dev.Conversation[1].ID != "old-full" || dev.Conversation[1].Missing {
		t.Fatalf("surviving compacted body is not missing: %+v", dev.Conversation[1])
	}
	if len(ops.Conversation) != 2 || ops.Conversation[1].From != "dev" || ops.Conversation[1].To != "ops" {
		t.Fatalf("both compacted parties see the direction: %+v", ops.Conversation)
	}
	if len(dev.Actions) == 0 || dev.Actions[0].Kind != "message" || dev.Actions[0].Text != "" {
		t.Fatalf("surviving action projection keeps the send without body: %+v", dev.Actions)
	}

	// The locator works through the same authorized log detail even for a
	// legacy compacted archive; the full conserved body comes back.
	if _, err := s.RebuildLogIndex(context.Background()); err != nil {
		t.Fatalf("rebuild index for compacted archive: %v", err)
	}
	h := journalTestHandler(t, s)
	for id, want := range map[string]string{"old-full": "surviving compacted body", "old-empty": ""} {
		rec := journalTestGet(t, h, "/api/logs/event?project="+pr.Name+"&issue="+j.Issue.ID+"&id="+id)
		if rec.Code != http.StatusOK {
			t.Fatalf("expand %s: %d %s", id, rec.Code, rec.Body.String())
		}
		var loc p.LogOriginal
		if err := json.Unmarshal(rec.Body.Bytes(), &loc); err != nil {
			t.Fatalf("decode %s detail: %v", id, err)
		}
		if loc.Event.ID != id || loc.Event.Text != want {
			t.Fatalf("compacted detail %s: %+v", id, loc)
		}
	}
}

func kindsOfActions(as []collabAction) []string {
	out := make([]string, len(as))
	for i := range as {
		out[i] = as[i].Kind
	}
	return out
}

func idsOfMembers(ms []collabMember) []string {
	out := make([]string, len(ms))
	for i := range ms {
		out[i] = ms[i].Session + "/" + ms[i].ID
	}
	return out
}

func idsOfMessages(ms []collabMessage) []string {
	out := make([]string, len(ms))
	for i := range ms {
		out[i] = ms[i].ID
	}
	return out
}

func TestCollaborationMemberActivityRunnerAndHumanWorkerIDs(t *testing.T) {
	t.Parallel()
	const s = "run-runner-human"
	base := time.Date(2025, 10, 6, 9, 0, 0, 0, time.UTC)
	// "runner" and "human" are valid Worker IDs (protocol.ValidID): their
	// members' own records project, while a system- or runner-role record
	// filed under the same names stays excluded. The pair exchanges
	// messages in both directions so both sides' actions, conversation and
	// sent/received counts are checked together.
	events := []p.Event{
		activityProfile("p-runner", s, "runner", "worker", base),
		activityProfile("p-human", s, "human", "worker", base),
		activityEvent("m-r-h", s, "runner", "worker", "message", "human",
			"runner asks human", base.Add(1*time.Second), 0),
		activityEvent("m-h-r", s, "human", "worker", "message", "runner",
			"human answers runner", base.Add(2*time.Second), 0),
		// A runner-role record under the same ID is nobody's message.
		activityEvent("m-sys-runner", s, "runner", "runner", "message", "human",
			"runner bookkeeping body", base.Add(3*time.Second), 0),
		// A system record under the human ID is nobody's message either.
		activityEvent("m-sys-human", s, "human", "system", "message", "runner",
			"system body", base.Add(4*time.Second), 0),
		activityEvent("d-r", s, "runner", "worker", "done", "",
			"runner hands back", base.Add(5*time.Second), 1),
		// The runner targets a reserved name: not a viewable team
		// message, so it takes no action or conversation slot.
		activityEvent("m-r-sys", s, "runner", "worker", "message", "system",
			"to the system", base.Add(6*time.Second), 0),
	}
	members, unattributed := projectMembers(events, s, nil)
	if unattributed != 0 {
		t.Fatalf("sessioned events are never unattributed: %d", unattributed)
	}
	if len(members) != 2 {
		t.Fatalf("only the two real members project: %+v", idsOfMembers(members))
	}
	runner := memberOf(t, members, s, "runner")
	human := memberOf(t, members, s, "human")

	if got := kindsOfActions(runner.Actions); strings.Join(got, ",") != "done,message" ||
		runner.Actions[0].ID != "d-r" || runner.Actions[1].ID != "m-r-h" {
		t.Fatalf("runner keeps its own done and send, newest first: %+v", runner.Actions)
	}
	if got := kindsOfActions(human.Actions); strings.Join(got, ",") != "message" || human.Actions[0].ID != "m-h-r" {
		t.Fatalf("human has only its own send, not the received messages: %+v", human.Actions)
	}
	if len(runner.Conversation) != 2 || runner.Conversation[0].ID != "m-h-r" ||
		runner.Conversation[1].ID != "m-r-h" {
		t.Fatalf("runner conversation keeps direction, newest first, no system body: %+v", runner.Conversation)
	}
	if len(human.Conversation) != 2 || human.Conversation[0].ID != "m-h-r" || human.Conversation[1].ID != "m-r-h" {
		t.Fatalf("human conversation keeps both directions: %+v", human.Conversation)
	}
	if h := human.Conversation[1]; h.From != "runner" || h.To != "human" {
		t.Fatalf("received message keeps its direction: %+v", h)
	}
	want := []collabLink{{With: "human", Sent: 1, Received: 1}}
	if len(runner.Messages) != 1 || runner.Messages[0] != want[0] {
		t.Fatalf("runner link counts both directions, no system bookkeeping: %+v", runner.Messages)
	}
	want[0] = collabLink{With: "runner", Sent: 1, Received: 1}
	if len(human.Messages) != 1 || human.Messages[0] != want[0] {
		t.Fatalf("human link counts both directions, no system bookkeeping: %+v", human.Messages)
	}
}

func TestCollaborationMemberActivityProfilelessPairFirstMessageCountsRecipient(t *testing.T) {
	t.Parallel()
	const s = "run-pair"
	base := time.Date(2025, 10, 6, 10, 0, 0, 0, time.UTC)
	// Two members with no profile event and only messages: A→B first, then
	// B→A. Registering every valid sender before counting is what keeps
	// B's first Received from being lost, and an unstarted third party is
	// still never invented.
	events := []p.Event{
		activityEvent("m-a-b", s, "alice", "worker", "message", "bob",
			"alice opens", base.Add(1*time.Second), 0),
		activityEvent("m-b-a", s, "bob", "worker", "message", "alice",
			"bob answers", base.Add(2*time.Second), 0),
		activityEvent("m-a-c", s, "alice", "worker", "message", "queued-carol",
			"to an unstarted reviewer", base.Add(3*time.Second), 0),
		// A pre-session message stays insufficient history, counted once.
		{ID: "old", Agent: "alice", Role: "worker", Kind: "message", To: "bob",
			Text: "pre-session", Time: activityAt(base, 4)},
	}
	members, unattributed := projectMembers(events, "", nil)
	if unattributed != 1 {
		t.Fatalf("only the pre-session message is unattributed, got %d", unattributed)
	}
	alice := memberOf(t, members, s, "alice")
	bob := memberOf(t, members, s, "bob")
	if len(members) != 2 {
		t.Fatalf("unstarted recipient invented as member: %+v", idsOfMembers(members))
	}
	if got := kindsOfActions(alice.Actions); strings.Join(got, ",") != "message,message" ||
		alice.Actions[0].ID != "m-a-c" || alice.Actions[1].ID != "m-a-b" {
		t.Fatalf("alice keeps its own sends, newest first: %+v", alice.Actions)
	}
	if got := kindsOfActions(bob.Actions); strings.Join(got, ",") != "message" || bob.Actions[0].ID != "m-b-a" {
		t.Fatalf("bob keeps only its own send: %+v", bob.Actions)
	}
	if len(alice.Messages) != 2 || alice.Messages[0] != (collabLink{With: "bob", Sent: 1, Received: 1}) ||
		alice.Messages[1] != (collabLink{With: "queued-carol", Sent: 1}) {
		t.Fatalf("alice counts the full exchange plus the unstarted target send: %+v", alice.Messages)
	}
	if len(bob.Messages) != 1 || bob.Messages[0] != (collabLink{With: "alice", Sent: 1, Received: 1}) {
		t.Fatalf("bob's first Received is not lost: %+v", bob.Messages)
	}
	if len(bob.Conversation) != 2 || bob.Conversation[1].ID != "m-a-b" ||
		bob.Conversation[1].From != "alice" || bob.Conversation[1].To != "bob" {
		t.Fatalf("bob sees the first incoming message in its conversation: %+v", bob.Conversation)
	}
}

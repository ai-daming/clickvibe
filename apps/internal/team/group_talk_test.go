package team

// Group talk and group @ (#947): to "all" posts one team-wide message every
// non-stopped member sees, with exactly one message event and one evidence
// record; only explicitly mentioned members wake — a Lead in cv_wait only
// through @lead; invalid mentions fail atomically before anything is
// queued, logged or evidenced; the bounded shared history reaches members
// that joined after the post.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func groupTalkTeam() (*team, *memSink) {
	tm := &team{
		sink: &memSink{},
		members: map[string]*member{
			"lead": {id: "lead", role: "lead"},
			"w1":   {id: "w1", role: "worker"},
			"w2":   {id: "w2", role: "worker"},
			"rev":  {id: "rev", role: "reviewer"},
		},
		inbox: map[string][]msg{},
		busy:  map[string]bool{},
		res:   map[string]*workResult{},
		wake:  make(chan struct{}, 1),
	}
	return tm, tm.sink.(*memSink)
}

func countGroupEvents(sink *memSink) (n int, to, mentions string) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, e := range sink.events {
		if e.Kind == "message" && e.To == "all" {
			n++
			to = e.Agent
			mentions = strings.Join(e.Mentions, ",")
		}
	}
	return n, to, mentions
}

// A plain group post reaches every non-stopped member except the sender,
// records exactly one To "all" event, and wakes nobody: no wake signal for
// the Lead's wait, no direct input for a native session, no pending marker
// in the Lead inbox predicate.
func TestGroupTalkBroadcastDoesNotWake(t *testing.T) {
	tm, sink := groupTalkTeam()
	tm.members["w2"].stopped = true
	s := newSession(t.Context(), tm, tm.members["rev"], false)
	if err := tm.deliverGroup(t.Context(), "w1", "interface changed: renderer takes a theme arg now", nil); err != nil {
		t.Fatal(err)
	}
	if len(tm.inbox["w1"]) != 0 {
		t.Fatalf("sender must not receive its own post: %+v", tm.inbox["w1"])
	}
	for _, id := range []string{"lead", "rev"} {
		in := tm.inbox[id]
		if len(in) != 1 || !in[0].Group || in[0].From != "w1" || len(in[0].Mentions) != 0 {
			t.Fatalf("%s inbox wrong: %+v", id, in)
		}
	}
	if len(tm.inbox["w2"]) != 0 {
		t.Fatalf("stopped member must be skipped: %+v", tm.inbox["w2"])
	}
	if n, agent, _ := countGroupEvents(sink); n != 1 || agent != "w1" {
		t.Fatalf("exactly one To-all message event expected, got %d from %s", n, agent)
	}
	select {
	case <-tm.wake:
		t.Fatal("a plain group post woke the Lead's wait")
	default:
	}
	if leadInboxPending(tm.inbox["lead"]) {
		t.Fatal("unmentioned group post must not end a cv_wait")
	}
	// A waiting native adapter must not claim unmentioned group posts, and
	// the mailbox must not have been pinged into claiming them.
	select {
	case <-s.inputReady():
		t.Fatal("plain group post pinged a live native session")
	default:
	}
	if id, _ := s.takeNativeInput(); id != 0 {
		s.releaseInput(id)
		t.Fatal("native adapter claimed an unmentioned group post as direct input")
	}
	// An ordinary cv_inbox take still sees the post, with the group marker.
	if got := s.claimNow(); !strings.Contains(got, "[group all]") || !strings.Contains(got, "interface changed") {
		t.Fatalf("cv_inbox lost the group post or its marker: %q", got)
	}
}

// An explicit @ keeps the post visible to everyone and wakes only the
// mentioned members: the Lead through the shared wake channel, a mentioned
// member's native adapter through a ping and a direct-input claim.
func TestGroupMentionWakesOnlyMentioned(t *testing.T) {
	tm, sink := groupTalkTeam()
	srev := newSession(t.Context(), tm, tm.members["rev"], false)
	sw2 := newSession(t.Context(), tm, tm.members["w2"], false)
	// An idle unmentioned worker with no delivered result must not be
	// started for discussion: wakeFor finds nothing to answer.

	if err := tm.deliverGroup(t.Context(), "w1", "w2, please look at the retry path; lead, this blocks review", []string{"w2", "lead"}); err != nil {
		t.Fatal(err)
	}
	if n, _, mentions := countGroupEvents(sink); n != 1 || mentions != "w2,lead" {
		t.Fatalf("one event with both mentions expected, got %d mentions=%q", n, mentions)
	}
	select {
	case <-tm.wake:
	default:
		t.Fatal("@lead must wake a Lead in cv_wait")
	}
	select {
	case <-sw2.inputReady():
	default:
		t.Fatal("mentioned member's native session was not pinged")
	}
	id, body := sw2.takeNativeInput()
	if id == 0 || !strings.Contains(body, "[group all @w2 @lead]") || !strings.Contains(body, "retry path") {
		t.Fatalf("mentioned member lost the direct-input claim: id=%d %q", id, body)
	}
	sw2.confirmInput(id)
	select {
	case <-srev.inputReady():
		t.Fatal("unmentioned member was pinged")
	default:
	}
	if rid, _ := srev.takeNativeInput(); rid != 0 {
		srev.releaseInput(rid)
		t.Fatal("unmentioned member claimed the post as direct input")
	}
	if !leadInboxPending(tm.inbox["lead"]) {
		t.Fatal("@lead post must end a cv_wait")
	}
}

// Invalid mentions fail atomically: nothing is queued, no event and no
// delivered evidence exist. A private message never carries mentions.
func TestGroupTalkInvalidTargetsFailAtomically(t *testing.T) {
	tm, sink := groupTalkTeam()
	tm.launch = &durableJournal{t: tm}
	tm.members["w2"].stopped = true
	bad := [][]string{
		{"all"},
		{"w1"},          // the sender itself
		{"ghost"},       // unknown member
		{"w2"},          // stopped member
		{"rev", "nope"}, // one bad target poisons the whole call
	}
	for _, mentions := range bad {
		if err := tm.deliverGroup(t.Context(), "w1", "hello team", mentions); err == nil {
			t.Fatalf("mentions %v must be refused", mentions)
		}
		for id, in := range tm.inbox {
			if len(in) != 0 {
				t.Fatalf("refused call queued to %s: %+v", id, in)
			}
		}
		if n, _, _ := countGroupEvents(sink); n != 0 {
			t.Fatalf("refused call recorded %d events", n)
		}
		tm.mu.Lock()
		logLen := len(tm.groupLog)
		tm.mu.Unlock()
		if logLen != 0 {
			t.Fatalf("refused call wrote group history: %+v", tm.groupLog)
		}
		select {
		case <-tm.wake:
			t.Fatal("refused call woke the Lead")
		default:
		}
	}
	// The same refusals hold at the cv_talk tool boundary, and a private
	// message with mentions is refused without a delivered record.
	s := newSession(t.Context(), tm, tm.members["rev"], false)
	for _, args := range []string{
		`{"to":"all","message":"x","mentions":["all"]}`,
		`{"to":"all","message":"x","mentions":["rev"]}`,
		`{"to":"lead","message":"x","mentions":["rev"]}`,
	} {
		if _, err := s.invoke("cv_talk", json.RawMessage(args)); err == nil {
			t.Fatalf("cv_talk %s must be refused", args)
		}
		if n, _, _ := countGroupEvents(sink); n != 0 {
			t.Fatalf("refused cv_talk %s recorded an event", args)
		}
	}
	// A valid group post through the tool boundary records exactly one
	// delivered evidence record; a refused one records undelivered.
	if _, err := s.invoke("cv_talk", json.RawMessage(`{"to":"all","message":"standing up"}`)); err != nil {
		t.Fatal(err)
	}
	delivered, undelivered := 0, 0
	for _, js := range evidenceSummaries(t, sink, EvidenceMessage) {
		switch js.Outcome {
		case "delivered":
			delivered++
		case "undelivered":
			undelivered++
		}
	}
	if delivered != 1 || undelivered != 2 {
		t.Fatalf("one delivered and two undelivered message evidences expected, got delivered=%d undelivered=%d", delivered, undelivered)
	}
}

// The reserved "all" can never become a member ID: assignments and reviewer
// invitations refuse it at the tool boundary, and the shared ID validator
// rejects it before any member can be registered.
func TestReservedAllName(t *testing.T) {
	if p.ValidID("all") {
		t.Fatal("all must be a reserved member name")
	}
	tm, _ := groupTalkTeam()
	s := newSession(t.Context(), tm, tm.members["lead"], false)
	if _, err := s.invoke("cv_assign", json.RawMessage(`{"assignments":[{"id":"all","task":"t"}]}`)); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("cv_assign must refuse the reserved all name, got %v", err)
	}
	if _, err := s.invoke("cv_review", json.RawMessage(`{"reviewers":[{"id":"all"}]}`)); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("cv_review must refuse the reserved all name, got %v", err)
	}
}

// The shared group history stays bounded and reaches a member that joined
// after the posts in its first prompt.
func TestGroupHistoryBoundedForNewcomer(t *testing.T) {
	tm, _ := groupTalkTeam()
	for i := 0; i < groupLogMaxEntries+5; i++ {
		if err := tm.deliverGroup(t.Context(), "w1", "post number", nil); err != nil {
			t.Fatal(err)
		}
	}
	tm.mu.Lock()
	n := len(tm.groupLog)
	tm.mu.Unlock()
	if n != groupLogMaxEntries {
		t.Fatalf("group history must stay bounded at %d entries, got %d", groupLogMaxEntries, n)
	}

	// A newcomer's first prompt carries the recent group talk. The fake
	// model saves its stdin payload so the test reads the real prompt.
	root := t.TempDir()
	promptPath := filepath.Join(root, "prompt.md")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(bin, "fake")
	sh := "#!/bin/sh\ncat > " + promptPath + "\n"
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	newcomer := &member{id: "new", role: "worker", argv: []string{script}, wt: root}
	tm.mu.Lock()
	tm.members[newcomer.id] = newcomer
	tm.initGroupHistoryForNewcomerLocked(newcomer)
	tm.mu.Unlock()
	tm.dir = root
	tm.models = p.Models{TimeoutSeconds: 30}
	if _, err := tm.callTurn(t.Context(), newcomer, nil, "investigate", "", false, nil); err != nil {
		t.Fatalf("newcomer turn: %v", err)
	}
	body, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(body)
	if !strings.Contains(prompt, "# Group talk") {
		t.Fatal("newcomer prompt missing the group talk history section")
	}
	if strings.Count(prompt, "post number") != groupLogMaxEntries {
		t.Fatalf("newcomer prompt must show the bounded entries only: %d", strings.Count(prompt, "post number"))
	}
}

// A group @ to a delivered Worker starts a discussion-only answer: it never
// reopens the checkout, so the delegation stays closed and the member keeps
// the discussion toolset.
func TestGroupMentionDiscussesWithoutResume(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(root, "prompt.md")
	script := filepath.Join(bin, "fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+promptPath+"\necho discussed.\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tm, _ := groupTalkTeam()
	ctx := t.Context()
	tm.wctx = ctx
	tm.dir = root
	tm.models = p.Models{TimeoutSeconds: 30, MaxWorkers: 2}
	tm.members["w2"] = &member{id: "w2", role: "worker", argv: []string{script}, wt: root, deleg: 1}
	tm.res["w2"] = &workResult{summary: "done", err: nil}
	if err := tm.deliverGroup(ctx, "lead", "please clarify the retry semantics", []string{"w2"}); err != nil {
		t.Fatal(err)
	}
	// wait for the discussion round
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tm.mu.Lock()
		busy := tm.busy["w2"]
		tm.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tm.mu.Lock()
	busy := tm.busy["w2"]
	deleg := tm.members["w2"].deleg
	tm.mu.Unlock()
	if busy {
		t.Fatal("discussion answer never finished")
	}
	if deleg != 1 {
		t.Fatalf("group @ must never reopen the delegation: round %d", deleg)
	}
	body, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "This turn is for discussion only") {
		t.Fatal("the answer turn must be framed as discussion only")
	}
}

// A Lead blocked in cv_wait wakes for @lead only: a plain group post never
// ends the wait, an at-marked post does within the wait's own select.
func TestGroupTalkLeadWaitWakesOnlyOnAtLead(t *testing.T) {
	tm, _ := groupTalkTeam()
	tm.active = 1
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- tm.waitWorkers(ctx, false) }()
	if err := tm.deliverGroup(ctx, "w1", "FYI: renderer theme arg changed", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("plain group post ended the Lead's cv_wait")
	case <-time.After(50 * time.Millisecond):
	}
	if err := tm.deliverGroup(ctx, "w1", "lead, this needs your call", []string{"lead"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		// false: the wait ended because pending Lead input exists — @lead.
		if !leadInboxPending(tm.inbox["lead"]) {
			t.Fatal("the wait ended without pending Lead input")
		}
	case <-ctx.Done():
		t.Fatal("@lead did not wake the waiting Lead")
	}
	if !leadInboxPending(tm.inbox["lead"]) {
		t.Fatal("the at-marked post must be pending for the Lead")
	}
}

// The cv_talk schema exposes mentions as an optional string array so a
// native or wrapped model sends the right JSON type.
func TestCVTalkMentionsSchema(t *testing.T) {
	var talk *modeltools.Definition
	for _, d := range toolsFor("worker", false, false) {
		if d.Name == "cv_talk" {
			cp := d
			talk = &cp
		}
	}
	if talk == nil {
		t.Fatal("cv_talk definition missing")
	}
	var schema struct {
		Properties map[string]struct {
			Type  string `json:"type"`
			Items struct {
				Type string `json:"type"`
			} `json:"items"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(talk.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	m, ok := schema.Properties["mentions"]
	if !ok || m.Type != "array" || m.Items.Type != "string" {
		t.Fatalf("mentions must be an optional array of member ids: %s", talk.Schema)
	}
	for _, r := range schema.Required {
		if r == "mentions" {
			t.Fatal("mentions must stay optional")
		}
	}
}

// Duplicate mentions fold to one id in order: one event record and one
// inbox post, not a repeated @ relation.
func TestGroupMentionDuplicatesFold(t *testing.T) {
	tm, sink := groupTalkTeam()
	if err := tm.deliverGroup(t.Context(), "w1", "lead, one question", []string{"lead", "lead"}); err != nil {
		t.Fatal(err)
	}
	if n, _, mentions := countGroupEvents(sink); n != 1 || mentions != "lead" {
		t.Fatalf("one event with one mention expected, got %d mentions=%q", n, mentions)
	}
	in := tm.inbox["lead"]
	if len(in) != 1 || len(in[0].Mentions) != 1 || in[0].Mentions[0] != "lead" {
		t.Fatalf("duplicate mention stored: %+v", in)
	}
}

// A plain group post produces no native pending signal or inbox hint, pings
// no waiting adapter, and is not claimed as direct input; an @ mention does.
func TestGroupTalkNativePendingSignals(t *testing.T) {
	tm, _ := groupTalkTeam()
	m := tm.members["rev"]
	tm.inbox[m.id] = []msg{{From: "w1", Text: "plain group post", Group: true}}
	s := newSession(t.Context(), tm, m, false)
	select {
	case <-s.inputReady():
		t.Fatal("a waiting plain group post pinged the native session")
	default:
	}
	if s.observeTool(modeltools.ToolReport{Stage: "completed", Tool: "cv_team"}) {
		t.Fatal("a plain group post reported a pending inbox hint")
	}
	if id, _ := s.takeNativeInput(); id != 0 {
		s.releaseInput(id)
		t.Fatal("plain group post claimed as native direct input")
	}
	tm.mu.Lock()
	tm.inbox[m.id] = append(tm.inbox[m.id], msg{From: "w1", Text: "rev, please weigh in", Group: true, Mentions: []string{"rev"}})
	tm.mu.Unlock()
	if !s.observeTool(modeltools.ToolReport{Stage: "completed", Tool: "cv_team"}) {
		t.Fatal("an @ mention did not report a pending inbox hint")
	}
	id, body := s.takeNativeInput()
	if id == 0 || !strings.Contains(body, "[group all @rev]") {
		t.Fatalf("@ mention not claimed: id=%d %q", id, body)
	}
	s.confirmInput(id)
}

// A Lead group post is visible without becoming a formal follow-up: it
// never reserves the next worker round, never blocks delivery as pending
// work, and is not held back as a Lead private instruction during a peer
// discussion.
func TestGroupPostNeverBecomesLeadFollowup(t *testing.T) {
	t.Run("reserve follow and outstanding", func(t *testing.T) {
		tm, _ := groupTalkTeam()
		m := tm.members["w2"]
		m.deleg, m.stop = 1, func() {}
		tm.res["w2"] = &workResult{id: "w2", deleg: 1, err: errors.New("task failed")}
		tm.inbox["w2"] = []msg{{From: "lead", Text: "team-wide fyi", Group: true}}
		if tm.reserveFollowLocked(m) {
			t.Fatal("a Lead group post reopened a worker round")
		}
		if m.deleg != 1 {
			t.Fatalf("delegation advanced to %d", m.deleg)
		}
		if tm.outstanding() {
			t.Fatal("a Lead group post blocked delivery as pending work")
		}
	})
	t.Run("private follow-up still resumes", func(t *testing.T) {
		tm, _ := groupTalkTeam()
		m := tm.members["w2"]
		m.deleg, m.stop = 1, func() {}
		tm.inbox["w2"] = []msg{{From: "lead", Text: "next task"}}
		if !tm.reserveFollowLocked(m) || m.deleg != 2 || m.task != "next task" {
			t.Fatalf("private Lead follow-up lost: deleg=%d task=%q", m.deleg, m.task)
		}
	})
	t.Run("peer discussion drain keeps private lead input", func(t *testing.T) {
		tm, _ := groupTalkTeam()
		m := tm.members["w2"]
		m.discussionFrom = "w1"
		tm.inbox["w2"] = []msg{
			{From: "lead", Text: "group fyi", Group: true},
			{From: "lead", Text: "private task"},
		}
		got := tm.drain("w2")
		if len(got) != 1 || got[0].Text != "group fyi" {
			t.Fatalf("group post held back from discussion: %+v", got)
		}
		if rest := tm.inbox["w2"]; len(rest) != 1 || rest[0].Text != "private task" {
			t.Fatalf("private Lead input did not stay for the work round: %+v", rest)
		}
	})
}

// A mentioned idle Reviewer answers with a discussion-only turn; no
// delegation or handoff is involved.
func TestGroupMentionWakesIdleReviewerForDiscussion(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(root, "reviewer-prompt.md")
	script := filepath.Join(bin, "fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+promptPath+"\necho noted.\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tm, _ := groupTalkTeam()
	ctx := t.Context()
	tm.wctx = ctx
	tm.dir = root
	tm.models = p.Models{TimeoutSeconds: 30}
	tm.members["rev"] = &member{id: "rev", role: "reviewer", argv: []string{script}, wt: root}
	if err := tm.deliverGroup(ctx, "w1", "rev, is the retry path safe?", []string{"rev"}); err != nil {
		t.Fatal(err)
	}
	// The group @ wake runs its answer in the async goroutine; the script's
	// redirect creates the prompt file before the content lands, so wait
	// for the post text itself.
	deadline := time.Now().Add(8 * time.Second)
	for {
		b, err := os.ReadFile(promptPath)
		if err == nil && strings.Contains(string(b), "is the retry path safe?") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reviewer discussion prompt never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	body, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(body)
	if !strings.Contains(prompt, "[group all @rev]") || !strings.Contains(prompt, "This turn is for discussion only") {
		t.Fatalf("reviewer discussion prompt wrong:\n%s", prompt)
	}
	if tm.members["rev"].deleg != 0 {
		t.Fatal("reviewer discussion must not create a delegation")
	}
	// Join the async answer goroutine before returning: it keeps writing
	// evidence under tm.dir after the prompt file lands, and t.TempDir's
	// RemoveAll cleanup races with it (unlinkat: directory not empty).
	deadline = time.Now().Add(8 * time.Second)
	for {
		tm.mu.Lock()
		busy := tm.busy["rev"]
		tm.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reviewer discussion answer never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The shared history respects the byte bound as well as the entry bound,
// keeping the newest post bounded instead of dropping all history.
func TestGroupHistoryBoundsBytes(t *testing.T) {
	tm, _ := groupTalkTeam()
	long := "start-" + strings.Repeat("x", groupLogMaxBytes+500) + "-end"
	if err := tm.deliverGroup(t.Context(), "w1", long, nil); err != nil {
		t.Fatal(err)
	}
	tm.mu.Lock()
	hist := append([]msg(nil), tm.groupLog...)
	tm.mu.Unlock()
	if len(hist) != 1 || groupLogSize(hist) > groupLogMaxBytes {
		t.Fatalf("group history not bounded by bytes: entries=%d size=%d limit=%d", len(hist), groupLogSize(hist), groupLogMaxBytes)
	}
	if !strings.HasPrefix(hist[0].Text, "start-") || len(hist[0].Text) >= len(long) {
		t.Fatalf("newest bounded post lost its content: %q", hist[0].Text)
	}
}

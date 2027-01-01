package team

// Follow-up regressions for group talk (#947): mentions field presence and
// schema, one delivered/received record per group post at every read path,
// @lead's normal non-wait wake gate, reply-round enqueue-only boundary, and
// newcomer-only one-shot group history without inbox duplicates.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func groupJournalTeam(t *testing.T) (*team, *memSink) {
	t.Helper()
	tm, sink, _ := journalTeam(t)
	tm.members = map[string]*member{
		"lead": {id: "lead", role: "lead"},
		"w1":   {id: "w1", role: "worker"},
		"w2":   {id: "w2", role: "worker"},
		"rev":  {id: "rev", role: "reviewer"},
	}
	tm.inbox = map[string][]msg{}
	tm.busy = map[string]bool{}
	tm.res = map[string]*workResult{}
	tm.wake = make(chan struct{}, 1)
	tm.launch = &durableJournal{t: tm}
	return tm, sink
}

func countEventsMatching(sink *memSink, kind, to, text string) int {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	n := 0
	for _, e := range sink.events {
		if e.Kind != kind {
			continue
		}
		if to != "" && e.To != to {
			continue
		}
		if text != "" && e.Text != text {
			continue
		}
		n++
	}
	return n
}

func countGroupMessageEvents(sink *memSink, to, mentions string) int {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	n := 0
	for _, e := range sink.events {
		if e.Kind != "message" || e.To != to {
			continue
		}
		if mentions != "" && strings.Join(e.Mentions, ",") != mentions {
			continue
		}
		n++
	}
	return n
}

func messageEvidenceOutcomes(t *testing.T, sink *memSink) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, js := range evidenceSummaries(t, sink, EvidenceMessage) {
		out[js.Outcome]++
	}
	return out
}

func promptScript(t *testing.T, root, name string) ([]string, string) {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(root, name+".prompt.md")
	script := filepath.Join(bin, name)
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+prompt+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}, prompt
}

// countingScript writes each stdin prompt to root/<name>.in-<n>.md and
// counts turns in root/<name>.n.
func countingScript(t *testing.T, root, name string) ([]string, func() int, func(int) string) {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, name)
	script := filepath.Join(bin, name)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$d.n" || exit 21
cat > "$d.in-$n.md"
echo "Completed the request"
`, base)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	turns := func() int {
		b, err := os.ReadFile(base + ".n")
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	prompt := func(n int) string {
		b, err := os.ReadFile(fmt.Sprintf("%s.in-%d.md", base, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return []string{script}, turns, prompt
}

// A private message carrying the mentions field is refused even when the
// field is [] or null; a group post accepts omitted or [] but explicit null,
// non-array values and null or non-string elements are rejected as schema
// violations before anything is queued or recorded as delivered.
func TestTalkMentionsFieldPresenceAndSchema(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	s := newSession(t.Context(), tm, tm.members["w1"], false)
	rejects := []string{
		`{"to":"lead","message":"p","mentions":[]}`,
		`{"to":"lead","message":"p","mentions":null}`,
		`{"to":"lead","message":"p","mentions":["rev"]}`,
		`{"to":"lead","message":"p","mentions":"rev"}`,
		`{"to":"all","message":"g","mentions":null}`,
		`{"to":"all","message":"g","mentions":["rev",null]}`,
		`{"to":"all","message":"g","mentions":["rev",1]}`,
		`{"to":"all","message":"g","mentions":{}}`,
	}
	for _, args := range rejects {
		if _, err := s.invoke("cv_talk", json.RawMessage(args)); err == nil {
			t.Fatalf("cv_talk %s must be refused", args)
		} else if !strings.Contains(err.Error(), "mentions") {
			t.Fatalf("cv_talk %s refusal must name mentions: %v", args, err)
		}
	}
	for id, in := range tm.inbox {
		if len(in) != 0 {
			t.Fatalf("refused call queued to %s: %+v", id, in)
		}
	}
	if n := countEventsMatching(sink, "message", "", ""); n != 0 {
		t.Fatalf("refused calls recorded %d message events", n)
	}
	if n := len(evidenceSummaries(t, sink, EvidenceMessage)); n != 0 {
		t.Fatalf("refused calls recorded %d message evidence records", n)
	}

	for _, args := range []string{
		`{"to":"all","message":"group one"}`,
		`{"to":"all","message":"group two","mentions":[]}`,
	} {
		if _, err := s.invoke("cv_talk", json.RawMessage(args)); err != nil {
			t.Fatalf("cv_talk %s: %v", args, err)
		}
	}
	if n := countGroupMessageEvents(sink, "all", ""); n != 2 {
		t.Fatalf("two group message events expected, got %d", n)
	}
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == "message" && e.To == "all" && len(e.Mentions) != 0 {
			sink.mu.Unlock()
			t.Fatalf("omitted or [] mentions must stay empty: %+v", e)
		}
	}
	sink.mu.Unlock()
	outcomes := messageEvidenceOutcomes(t, sink)
	if outcomes["delivered"] != 2 || outcomes["undelivered"] != 0 || outcomes["received"] != 0 {
		t.Fatalf("two delivered message records expected, got %+v", outcomes)
	}
	for _, id := range []string{"lead", "w2", "rev"} {
		if n := len(tm.inbox[id]); n != 2 {
			t.Fatalf("%s must see both group posts: %d", id, n)
		}
	}
}

// One real send followed by multiple recipients reading and confirming the
// group post keeps exactly one message event and one delivered evidence
// record; private chat still records its own received event and evidence.
func TestGroupReceiptEvidenceSingleAcrossEntrypoints(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	sender := newSession(t.Context(), tm, tm.members["w1"], false)
	if _, err := sender.invoke("cv_talk", json.RawMessage(`{"to":"all","message":"broadcast"}`)); err != nil {
		t.Fatal(err)
	}
	checkGroupOnly := func(step string) {
		t.Helper()
		outcomes := messageEvidenceOutcomes(t, sink)
		if outcomes["delivered"] != 1 || outcomes["received"] != 0 || outcomes["undelivered"] != 0 {
			t.Fatalf("%s: group evidence counts wrong: %+v", step, outcomes)
		}
		if n := countGroupMessageEvents(sink, "all", ""); n != 1 {
			t.Fatalf("%s: exactly one group message event expected, got %d", step, n)
		}
		if n := countEventsMatching(sink, "received", "", ""); n != 0 {
			t.Fatalf("%s: group reads must not add received events, got %d", step, n)
		}
	}
	checkGroupOnly("after send")
	for _, id := range []string{"w2", "rev", "lead"} {
		rs := newSession(t.Context(), tm, tm.members[id], false)
		out, err := rs.invoke("cv_inbox", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("%s cv_inbox: %v", id, err)
		}
		if !strings.Contains(out, "[group all]") || !strings.Contains(out, "broadcast") {
			t.Fatalf("%s lost the marked group post: %q", id, out)
		}
		checkGroupOnly("after " + id + " confirms")
	}
	// Private chat keeps its own received log and evidence record.
	if _, err := sender.invoke("cv_talk", json.RawMessage(`{"to":"w2","message":"private note"}`)); err != nil {
		t.Fatal(err)
	}
	rs := newSession(t.Context(), tm, tm.members["w2"], false)
	if out, err := rs.invoke("cv_inbox", json.RawMessage(`{}`)); err != nil || !strings.Contains(out, "private note") {
		t.Fatalf("private inbox: %q %v", out, err)
	}
	outcomes := messageEvidenceOutcomes(t, sink)
	if outcomes["delivered"] != 2 || outcomes["received"] != 1 || outcomes["undelivered"] != 0 {
		t.Fatalf("private receipt must keep one received record: %+v", outcomes)
	}
	if n := countGroupMessageEvents(sink, "all", ""); n != 1 {
		t.Fatalf("private chat must not add a group message event: %d", n)
	}
	if n := countEventsMatching(sink, "received", "w1", "private note"); n != 1 {
		t.Fatalf("private receipt event expected once, got %d", n)
	}
}

// The callTurn first-round input path also confirms initial inbox messages:
// group posts add no per-recipient received record there either, while a
// private initial inbox message keeps its received evidence and event.
func TestCallTurnInitialGroupReceiptNoEvidence(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	sender := newSession(t.Context(), tm, tm.members["w1"], false)
	if _, err := sender.invoke("cv_talk", json.RawMessage(`{"to":"all","message":"first round broadcast"}`)); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	argv, prompt := promptScript(t, root, "w2")
	w2 := tm.members["w2"]
	w2.argv, w2.wt = argv, root
	tm.dir = root
	tm.models = p.Models{TimeoutSeconds: 30}
	inbox := tm.drain("w2")
	if _, err := tm.callTurn(t.Context(), w2, inbox, "task", "", false, nil); err != nil {
		t.Fatalf("callTurn group initial: %v", err)
	}
	body, err := os.ReadFile(prompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "[group all]") || !strings.Contains(string(body), "first round broadcast") {
		t.Fatalf("initial group post missing from first prompt:\n%s", body)
	}
	outcomes := messageEvidenceOutcomes(t, sink)
	if outcomes["delivered"] != 1 || outcomes["received"] != 0 || outcomes["undelivered"] != 0 {
		t.Fatalf("callTurn initial group input added evidence: %+v", outcomes)
	}
	if n := countEventsMatching(sink, "received", "", ""); n != 0 {
		t.Fatalf("callTurn initial group input added received events: %d", n)
	}

	_ = tm.drain("w2") // drop the empty-turn system note before the private send
	if _, err := sender.invoke("cv_talk", json.RawMessage(`{"to":"w2","message":"private initial"}`)); err != nil {
		t.Fatal(err)
	}
	private := tm.drain("w2")
	if _, err := tm.callTurn(t.Context(), w2, private, "task", "", false, nil); err != nil {
		t.Fatalf("callTurn private initial: %v", err)
	}
	outcomes = messageEvidenceOutcomes(t, sink)
	if outcomes["delivered"] != 2 || outcomes["received"] != 1 || outcomes["undelivered"] != 0 {
		t.Fatalf("callTurn private initial lost its received record: %+v", outcomes)
	}
	if n := countEventsMatching(sink, "received", "w1", "private initial"); n != 1 {
		t.Fatalf("callTurn private initial received event expected once, got %d", n)
	}
}

// A synthetic system note enters the prompt but is not a received peer
// message: it must not emit a message evidence record whose background
// original archive writes could land after the member's later events.
func TestInitialSystemNoteEmitsNoReceivedEvidence(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	w2 := tm.members["w2"]
	s := newSession(t.Context(), tm, w2, false)
	s.emitReceivedEvidence([]msg{{From: "system", Text: "capability context"}})
	if n := len(evidenceSummaries(t, sink, EvidenceMessage)); n != 0 {
		t.Fatalf("system note emitted received evidence: %d", n)
	}
	if n := countEventsMatching(sink, "received", "", ""); n != 0 {
		t.Fatalf("system note emitted received event: %d", n)
	}
	// A real private message keeps its receipt record and evidence.
	s.emitReceivedEvidence([]msg{{From: "lead", Text: "private note"}})
	if outcomes := messageEvidenceOutcomes(t, sink); outcomes["received"] != 1 {
		t.Fatalf("private message evidence lost: %+v", outcomes)
	}
}

// @lead outside cv_wait uses the existing Lead gate: a running reviewer can
// wake an idle Lead for a discussion-only reply, while a Worker's @lead does
// not wake that Lead before the next formal turn.
func TestGroupMentionLeadWakePathAndGate(t *testing.T) {
	tm, _ := groupJournalTeam(t)
	root := t.TempDir()
	argv, turns, prompt := countingScript(t, root, "lead")
	lead := tm.members["lead"]
	lead.argv, lead.wt = argv, root
	tm.dir = root
	tm.wctx = t.Context()
	tm.models = p.Models{TimeoutSeconds: 30}
	// A formal reviewer is running while the Lead waits idle for the review.
	tm.busy["rev"] = true
	if err := tm.deliverGroup(t.Context(), "rev", "review question for lead", []string{"lead"}); err != nil {
		t.Fatal(err)
	}
	// The group @ wake is asynchronous: the Lead's discussion reply turn
	// starts in its own cancelable goroutine. The script counts the turn
	// before saving the prompt, so wait for the prompt content itself.
	waitForTeam(t, "lead discussion prompt", func() bool {
		b, err := os.ReadFile(filepath.Join(root, "lead.in-1.md"))
		return err == nil && strings.Contains(string(b), "review question for lead")
	})
	if got := turns(); got != 1 {
		t.Fatalf("reviewer @lead must wake an idle Lead for one discussion reply, got %d turns", got)
	}
	body := prompt(1)
	if !strings.Contains(body, "[group all @lead]") || !strings.Contains(body, "review question for lead") {
		t.Fatalf("Lead discussion prompt lost the group post:\n%s", body)
	}
	if !strings.Contains(body, "This turn is for discussion only") {
		t.Fatalf("reviewer @lead must stay discussion-only:\n%s", body)
	}
	waitForTeam(t, "lead busy release", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return !tm.busy["lead"]
	})
	tm.mu.Lock()
	busy := tm.busy["lead"]
	tm.mu.Unlock()
	if busy {
		t.Fatal("Lead discussion reply did not release busy")
	}
	if err := tm.deliverGroup(t.Context(), "w1", "worker note for lead", []string{"lead"}); err != nil {
		t.Fatal(err)
	}
	if got := turns(); got != 1 {
		t.Fatalf("worker @lead outside cv_wait must not wake the Lead, got %d turns", got)
	}
	if strings.Contains(prompt(1), "worker note for lead") {
		t.Fatal("worker @lead skipped the Lead decision gate")
	}
}

// A group @ from a reply round only enqueues (the private reply boundary):
// it never starts a nested answer turn, while the same mention from a normal
// turn still wakes the mentioned member precisely.
// A reply-round group @ keeps the full group semantics: the post lands for
// everyone, exactly one event and one delivered evidence record exist, and
// the mentioned idle member still enters a pure discussion answer —
// asynchronously, so it never nests inside the sender's held turn, never
// re-enters the same session, and is not blocked by the sender's own slot.
// A busy member is not woken again, and an illegal mention is refused even
// in a reply round.
func TestReplyGroupMentionWakesIdleMemberForDiscussion(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	root := t.TempDir()
	argv, turns, _ := countingScript(t, root, "rev")
	rev := tm.members["rev"]
	rev.argv, rev.wt = argv, root
	tm.dir = root
	tm.wctx = t.Context()
	tm.models = p.Models{TimeoutSeconds: 30}
	// The sender is in a reply round: its turn is busy and holds a slot.
	tm.busy["w1"] = true
	tm.active = 1
	reply := newSession(t.Context(), tm, tm.members["w1"], true)
	out, err := reply.invoke("cv_talk", json.RawMessage(`{"to":"all","message":"reply ping","mentions":["rev"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Message sent") {
		t.Fatalf("reply group @ must return to the sender, got %q", out)
	}
	// The mentioned idle reviewer enters one discussion-only answer turn,
	// started outside the sender's tool call. The script counts the turn
	// before saving the prompt, so wait for the prompt content itself.
	waitForTeam(t, "reviewer discussion prompt", func() bool {
		b, err := os.ReadFile(filepath.Join(root, "rev.in-1.md"))
		return err == nil && strings.Contains(string(b), "reply ping")
	})
	body, err := os.ReadFile(filepath.Join(root, "rev.in-1.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "This turn is for discussion only") {
		t.Fatalf("reviewer discussion prompt lost the discussion-only frame:\n%s", body)
	}
	waitForTeam(t, "reviewer busy release", func() bool {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		return !tm.busy["rev"]
	})
	tm.mu.Lock()
	revInbox := len(tm.inbox["rev"])
	tm.mu.Unlock()
	// The answer turn drains the mentioned member's inbox as direct input,
	// so the prompt above is the delivery proof.
	if revInbox > 1 {
		t.Fatalf("reply group @ must enqueue the post once: inbox=%d", revInbox)
	}
	if n := countGroupMessageEvents(sink, "all", "rev"); n != 1 {
		t.Fatalf("one group event expected from reply post, got %d", n)
	}
	if outcomes := messageEvidenceOutcomes(t, sink); outcomes["delivered"] != 1 || outcomes["undelivered"] != 0 {
		t.Fatalf("reply group post evidence wrong: %+v", outcomes)
	}

	// A mentioned member already running is not woken again: the post stays
	// queued for its next claim instead of nesting into its live turn.
	tm.mu.Lock()
	tm.busy["rev"] = true
	tm.mu.Unlock()
	if err := tm.deliverGroup(t.Context(), "w2", "second ping", []string{"rev"}); err != nil {
		t.Fatal(err)
	}
	if got := turns(); got != 1 {
		t.Fatalf("busy reviewer must not be woken again, got %d turns", got)
	}

	// A stopped mentioned target is refused in a reply round too, with no
	// delivered record.
	before := countGroupMessageEvents(sink, "all", "w2")
	tm.members["w2"].stopped = true
	reply2 := newSession(t.Context(), tm, tm.members["w1"], true)
	if _, err := reply2.invoke("cv_talk", json.RawMessage(`{"to":"all","message":"x","mentions":["w2"]}`)); err == nil {
		t.Fatal("reply round must refuse a stopped mention")
	}
	if got := countGroupMessageEvents(sink, "all", "w2"); got != before {
		t.Fatalf("refused reply mention recorded %d events", got-before)
	}
}

// An empty group post carrying an illegal mention is refused atomically:
// the tool boundary refuses the empty message before any delivery or
// evidence, and the delivery layer validates mentions even when the text is
// empty, so no direct path can report an empty post as sent. A private
// message keeps its boundary behavior.
func TestGroupEmptyPostWithIllegalMentionsRefused(t *testing.T) {
	tm, sink := groupJournalTeam(t)
	root := t.TempDir()
	tm.dir = root
	tm.wctx = t.Context()
	tm.members["w2"].stopped = true
	s := newSession(t.Context(), tm, tm.members["w1"], false)
	for _, args := range []string{
		`{"to":"all","message":"","mentions":["ghost"]}`,
		`{"to":"all","message":"","mentions":["all"]}`,
		`{"to":"all","message":"","mentions":["w1"]}`,
		`{"to":"all","message":"","mentions":["w2"]}`,
	} {
		if _, err := s.invoke("cv_talk", json.RawMessage(args)); err == nil {
			t.Fatalf("empty group post with illegal mentions must be refused: %s", args)
		}
	}
	// A boundary refusal writes neither events nor evidence records.
	tm.mu.Lock()
	queued := len(tm.inbox["rev"]) + len(tm.inbox["lead"]) + len(tm.groupLog)
	tm.mu.Unlock()
	if queued != 0 {
		t.Fatalf("refused empty post queued something: inbox/history=%d", queued)
	}
	if n := countEventsMatching(sink, "message", "all", ""); n != 0 {
		t.Fatalf("refused empty post recorded %d events", n)
	}
	if outcomes := messageEvidenceOutcomes(t, sink); len(outcomes) != 0 {
		t.Fatalf("refused empty post must carry no evidence record: %+v", outcomes)
	}
	// The delivery layer itself refuses an empty post with illegal mentions
	// before anything is queued or logged, and queues nothing when clean.
	for _, mentions := range [][]string{{"ghost"}, {"all"}, {"w1"}, {"w2"}} {
		if err := tm.deliverGroup(t.Context(), "w1", "", mentions); err == nil {
			t.Fatalf("deliverGroup must refuse empty text with mentions %v", mentions)
		}
	}
	if err := tm.deliverGroup(t.Context(), "w1", "", nil); err != nil {
		t.Fatalf("empty mention-free group post must stay a no-op, got %v", err)
	}
	tm.mu.Lock()
	queued = len(tm.inbox["rev"]) + len(tm.inbox["lead"]) + len(tm.groupLog)
	tm.mu.Unlock()
	if queued != 0 {
		t.Fatalf("empty post must queue nothing, got %d", queued)
	}
	if n := countEventsMatching(sink, "message", "all", ""); n != 0 {
		t.Fatalf("empty post recorded %d events", n)
	}
}

// Group history reaches a genuinely new Worker/Reviewer once in its first
// prompt. Existing members (including the sender) get no history section,
// post-join posts stay only in the inbox, and a pre-registered reserved
// reviewer inbox entry is not repeated in the history section.
func TestGroupHistoryNewcomerFirstPromptNoDuplicates(t *testing.T) {
	tm, _ := groupTalkTeam()
	root := t.TempDir()
	tm.dir = root
	tm.models = p.Models{TimeoutSeconds: 30}
	ctx := t.Context()
	for _, text := range []string{"old one", "old two"} {
		if err := tm.deliverGroup(ctx, "w1", text, nil); err != nil {
			t.Fatal(err)
		}
	}

	// New worker joining after the old posts sees them in Group talk once.
	w3 := &member{id: "w3", role: "worker", wt: root}
	argv3, prompt3 := promptScript(t, root, "w3")
	w3.argv = argv3
	tm.mu.Lock()
	tm.members["w3"] = w3
	tm.initGroupHistoryForNewcomerLocked(w3)
	tm.mu.Unlock()
	if _, err := tm.callTurn(ctx, w3, nil, "first task", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(prompt3)
	if err != nil {
		t.Fatal(err)
	}
	first := string(body)
	if !strings.Contains(first, "# Group talk") || strings.Count(first, "old one") != 1 || strings.Count(first, "old two") != 1 {
		t.Fatalf("newcomer first prompt history wrong:\n%s", first)
	}
	if _, err := tm.callTurn(ctx, w3, nil, "second task", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(prompt3)
	if err != nil {
		t.Fatal(err)
	}
	second := string(body)
	if strings.Contains(second, "# Group talk") || strings.Contains(second, "old one") || strings.Contains(second, "old two") {
		t.Fatalf("newcomer history repeated on a later turn:\n%s", second)
	}

	// A queued/new member registered before a later post gets old history and
	// the new post in its inbox exactly once each.
	w4 := &member{id: "w4", role: "worker", wt: root}
	argv4, prompt4 := promptScript(t, root, "w4")
	w4.argv = argv4
	tm.mu.Lock()
	tm.members["w4"] = w4
	tm.initGroupHistoryForNewcomerLocked(w4)
	tm.mu.Unlock()
	if err := tm.deliverGroup(ctx, "w1", "after join", nil); err != nil {
		t.Fatal(err)
	}
	inbox4 := tm.drain("w4")
	if _, err := tm.callTurn(ctx, w4, inbox4, "queued task", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(prompt4)
	if err != nil {
		t.Fatal(err)
	}
	queued := string(body)
	if strings.Count(queued, "old one") != 1 || strings.Count(queued, "old two") != 1 || strings.Count(queued, "after join") != 1 {
		t.Fatalf("queued newcomer saw a duplicate or missing post:\n%s", queued)
	}

	// Existing member and sender: no history section; existing member sees
	// its inbox post once.
	w2 := tm.members["w2"]
	argv2, prompt2 := promptScript(t, root, "w2")
	w2.argv, w2.wt = argv2, root
	inbox2 := tm.drain("w2")
	if _, err := tm.callTurn(ctx, w2, inbox2, "existing task", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(prompt2)
	if err != nil {
		t.Fatal(err)
	}
	existing := string(body)
	if strings.Contains(existing, "# Group talk") || strings.Count(existing, "old one") != 1 || strings.Count(existing, "after join") != 1 {
		t.Fatalf("existing member prompt repeated group history:\n%s", existing)
	}
	w1 := tm.members["w1"]
	argv1, prompt1 := promptScript(t, root, "w1")
	w1.argv, w1.wt = argv1, root
	if _, err := tm.callTurn(ctx, w1, nil, "sender task", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(prompt1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "# Group talk") || strings.Contains(string(body), "old one") {
		t.Fatalf("sender saw group history:\n%s", body)
	}

	// Default reserved reviewer already had pre-registration posts queued in
	// its inbox; registering it must not repeat them in Group talk.
	rev := &member{id: "review", role: "reviewer", wt: root}
	argvR, promptR := promptScript(t, root, "review")
	rev.argv = argvR
	tm.mu.Lock()
	tm.members[rev.id] = rev
	tm.initGroupHistoryForNewcomerLocked(rev)
	tm.mu.Unlock()
	inboxR := tm.drain("review")
	if _, err := tm.callTurn(ctx, rev, inboxR, "review brief", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(promptR)
	if err != nil {
		t.Fatal(err)
	}
	reserved := string(body)
	if strings.Contains(reserved, "# Group talk") || strings.Count(reserved, "old one") != 1 || strings.Count(reserved, "after join") != 1 {
		t.Fatalf("reserved reviewer prompt duplicated its inbox posts:\n%s", reserved)
	}

	// A genuinely invited fresh reviewer sees the bounded history once.
	rv := &member{id: "rev1", role: "reviewer", wt: root}
	argvRV, promptRV := promptScript(t, root, "rev1")
	rv.argv = argvRV
	tm.mu.Lock()
	tm.members[rv.id] = rv
	tm.initGroupHistoryForNewcomerLocked(rv)
	tm.mu.Unlock()
	if _, err := tm.callTurn(ctx, rv, nil, "invited brief", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(promptRV)
	if err != nil {
		t.Fatal(err)
	}
	invited := string(body)
	if !strings.Contains(invited, "# Group talk") || strings.Count(invited, "old one") != 1 || strings.Count(invited, "after join") != 1 {
		t.Fatalf("fresh invited reviewer history wrong:\n%s", invited)
	}
	if _, err := tm.callTurn(ctx, rv, nil, "next round", "", false, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(promptRV)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "# Group talk") {
		t.Fatalf("fresh reviewer history repeated:\n%s", body)
	}
}

// End-to-end check of @lead during a real formal review: the Lead is idle
// waiting for the reviewer, the reviewer's group @lead wakes a discussion-only
// Lead reply through the normal path, its answer reaches the reviewer before
// the approval, and the Lead decision gate still publishes only the formal
// reviewer conclusion.
func TestGroupAtLeadDuringFormalReview(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "group-at-lead-digest"
	j.Branch = "clickvibe/group-at-lead"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_talk","arguments":{"to":"all","message":"pre-review shared context"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev1"}],"summary":"ask lead before judging"}}`,
		`{"name":"cv_talk","arguments":{"to":"rev1","message":"lead answered during review"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	revScript := filepath.Join(bin, "rev1")
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$d.n" || exit 21
cat > "$d.in-$n.md"
if [ "$n" = 1 ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"all","message":"formal reviewer asks lead","mentions":["lead"]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  # The @lead discussion reply runs in its own async goroutine now: wait
  # (bounded) for the Lead's answer turn to run its cv_talk before approving.
  for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
    [ -f %q ] && break
    sleep 0.5
  done
  sleep 1
else
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"reviewed after lead answer"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo "Completed the tool request"
`, filepath.Join(bin, "rev1.lines"), filepath.Join(bin, "lead.lines.in-4.md"))
	if err := os.WriteFile(revScript, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: []string{revScript}, TimeoutSeconds: 30}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" || r.Review.Member != "rev1" || len(publishes(&sink.memSink)) != 1 {
		t.Fatalf("formal review approval must still publish: %+v %v", r, sink.kinds())
	}
	leadPrompt := promptOf(t, bin, "lead", 4)
	if !strings.Contains(leadPrompt, "This turn is for discussion only") || !strings.Contains(leadPrompt, "[group all @lead]") || !strings.Contains(leadPrompt, "formal reviewer asks lead") {
		t.Fatalf("Lead idle during review did not get the discussion-only @lead turn:\n%s", leadPrompt)
	}
	revFirst := promptOf(t, bin, "rev1", 1)
	if !strings.Contains(revFirst, "# Group talk") || strings.Count(revFirst, "pre-review shared context") != 1 {
		t.Fatalf("newly invited reviewer first prompt must carry bounded history once:\n%s", revFirst)
	}
	revPrompt := promptOf(t, bin, "rev1", 2)
	if !strings.Contains(revPrompt, "lead answered during review") || strings.Contains(revPrompt, "# Group talk") {
		t.Fatalf("Lead's discussion answer did not reach the formal reviewer before approval without repeating history:\n%s", revPrompt)
	}
}

// End-to-end check that a Worker registered by cv_assign after a group post
// reads the bounded history once in its first prompt while the existing
// sender Worker never gains a history section.
func TestGroupHistoryNewWorkerFromAssign(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/group-assign"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"announce interface"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"use interface"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := filepath.Join(bin, "worker")
	sh := fmt.Sprintf(`#!/bin/sh
tmp=%q
cat > "$tmp" || exit 21
id=$(sed -n '1s/^Agent: //p' "$tmp")
[ -n "$id" ] || exit 22
nfile=%q
nfile="$nfile.$id.n"
n=$(cat "$nfile" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$nfile" || exit 21
cat "$tmp" > "%s/$id.lines.in-$n.md" || exit 21
if [ "$id" = "w1" ]; then
  echo x > f.txt
  if [ "$n" = "1" ]; then
    data='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"all","message":"shared interface is ready"}}}'
  else
    data='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"announced and changed"}}}'
  fi
else
  echo y > g.txt
  data='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"used the interface"}}}'
fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$data" "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "Completed the tool request"
`, filepath.Join(bin, "worker.tmp"), filepath.Join(bin, "worker.count"), bin)
	if err := os.WriteFile(worker, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: []string{worker}, Reviewer: reviewer, TimeoutSeconds: 30}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("expected ready result: %+v", r)
	}
	w2First := promptOf(t, bin, "w2", 1)
	if !strings.Contains(w2First, "# Group talk") || strings.Count(w2First, "shared interface is ready") != 1 {
		t.Fatalf("assigned newcomer first prompt must show history once:\n%s", w2First)
	}
	w1Second := promptOf(t, bin, "w1", 2)
	if strings.Contains(w1Second, "# Group talk") || strings.Contains(w1Second, "# Inbox") {
		t.Fatalf("existing sender Worker got repeated group history or its own inbox copy:\n%s", w1Second)
	}
}

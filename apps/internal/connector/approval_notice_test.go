package connector

// The Feishu side of #783: an approval notice owed by the Server travels as
// a state announcement bound to a stable notification identifier (the
// RequestID). The hub delivers the ordinary topic reply, the approval action
// card and the approver @ round under persisted per-part outbound claims,
// and reports one three-class NoticeReceipt: confirmed settles the Server's
// armed identifier, not_sent names exactly the missing part a replay
// re-delivers, and unknown is the fail-safe that never re-@s.

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// approvalSetup binds one original topic over a persistent store and
// registers both the ordinary and the receipt-bearing notify paths on the
// desk, exactly as newFeishuHub wires a real Server.
type approvalDesk struct {
	*mockDesk
	send     func(protocol.Item, protocol.Comment)
	approval func(protocol.Item, protocol.Comment) protocol.NoticeReceipt
}

func (d *approvalDesk) OnIssueMessage(fn func(protocol.Item, protocol.Comment)) { d.send = fn }

func (d *approvalDesk) OnApprovalNotice(fn func(protocol.Item, protocol.Comment) protocol.NoticeReceipt) {
	d.approval = fn
}

// approverTail completes a well-formed Feishu open_id the mention renderer
// accepts (ou_ + 32 alphanumerics).
const approverTail = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func approvalSetup(t *testing.T, dir string) (*approvalDesk, *fakeFeishu, *Engine, *feishuHub) {
	t.Helper()
	f := newFakeFeishu("secret-appr")
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		AppID: "test", AppSecret: f.secret, VerificationToken: "token",
		BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo",
		Approvers: []string{"ou_" + approverTail}}}
	d := &approvalDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	c.Auto = true
	c.IssueID = "7"
	hub := newFeishuHub(e, cfg.Feishu)
	if d.approval == nil {
		t.Fatal("the receipt-bearing approval-notice subscription is not wired")
	}
	return d, f, e, hub
}

func approvalItem() protocol.Item {
	return protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7", Title: "修复审批"},
		Status: "approval", PR: protocol.PR{Head: "cand1", Base: "b1"}}
}

// approvalNoTextReply fails when a duplicate plain text reply arrives; the
// replies channel also mirrors interactive cards, which carry their own
// assertions, so those are ignored here.
func approvalNoTextReply(t *testing.T, f *fakeFeishu) {
	t.Helper()
	select {
	case r := <-f.replies:
		if r.kind != "interactive" {
			t.Fatalf("an unexpected duplicate reply landed: %+v", r)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func approvalNotice(id string) protocol.Comment {
	return protocol.Comment{Role: "server", Text: "等待批准合并", RequestID: id, At: time.Now().UTC()}
}

// The first delivery of an owed approval notice sends the topic reply, the
// approval action card mentioning the approver, and reports confirmed. A
// replay of the same identifier — repeated reconciliation or a restart over
// the same persisted state — resends nothing and still reports confirmed,
// so the Server settles its armed identifier exactly once.
func TestApprovalNoticeDeliversCardOnceAndSettles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, _, _ := approvalSetup(t, dir)
	it, cm := approvalItem(), approvalNotice("approval:cand1")

	rc := d.approval(it, cm)
	if rc.Notice != "approval:cand1" || rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("first delivery receipt: %+v", rc)
	}
	rep := f.waitReply(t)
	if rep.rootID != "original" || !strings.Contains(rep.text, "等待批准合并") {
		t.Fatalf("reply: %+v", rep)
	}
	card := f.waitCard(t)
	if card.rootID != "original" || !strings.Contains(card.content, "ou_"+approverTail) {
		t.Fatalf("approval card must land on the original topic and @ the approver: %+v", card)
	}

	// Repeated reconciliation in the same process.
	if rc := d.approval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("replay receipt: %+v", rc)
	}
	// A restarted hub over the same persisted state sees the same replay.
	d2, f2, _, _ := approvalSetup(t, dir)
	if rc := d2.approval(approvalItem(), approvalNotice("approval:cand1")); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("restart replay receipt: %+v", rc)
	}
	approvalNoTextReply(t, f)
	approvalNoTextReply(t, f2)
	select {
	case c := <-f.cards:
		t.Fatalf("a duplicate approval card landed: %+v", c)
	case c := <-f2.cards:
		t.Fatalf("a duplicate approval card landed after restart: %+v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

// The topic reply succeeded but the card part is missing: the replayed
// notice re-delivers exactly the missing card — with its approver @ — and
// never duplicates the confirmed reply. The prior pass is represented by
// the persisted confirmed reply claim the first delivery left; the
// transport classifies every provider-side answer as unknown, so a
// definite card refusal (a missing send target, refused before any
// platform write) is additionally proven to release only the card claim,
// which is what turns "missing" into a retry on the next reconciliation.
func TestApprovalNoticeCardDefiniteFailureResendsOnlyCard(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, e, hub := approvalSetup(t, dir)
	it, cm := approvalItem(), approvalNotice("approval:cand2")

	// Seed the confirmed reply claim of a prior pass whose card never went
	// out, then replay the same notice.
	e.mu.Lock()
	e.st.st.Events[fsDedupOut+"server/original/"+cm.RequestID+"/0"] = eventRecord{At: e.st.now()}
	err := e.st.save()
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if rc := d.approval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("replay receipt: %+v", rc)
	}
	card := f.waitCard(t)
	if !strings.Contains(card.content, "ou_"+approverTail) {
		t.Fatalf("resent card must carry the approver @: %+v", card)
	}
	// Exactly one text reply in total: the succeeded part is never re-sent.
	approvalNoTextReply(t, f)

	// A definite refusal of the card part — the send target is missing and
	// the refusal happens before any platform write — reports not_sent and
	// releases only the card claim, so the next reconciliation retries it.
	tr := &noticeTrack{s: protocol.ReceiptConfirmed}
	refused := approvalNotice("approval:cand2-refused")
	e.mu.Lock()
	e.st.st.Events[fsDedupOut+"server/original/"+refused.RequestID+"/0"] = eventRecord{At: e.st.now()}
	e.st.save()
	e.mu.Unlock()
	hub.actionsTracked(t.Context(), "", refused.RequestID, it, refused.At, tr)
	if tr.s != protocol.ReceiptNotSent {
		t.Fatalf("definite card refusal receipt: %+v", tr.s)
	}
	e.mu.Lock()
	_, replyKept := e.st.st.Events[fsDedupOut+"server/original/"+refused.RequestID+"/0"]
	_, cardClaim := e.st.st.Events[fsDedupOut+"card/original/"+refused.RequestID]
	e.mu.Unlock()
	if !replyKept {
		t.Fatal("the confirmed reply claim must stay")
	}
	if cardClaim {
		t.Fatal("the definitely-refused card claim must be released for resend")
	}
}

// A card whose outcome is unknown — it landed and the response was lost —
// keeps the fail-safe: the receipt is unknown, the claim and the attention
// round stay, and no replay ever resends the part or re-@s the approver.
func TestApprovalNoticeUnknownOutcomeNeverReMentions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, f, e, _ := approvalSetup(t, dir)
	f.setDropCard(true)
	if rc := d.approval(approvalItem(), approvalNotice("approval:cand3")); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("unknown-outcome receipt: %+v", rc)
	}
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("reply: %+v", rep)
	}
	card := f.waitCard(t) // the card landed; only its receipt was lost
	if !strings.Contains(card.content, "ou_"+approverTail) {
		t.Fatalf("approval card must @ the approver: %+v", card)
	}
	e.mu.Lock()
	rec := e.st.st.Events[fsDedupOut+"card/original/approval:cand3"]
	e.mu.Unlock()
	if rec.Status != outboundUnknown {
		t.Fatalf("the unknown card claim must record its class: %+v", rec)
	}

	// Same process and, below, a restarted hub: both stay silent.
	if rc := d.approval(approvalItem(), approvalNotice("approval:cand3")); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("replay receipt: %+v", rc)
	}
	d2, f2, _, _ := approvalSetup(t, dir)
	if rc := d2.approval(approvalItem(), approvalNotice("approval:cand3")); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("restart replay receipt: %+v", rc)
	}
	approvalNoTextReply(t, f)
	approvalNoTextReply(t, f2)
	select {
	case c := <-f.cards:
		t.Fatalf("an unknown-outcome card was resent: %+v", c)
	case c := <-f2.cards:
		t.Fatalf("an unknown-outcome card was resent after restart: %+v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

// While the hosted-CI gate still holds the candidate the Server emits no
// approval notice at all. The connector-side guard on the ordinary state
// path keeps the old semantics: a non-approval status renders no card and
// no @, and the ordinary status text still delivers; a replayed gate-state
// announcement redelivers nothing twice.
func TestGateStatusStillSkipsCard(t *testing.T) {
	t.Parallel()
	d, f, _, _ := approvalSetup(t, t.TempDir())
	it := approvalItem()
	it.Status = "running" // blocked gate: Hold "blocked", Pending "gate"
	cm := approvalNotice("gate:1")
	d.send(it, cm)
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("plain status text: %+v", rep)
	}
	select {
	case c := <-f.cards:
		t.Fatalf("a gated candidate must never get an approval card: %+v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

// auditSkipsOf filters the recorded channel audit events down to the
// provable non-send skips of one notification identifier.
func auditSkipsOf(t *testing.T, d *approvalDesk, requestID, reason string) []protocol.Event {
	t.Helper()
	var out []protocol.Event
	for _, e := range d.mockDesk.auditSnapshot() {
		if e.Audit != nil && e.Audit.RequestID == requestID &&
			e.Audit.Outcome == auditSkipped && e.Audit.Reason == reason {
			out = append(out, e)
		}
	}
	return out
}

// A tracked approval notice for a project this hub does not serve provably
// sends nothing: the receipt must be not_sent — never confirmed — so the
// Server keeps its armed identifier instead of settling on a delivery that
// never happened, one bounded audit names the skip, and the ordinary
// (untracked) notification path stays silent and unchanged.
func TestApprovalNoticeForeignProjectReportsNotSent(t *testing.T) {
	t.Parallel()
	d, f, _, hub := approvalSetup(t, t.TempDir())
	it := approvalItem()
	it.Project = "other"
	cm := approvalNotice("approval:cand-f")

	if rc := d.approval(it, cm); rc.Notice != "approval:cand-f" || rc.Status != protocol.ReceiptNotSent {
		t.Fatalf("a foreign-project approval notice must report not_sent: %+v", rc)
	}
	if skips := auditSkipsOf(t, d, "approval:cand-f", "project_mismatch"); len(skips) != 1 {
		t.Fatalf("exactly one bounded project_mismatch audit expected: %+v", d.mockDesk.auditSnapshot())
	}

	// Nothing reached the platform, so nothing was claimed: a replay — here
	// after the project matches — delivers the full notice exactly once.
	d.approval(approvalItem(), cm)
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("reply after the project matches: %+v", rep)
	}
	if card := f.waitCard(t); !strings.Contains(card.content, "ou_"+approverTail) {
		t.Fatalf("approval card with @ after the project matches: %+v", card)
	}

	// The ordinary untracked path is untouched: a foreign-project ordinary
	// notice stays silent and writes no skip audit.
	before := len(d.mockDesk.auditSnapshot())
	hub.notifyIssue(it, cm)
	approvalNoTextReply(t, f)
	if after := len(d.mockDesk.auditSnapshot()); after != before {
		t.Fatalf("the ordinary foreign-project path must not gain audit facts: %d → %d", before, after)
	}
}

// An approval notice for a served project with no available topic also
// provably sends nothing: not_sent, one bounded audit, no card or @. Once
// a topic exists, the replayed same identifier delivers the full notice
// with its approver @, and a further replay stays silent.
func TestApprovalNoticeNoTopicReportsNotSentThenDelivers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := newFakeFeishu("secret-appr")
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		AppID: "test", AppSecret: f.secret, VerificationToken: "token",
		BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo",
		Approvers: []string{"ou_" + approverTail}}}
	d := &approvalDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	hub := newFeishuHub(e, cfg.Feishu) // wires both subscriptions
	if d.approval == nil {
		t.Fatal("the receipt-bearing approval-notice subscription is not wired")
	}
	_ = hub
	it, cm := approvalItem(), approvalNotice("approval:cand-notopic")

	if rc := d.approval(it, cm); rc.Status != protocol.ReceiptNotSent {
		t.Fatalf("an approval notice with no topic must report not_sent: %+v", rc)
	}
	if skips := auditSkipsOf(t, d, cm.RequestID, "no_topic_available"); len(skips) != 1 {
		t.Fatalf("exactly one bounded no_topic audit expected: %+v", d.mockDesk.auditSnapshot())
	}
	approvalNoTextReply(t, f)

	// The ordinary untracked path without a topic also stays silent and
	// writes no skip audit.
	before := len(d.mockDesk.auditSnapshot())
	d.send(it, cm)
	approvalNoTextReply(t, f)
	if after := len(d.mockDesk.auditSnapshot()); after != before {
		t.Fatalf("the ordinary no-topic path must not gain audit facts: %d → %d", before, after)
	}

	// The topic appears (the issue's dedicated auto topic, #1142); the replayed
	// same identifier now delivers the full approval notice exactly once.
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	c.Auto = true
	c.IssueID = it.Issue.ID
	if rc := d.approval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("delivery after the topic exists: %+v", rc)
	}
	if rep := f.waitReply(t); rep.rootID != "original" || !strings.Contains(rep.text, "等待批准合并") {
		t.Fatalf("reply after the topic exists: %+v", rep)
	}
	if card := f.waitCard(t); !strings.Contains(card.content, "ou_"+approverTail) {
		t.Fatalf("approval card with @ after the topic exists: %+v", card)
	}
	if rc := d.approval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("replay receipt after delivery: %+v", rc)
	}
	approvalNoTextReply(t, f)
	select {
	case c := <-f.cards:
		t.Fatalf("a duplicate approval card landed: %+v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

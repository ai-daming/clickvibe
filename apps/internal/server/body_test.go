package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// UpdateBody makes the fixture a p.BodyEditor. loseEdit simulates the write
// landing while its receipt is lost; failGet makes the next n Get reads fail.
func (f *fixture) UpdateBody(_ context.Context, id, title, body string) (p.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits++
	for i := range f.issues {
		if f.issues[i].ID == id {
			f.issues[i].Title, f.issues[i].Body = title, body
			if f.loseEdit {
				return p.Issue{}, errors.New("edit issue: response lost")
			}
			return f.issues[i], nil
		}
	}
	return p.Issue{}, errors.New("missing")
}

func propose(t *testing.T, s *Server, key string, digest, title, body string) {
	t.Helper()
	if err := s.proposeBody(t.Context(), key, p.Proposal{Title: title, Body: body, Reason: "验收方式改了", Digest: digest}); err != nil {
		t.Fatal(err)
	}
}

func openProposal(t *testing.T, s *Server, pr p.Project, id string) *p.Proposal {
	t.Helper()
	d, err := readDecision(t.Context(), pr, id)
	if err != nil {
		t.Fatal(err)
	}
	return itemProposal(&d)
}

// openProposalID returns the current proposal's version token.
func openProposalID(t *testing.T, s *Server, pr p.Project, id string) string {
	t.Helper()
	prop := openProposal(t, s, pr, id)
	if prop == nil || prop.ID == "" {
		t.Fatalf("expected an open proposal with a token: %+v", prop)
	}
	return prop.ID
}

// injectProposal records a proposal the way a live claim would have. It is
// for gates whose product path can no longer create the coexistence state:
// once a delivery exists the claim is over, so a leftover or undecidable
// proposal can only be observed, never created.
func injectProposal(t *testing.T, s *Server, pr p.Project, id, digest, body, status string) string {
	t.Helper()
	d, err := readDecision(t.Context(), pr, id)
	if err != nil {
		t.Fatal(err)
	}
	d.Proposal = &proposal{Title: "work", Body: body, Reason: "验收方式改了", Base: digest, ID: token(), Status: status, At: s.now().UTC()}
	if err := d.save(t.Context(), pr, id); err != nil {
		t.Fatal(err)
	}
	return d.Proposal.ID
}

// adopt is the decision entry: it binds the action to the proposal token the
// user confirmed, the way both channel entries do.
func adopt(t *testing.T, s *Server, pr p.Project, id, digest, requestID string) error {
	t.Helper()
	return s.Act(t.Context(), p.Action{Project: pr.Name, Issue: id, Action: "adopt_body", Digest: digest, RequestID: requestID})
}

// The full live-team loop: the Lead proposes through the execution API, the
// item carries the proposal, the adopt updates Local and invalidates what
// the old body carried, and the next claim hands over the new version.
func TestBodyProposalAdoptAppliesAndInvalidates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	srv := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer srv.Close()
	ctx := t.Context()
	j, r := ready(t, s)

	client := node.NewClient(srv.URL, "key", j.Claim, t.TempDir())
	newBody := "## Goal\n- 绿色图标，圆角 4px"
	if err := client.Propose(ctx, p.Proposal{Title: "work", Body: newBody, Reason: "用户改了配色", Digest: j.Digest}); err != nil {
		t.Fatal(err)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil || prop.Digest != j.Digest || prop.Body != newBody || prop.Reason != "用户改了配色" {
		t.Fatalf("proposal not recorded: %+v", prop)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Proposal == nil || it.Proposal.Title != "work" {
		t.Fatalf("item must show the open proposal: %+v %v", it, err)
	}
	// Words never authorize: a reply and a second propose without a claim change nothing.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "就按提案来"}); err != nil {
		t.Fatal(err)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil || f.edits != 0 {
		t.Fatalf("a reply must not apply the proposal: %+v", prop)
	}
	// Adopt through the decision entry, bound to the proposal token.
	if err := adopt(t, s, pr, j.Issue.ID, openProposalID(t, s, pr, j.Issue.ID), "web-adopt-1"); err != nil {
		t.Fatal(err)
	}
	if f.edits != 1 {
		t.Fatalf("expected exactly one body write, got %d", f.edits)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != newBody {
		t.Fatalf("body not updated: %q", got.Body)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("proposal must be consumed after adoption: %+v", prop)
	}
	cs, err := f.Comments(ctx, j.Issue.ID)
	if err != nil || len(cs) == 0 || cs[len(cs)-1].Role != "user" || !strings.Contains(cs[len(cs)-1].Text, "已确认采纳正文修改提案") {
		t.Fatalf("adoption must be recorded on the thread: %+v %v", cs, err)
	}
	// The delivered review was bound to the old body: it no longer applies.
	cs2, _ := f.Comments(ctx, j.Issue.ID)
	r.FeedbackDigest = p.FeedbackDigest(p.Transcript(cs2))
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatalf("stale delivery must not merge: %v merges=%d", err, f.merges)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || !strings.Contains(d.Detail, "请对照最新需求检查任务分支") {
		t.Fatalf("the stale delivery must be returned to the Lead: %+v", d)
	}
	if claim2, err := s.Claim(ctx); err != nil || claim2.Claim == "" || claim2.Digest == j.Digest || claim2.Issue.Body != newBody {
		t.Fatalf("the next claim must hand over the new version: %+v %v", claim2, err)
	}
	if it2, _ := s.Item(ctx, pr.Name, j.Issue.ID); it2.Proposal != nil {
		t.Fatal("proposal must stay consumed")
	}
}

// A rejection never touches the body, keeps the live claim and wakes the
// team through the record comment; a repeat finds nothing to reject.
func TestBodyProposalRejectKeepsBodyAndClaim(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: openProposalID(t, s, pr, j.Issue.ID), RequestID: "web-rej-1"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "goal" {
		t.Fatalf("rejection changed the body: %q", got.Body)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("proposal must be gone: %+v", prop)
	}
	if s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal("rejection released the live claim")
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	if len(cs) == 0 || cs[len(cs)-1].Role != "user" || !strings.Contains(cs[len(cs)-1].Text, "已拒绝正文修改提案") {
		t.Fatalf("rejection must be recorded on the thread: %+v", cs)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body"}); err == nil || !strings.Contains(err.Error(), "没有待确认") {
		t.Fatalf("second reject must refuse: %v", err)
	}
	// The old delivery still applies: nothing about the body changed.
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "等待更多输入"}); err != nil {
		t.Fatal(err)
	}
}

// A decision only ever releases the hold that belongs to its proposal's own
// ask: an unrelated hold (for example a prior-PR verification question)
// survives a rejection, and a cancelled issue takes no body decisions.
func TestBodyProposalDecisionRespectsHoldOwnership(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Hold, d.Detail = "needs_input", "Prior PR is closed. Verify external delivery before continuing."
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: openProposalID(t, s, pr, j.Issue.ID)}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Proposal != nil {
		t.Fatalf("the proposal must be gone: %+v", d.Proposal)
	}
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "Prior PR is closed") {
		t.Fatalf("an unrelated hold must survive the rejection: %+v", d)
	}
	// A hold that waits on the proposal's own ask is released with it.
	propose(t, s, j.Claim, j.Digest, "work", "new body 2")
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
	d.Hold, d.Detail = "needs_input", "needs_input: 请确认正文修改"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: d.Proposal.ID}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Proposal != nil {
		t.Fatalf("the proposal's own wait must be released: %+v", d)
	}
	// A cancelled issue takes no body decision at all.
	propose(t, s, j.Claim, j.Digest, "work", "new body 3")
	id := openProposalID(t, s, pr, j.Issue.ID)
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	d.Hold = "cancelled"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"adopt_body", "reject_body"} {
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: action, Digest: id}); err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("a cancelled issue must refuse %s: %v", action, err)
		}
	}
}

// While a body write is unresolved the stale delivery paths stand down: no
// running Finish may publish and no approval may land until the result is
// checked; a confirmed correction returns the stale candidate to the Lead.
// While a body write is unresolved, an approval must not land: the
// candidate was judged against the old body. Confirming the write withdraws
// the delivery, and the stale approval is refused again.
func TestBodyProposalApplyingBlocksStaleFinishAndLand(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true) // manual approval keeps the candidate at the hold
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatalf("manual delivery must wait for approval: %v", err)
	}
	id := injectProposal(t, s, pr, j.Issue.ID, j.Digest, "changed body", "applying")
	// The unresolved write must block the approval from landing.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil || !strings.Contains(err.Error(), "尚未核对完成") {
		t.Fatalf("an unresolved body write must block approval: %v", err)
	}
	if f.merges != 0 {
		t.Fatalf("nothing may land: %d", f.merges)
	}
	// Confirm the write, then the stale approval is refused again: the
	// candidate was judged against the old body.
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
		t.Fatal("the withdrawn approval must not land")
	}
	if f.merges != 0 {
		t.Fatalf("nothing may merge: %d", f.merges)
	}
}

// While a body write is unresolved, a live run must not publish its
// candidate; after the write is confirmed the stale delivery is returned to
// the Lead against the new body.
func TestBodyProposalApplyingBlocksRunningFinish(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "changed body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	f.loseEdit = true
	f.failGetAfterEdit = true
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil {
		t.Fatal("the first adopt must stay unresolved")
	}
	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "尚未核对完成") {
		t.Fatalf("an unresolved body write must block the stale delivery: %v", err)
	}
	if f.merges != 0 || f.pr.ID != "" {
		t.Fatalf("nothing may publish: %+v", f)
	}
	// Confirm the write, then a stale Finish returns to the Lead honestly.
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err != nil {
		t.Fatal(err)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	r.FeedbackDigest = p.FeedbackDigest(p.Transcript(cs))
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("the stale candidate must be returned, not errored: %v", err)
	}
	if f.merges != 0 {
		t.Fatalf("the stale candidate must not merge: %d", f.merges)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || !strings.Contains(d.Detail, "Issue 已更新") {
		t.Fatalf("the lead must be told to re-check: %+v", d)
	}
}

// An unresolved merge write is never dropped by a body correction: the
// decision is refused and the reconciliation record stays; after the record
// is resolved the closed issue reports honestly instead of writing.
func TestBodyProposalPendingMergeKeepsReconciliation(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	f.loseAck = true              // the merge lands but its receipt is lost
	f.failLookupOnceMerged = true // and the confirming lookup fails once
	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("the unresolved merge must refuse: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery == nil || d.Delivery.Pending != "merge" {
		t.Fatalf("expected the unresolved merge record: %+v", d)
	}
	// A leftover open correction cannot act while a delivery write is pending.
	injectProposal(t, s, pr, j.Issue.ID, j.Digest, "new body", "")
	if err := adopt(t, s, pr, j.Issue.ID, openProposalID(t, s, pr, j.Issue.ID), ""); err == nil || !strings.Contains(err.Error(), "核对") {
		t.Fatalf("a pending write must block the correction: %v", err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery == nil || d.Delivery.Pending != "merge" {
		t.Fatalf("the reconciliation record must survive: %+v", d)
	}
	// Read-only verification resolves the record; the issue closes normally.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("recovery must not write twice: %+v", f)
	}
	// Now the closed issue refuses the body write honestly.
	if err := adopt(t, s, pr, j.Issue.ID, d.Proposal.ID, ""); err == nil || !strings.Contains(err.Error(), "已合入交付") {
		t.Fatalf("the merged issue must refuse honestly: %v", err)
	}
	if f.edits != 0 {
		t.Fatalf("no body write may happen: %d", f.edits)
	}
}

// A proposal replaced on the same body version gets a new token: the old
// button can never approve the replacement, a decision without the token is
// refused, and every proposal is announced separately so the replacement
// notice is never lost to deduplication.
func TestBodyProposalSwapOnSameBaseRefusesOldBinding(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	var mu sync.Mutex
	var notes []p.Comment
	s.OnIssueMessage(func(_ p.Item, c p.Comment) {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, c)
	})
	propose(t, s, j.Claim, j.Digest, "work", "proposal A")
	idA := openProposalID(t, s, pr, j.Issue.ID)
	propose(t, s, j.Claim, j.Digest, "work", "proposal B")
	idB := openProposalID(t, s, pr, j.Issue.ID)
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("each proposal needs its own token: %q %q", idA, idB)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		mu.Lock()
		n, last := len(notes), ""
		if n > 0 {
			last = notes[n-1].Text
		}
		mu.Unlock()
		if n >= 2 && strings.Contains(last, "proposal B") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replacement must be announced on its own: %d notices", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The old binding cannot act on the replacement.
	if err := adopt(t, s, pr, j.Issue.ID, idA, "card-old"); err == nil || !strings.Contains(err.Error(), "提案已更新或已处理") {
		t.Fatalf("a stale binding must refuse: %v", err)
	}
	if f.edits != 0 || openProposal(t, s, pr, j.Issue.ID).Body != "proposal B" {
		t.Fatalf("the stale attempt must change nothing: edits=%d", f.edits)
	}
	// A decision that names no proposal is refused outright.
	if err := adopt(t, s, pr, j.Issue.ID, "", "card-blank"); err == nil || !strings.Contains(err.Error(), "提案已更新或已处理") {
		t.Fatalf("an unbound decision must refuse: %v", err)
	}
	if f.edits != 0 {
		t.Fatalf("an unbound decision must not write: %d", f.edits)
	}
	// The current token applies exactly the proposal the proposer saw.
	if err := adopt(t, s, pr, j.Issue.ID, idB, "card-new"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "proposal B" || f.edits != 1 {
		t.Fatalf("the confirmed proposal must apply: %q edits=%d", got.Body, f.edits)
	}
}

// A proposal is void when the body moved: a stale adopt writes nothing, and
// proposing against a version the Lead never saw is refused outright.
func TestBodyProposalStaleVersionsAreRefused(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	f.issues[0].Body = "platform edit"
	if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "x", Digest: j.Digest}); err == nil {
		t.Fatal("a proposal against a foreign digest must be refused")
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil || f.edits != 0 {
		t.Fatalf("nothing may be recorded: %+v", prop)
	}
	f.issues[0].Body = "goal"
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	f.issues[0].Body = "platform edit after proposal"
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil || !strings.Contains(err.Error(), "提案已过期") {
		t.Fatalf("stale adopt must refuse: %v", err)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "platform edit after proposal" || f.edits != 0 {
		t.Fatalf("a stale proposal must not overwrite the newer body: %q", got.Body)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("a voided proposal must not linger: %+v", prop)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if !strings.Contains(d.Detail, "提案作废") {
		t.Fatalf("the void must be visible: %+v", d)
	}
}

// A voided proposal releases the wait it created: the hold bound to its own
// ask is cleared with a thread record, so no team stays parked on a question
// whose proposal can no longer apply.
func TestBodyProposalVoidReleasesItsAsk(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
	d.Hold, d.Detail = "needs_input", "needs_input: 请确认正文修改"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body = "platform edit after proposal"
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil || !strings.Contains(err.Error(), "提案已过期") {
		t.Fatalf("stale adopt must refuse: %v", err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Proposal != nil || d.Hold != "" || !strings.Contains(d.Detail, "提案作废") {
		t.Fatalf("the void must release its ask: %+v", d)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	if len(cs) == 0 || cs[len(cs)-1].Role != "user" || !strings.Contains(cs[len(cs)-1].Text, "提案已过期作废") {
		t.Fatalf("the void must be recorded on the thread: %+v", cs)
	}
	// The expired claim frees the released issue for the queue again.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if claim2, err := s.Claim(ctx); err != nil || claim2.Claim == "" || claim2.Issue.Body != "platform edit after proposal" {
		t.Fatalf("the released issue must re-queue: %+v %v", claim2, err)
	}
}

// The write landed but the receipt was lost: the read-back confirms the
// effect and exactly one write happens — never a blind rewrite.
func TestBodyProposalLostReceiptConfirmsByReadBack(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	f.loseEdit = true
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err != nil {
		t.Fatalf("a landed write with a lost receipt is a success: %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("exactly one write expected, got %d", f.edits)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("proposal must be consumed: %+v", prop)
	}
}

// The outcome stays unknown (write landed, read-back fails): the proposal
// stays applying with a bounded cause, and the next explicit confirmation
// recovers by reading back — without a second write.
func TestBodyProposalUncertainRecoversWithoutRewrite(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	f.loseEdit = true
	f.failGetAfterEdit = true // the read-back right after the write fails
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil || !strings.Contains(err.Error(), "未确认") {
		t.Fatalf("an unresolved outcome must refuse: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Proposal == nil || d.Proposal.Status != "applying" {
		t.Fatalf("the applying state must survive: %+v", d)
	}
	if !strings.Contains(d.Detail, "正文修改正在核对") || strings.Contains(d.Detail, "\n") {
		t.Fatalf("the cause must be bounded and visible: %q", d.Detail)
	}
	if it, _ := s.Item(ctx, pr.Name, j.Issue.ID); it.Proposal == nil {
		t.Fatal("the item must still carry the applying proposal")
	}
	var err error
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if it, err := s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.Proposal == nil || it.Proposal.ID != id {
		t.Fatalf("proposal lost at restart: %+v %v", it, err)
	}
	if err := adopt(t, s, pr, j.Issue.ID, id, "web-adopt-2"); err != nil {
		t.Fatal(err)
	}
	if f.edits != 1 {
		t.Fatalf("recovery must not rewrite: %d writes", f.edits)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("proposal must be consumed after recovery: %+v", prop)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	if strings.Count(strings.Join(commentTexts(cs), "\n"), "已确认采纳正文修改提案") != 1 || len(cs) == 0 || !strings.Contains(cs[len(cs)-1].Text, "已确认采纳正文修改提案") {
		t.Fatalf("recovery must record the adoption once: %+v", cs)
	}
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil {
		t.Fatal("a duplicate adoption must refuse")
	}
	if f.edits != 1 {
		t.Fatalf("duplicate adoption must not write: %d writes", f.edits)
	}
}

func commentTexts(cs []p.Comment) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Text)
	}
	return out
}

// A merged or closed issue never takes another body write: the adopt is
// refused with an honest report, nothing external changes, and the
// undecidable proposal is resolved instead of lingering.
func TestBodyProposalAfterMergeReportsHonestly(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	// Auto-approved delivery: Finish publishes, reviews, merges and closes.
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("merges=%d closes=%d", f.merges, f.closes)
	}
	// A correction that arrives only after the merge can never apply.
	id := injectProposal(t, s, pr, j.Issue.ID, j.Digest, "corrected record", "")
	before, _ := f.Get(ctx, j.Issue.ID)
	if err := adopt(t, s, pr, j.Issue.ID, id, "card-1"); err == nil ||
		!strings.Contains(err.Error(), "已合入交付") || !strings.Contains(err.Error(), "不再接受新的正文写入") || !strings.Contains(err.Error(), "不会重新交付") {
		t.Fatalf("a merged issue must refuse the write honestly: %v", err)
	}
	got, _ := f.Get(ctx, j.Issue.ID)
	if got.Body != before.Body || !got.Closed {
		t.Fatalf("the closed issue must stay untouched: %+v", got)
	}
	if f.merges != 1 || f.closes != 1 || f.edits != 0 {
		t.Fatalf("no external write may happen: %+v", f)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("the undecidable proposal must be resolved: %+v", prop)
	}
	// Actions that change execution stay refused on the closed issue.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause"}); err == nil {
		t.Fatal("closed issues take no execution actions")
	}
}

// A proposal is never accepted for an issue that no longer accepts body
// edits: a closed issue refuses the proposal outright.
func TestClosedIssueRefusesNewAndPendingProposals(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	f.issues[0].Closed = true // closed externally while the claim is still live
	if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "x", Reason: "r", Digest: j.Digest}); err == nil || !strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("a closed issue must refuse new proposals: %v", err)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil || f.edits != 0 {
		t.Fatalf("nothing may be recorded: %+v edits=%d", prop, f.edits)
	}
	injectProposal(t, s, pr, j.Issue.ID, j.Digest, "late correction", "")

	before, _ := f.Get(ctx, j.Issue.ID)
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: id, Text: "late reject"}); err == nil ||
		!strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("the closed issue must refuse honestly: %v", err)
	}
	after, _ := f.Get(ctx, j.Issue.ID)
	if after.Body != before.Body || !after.Closed {
		t.Fatalf("the closed issue must stay untouched: %+v", after)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	for _, c := range cs {
		if c.Role == "user" && strings.Contains(c.Text, "late reject") {
			t.Fatalf("no comment may be written to a closed issue: %+v", cs)
		}
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("the undecidable proposal must be resolved: %+v", prop)
	}
}

// The adoption landed but the record comment failed: the proposal stays
// consumed and the error reports the unrecorded thread entry — never a
// second write or a resurrected proposal.
func TestBodyProposalAdoptCommentFailureKeepsConsumed(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	f.commentErr = errors.New("comment write lost")
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); !errors.Is(err, f.commentErr) {
		t.Fatalf("a failed record comment must surface: %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("exactly one body write expected, got %d", f.edits)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("a failed comment must not resurrect the proposal: %+v", prop)
	}
	f.commentErr = nil
	if err := adopt(t, s, pr, j.Issue.ID, id, ""); err == nil || !strings.Contains(err.Error(), "没有待确认") {
		t.Fatalf("re-adoption must find nothing to decide: %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("re-adoption must not rewrite: %d writes", f.edits)
	}
}

// The proposal survives a released claim and reaches the taking-over team's
// item, but proposing twice replaces the open one and an in-flight write
// refuses replacement.
func TestBodyProposalSurvivesReleaseAndApplyingGuards(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "first proposal")
	propose(t, s, j.Claim, j.Digest, "work", "second proposal")
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil || prop.Body != "second proposal" {
		t.Fatalf("an open proposal is replaced by a fresh one: %+v", prop)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Proposal.Status = "applying"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "third", Digest: j.Digest}); err == nil {
		t.Fatal("an applying write refuses a replacement proposal")
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil || prop.Body != "second proposal" {
		t.Fatalf("the applying proposal must stay: %+v", prop)
	}
	// The claim expires; the recorded proposal survives for the channels.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if it, err := s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.Proposal == nil || it.Proposal.Digest != j.Digest {
		t.Fatalf("proposal must survive the claim: %+v %v", it, err)
	}
}

// The GitHub create-time idempotency marker survives a correction: a
// confirmed proposal replaces the content, never the provenance, and a
// marker carried inside the proposal can neither replace nor fake it.
func TestBodyProposalPreservesRequestMarker(t *testing.T) {
	t.Parallel()
	current := "goal\n\n<!-- clickvibe:request:direct-ab12 -->"
	got := preserveRequestMarker(current, "new body")
	if !strings.Contains(got, "new body") || !strings.Contains(got, "clickvibe:request:direct-ab12") {
		t.Fatalf("marker must be carried into the correction: %q", got)
	}
	kept := preserveRequestMarker(current, "keeps <!-- clickvibe:request:x --> itself")
	if !strings.Contains(kept, "keeps") || !strings.Contains(kept, "clickvibe:request:direct-ab12") || strings.Contains(kept, "request:x") {
		t.Fatal("a marker in the proposal must not replace the create-time marker")
	}
	forged := preserveRequestMarker(current, "new body\n\n<!-- clickvibe:request:evil -->")
	if !strings.Contains(forged, "clickvibe:request:direct-ab12") || strings.Contains(forged, "evil") {
		t.Fatalf("a forged marker must not survive: %q", forged)
	}
	if preserveRequestMarker("no marker", "new body <!-- clickvibe:request:x -->") != "new body" {
		t.Fatal("bodies without a marker stay clean")
	}
}

// An adoption at the approval hold kills the delivered review and approval:
// the candidate was judged against the old body and nothing carries over.
// The proposal itself is recorded while the Lead still holds the claim.
func TestBodyProposalInvalidatesPendingApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true) // manual approval
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatalf("manual delivery must wait for approval: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Delivery == nil {
		t.Fatalf("expected the approval hold: %+v", d)
	}
	// The claim is over, so the leftover proposal is decidable but never
	// creatable through the claim again; injecting mirrors that state.
	injectProposal(t, s, pr, j.Issue.ID, j.Digest, "body approved against is gone", "")
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := adopt(t, s, pr, j.Issue.ID, id, "web-adopt-3"); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Hold != "" || !strings.Contains(d.Detail, "重新检查、评审并送审") {
		t.Fatalf("the approval must be dropped with the old body: %+v", d)
	}
	// The corrected round's facts stay available to the next claim.
	if d.Handoff == nil || d.Handoff.Head != r.Head || d.Handoff.Body != "goal" || d.Handoff.Decision != "approve" {
		t.Fatalf("the withdrawn round must be handed over: %+v", d.Handoff)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
		t.Fatal("the withdrawn approval must not land anything")
	}
	if f.merges != 0 {
		t.Fatalf("nothing may merge: %d", f.merges)
	}
	if next, err := s.Claim(ctx); err != nil || next.Claim == "" || next.Issue.Body != "body approved against is gone" {
		t.Fatalf("the next claim starts from the new body: %+v %v", next, err)
	}
}

func TestLeadWithdrawProposalDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	srv := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer srv.Close()
	j, r := ready(t, s)
	c := node.NewClient(srv.URL, "key", j.Claim, t.TempDir())
	propose(t, s, j.Claim, j.Digest, "work", "manual")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "这个极端情况不用考虑"}); err != nil {
		t.Fatal(err)
	}
	prop, err := c.PendingProposal(ctx)
	if err != nil || prop.ID == "" || prop.Body != "manual" {
		t.Fatalf("pending: %+v %v", prop, err)
	}
	before, err := c.Comments(ctx)
	if err != nil || !strings.Contains(p.Transcript(before), "这个极端情况不用考虑") {
		t.Fatal(before, err)
	}
	r.FeedbackDigest = p.FeedbackDigest(p.Transcript(before))
	if err := c.WithdrawProposal(ctx, prop.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := f.Comments(ctx, j.Issue.ID)
	if len(after) != len(before) || f.edits != 0 || openProposal(t, s, pr, j.Issue.ID) != nil {
		t.Fatal("withdrawal must only retire the proposal")
	}
	if err := adopt(t, s, pr, j.Issue.ID, prop.ID, "stale"); err == nil {
		t.Fatal("stale card accepted")
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 {
		t.Fatalf("delivery: %v merges %d", err, f.merges)
	}
}

func TestLeadWithdrawProposalBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "first")
	old := openProposalID(t, s, pr, j.Issue.ID)
	propose(t, s, j.Claim, j.Digest, "work", "second")
	id := openProposalID(t, s, pr, j.Issue.ID)
	for _, token := range []string{"", old} {
		if err := s.withdrawProposal(ctx, j.Claim, token); err == nil {
			t.Fatal("accepted stale or blank token")
		}
	}
	if err := s.withdrawProposal(ctx, "revoked", id); err == nil {
		t.Fatal("revoked claim")
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Proposal.Status = "applying"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if prop, err := s.pendingProposal(ctx, j.Claim); err == nil || prop.ID != "" {
		t.Fatal("unresolved write should not appear withdrawn or withdrawable")
	}
	if err := s.withdrawProposal(ctx, j.Claim, id); err == nil {
		t.Fatal("withdrew uncertain write")
	}
	d.Proposal.Status = ""
	d.Proposal.Session = p.RunSession("another-claim")
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.withdrawProposal(ctx, j.Claim, id); err == nil {
		t.Fatal("withdrew another Lead's proposal")
	}
	if openProposalID(t, s, pr, j.Issue.ID) != id {
		t.Fatal("replacement lost")
	}
}

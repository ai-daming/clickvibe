package server

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #950: a body-proposal rejection does not change the body, so its
// record comment must carry the proposal's authenticated ask identity to
// close that exact live wait; a replacement question or an unrelated wait
// stays intact.
func TestRejectBodyBindsProposalQuestionToCloseExactWait(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-1", Role: "lead",
		Text: "确认采用这个正文修改吗？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Proposal == nil || d.Proposal.Question != "ask-1" {
		t.Fatalf("proposal must record the authenticated ask: %+v", d.Proposal)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "ask-1" {
		t.Fatalf("active wait must be live before rejection: %+v", it)
	}

	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reject_body",
		Digest: d.Proposal.ID, RequestID: "web-rej-1"}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[id]
	if len(cs) != 2 || cs[1].Role != "user" || cs[1].RequestID != "web-rej-1" ||
		cs[1].QuestionID != "ask-1" || !strings.Contains(cs[1].Text, "已拒绝正文修改提案") {
		t.Fatalf("rejection record must bind the proposal ask: %+v", cs)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("rejection must close its own active question: %+v", it)
	}
	if got, _ := f.Get(ctx, id); got.Body != "goal" {
		t.Fatalf("rejection must not touch the body: %q", got.Body)
	}
}

func TestOldProposalRejectDoesNotCloseReplacementQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-old", Role: "lead",
		Text: "确认旧正文修改吗？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Proposal == nil || d.Proposal.Question != "ask-old" {
		t.Fatalf("old proposal ask: %+v", d.Proposal)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-new", Role: "lead",
		Text: "另一个新问题？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "ask-new" {
		t.Fatalf("replacement question must be live: %+v", it)
	}

	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reject_body",
		Digest: d.Proposal.ID, RequestID: "web-rej-old"}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[id]
	if len(cs) != 3 || cs[2].QuestionID != "ask-old" {
		t.Fatalf("old rejection must bind only its own ask: %+v", cs)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "ask-new" {
		t.Fatalf("old rejection must not clear the replacement question: %+v", it)
	}
	if got, _ := f.Get(ctx, id); got.Body != "goal" {
		t.Fatalf("rejection must not touch the body: %q", got.Body)
	}
}

func TestRejectBodyWithoutProposalQuestionDoesNotCloseUnrelatedQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "unrelated", Role: "lead",
		Text: "无关的问题？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Proposal == nil || d.Proposal.Question != "" {
		t.Fatalf("proposal has no own ask: %+v", d.Proposal)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reject_body",
		Digest: d.Proposal.ID, RequestID: "web-rej-unbound"}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[id]
	if len(cs) != 2 || cs[1].QuestionID != "" {
		t.Fatalf("unbound rejection record must stay unbound: %+v", cs)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "unrelated" {
		t.Fatalf("unrelated question must remain live: %+v", it)
	}
}

// The Lead sends the future ask identity with Propose, before the ask is
// posted. A rejection in that early window already records that exact
// question identity; when the ask is then posted, the delivered rejection is
// already bound to it so an exact-binding wait wakes instead of hanging, and
// the Team's answered receipt clears it.
func TestEarlyBodyRejectPrebindsFutureAskAndDoesNotStrandWait(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "new body",
		Reason: "修正验收", Digest: j.Digest, QuestionID: "ask-early"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Proposal == nil || d.Proposal.Question != "ask-early" {
		t.Fatalf("proposal must persist the supplied ask identity: %+v", d.Proposal)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.Proposal == nil || it.Proposal.ID != d.Proposal.ID {
		t.Fatalf("proposal must be visible before its ask is posted: %+v", it.Proposal)
	}
	// Early rejection before the ask exists: the record still carries the
	// future ask identity and no live wait is touched.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reject_body",
		Digest: d.Proposal.ID, RequestID: "web-rej-early"}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[id]
	if len(cs) != 1 || cs[0].Role != "user" || cs[0].QuestionID != "ask-early" ||
		!strings.Contains(cs[0].Text, "已拒绝正文修改提案") {
		t.Fatalf("early rejection must already bind the future ask: %+v", cs)
	}

	// The Team then posts the ask with that same identity: the rejection
	// comment is already visible to an exact-binding wait on ask-early.
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-early", Role: "lead",
		Text: "确认正文修改吗？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "ask-early" {
		t.Fatalf("posted ask must be live: %+v", it)
	}
	var seen bool
	for _, c := range f.comments[id] {
		if c.Role == "user" && c.QuestionID == "ask-early" {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("future ask has no delivered exact-bound answer: %+v", f.comments[id])
	}
	// The Team wakes, logs its answered receipt for the exact ask, and the
	// server clears only that wait.
	if err := s.Log(ctx, j.Claim, p.Event{ID: "answered-early", Agent: "lead", Role: "lead",
		Kind: "answered", To: "ask-early"}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("answered receipt must clear the ask: %+v", it)
	}
}

// A proposal cannot pre-bind an invalid identity or one already owned by a
// different live wait.
func TestProposeBodyRejectsUnusableQuestionIdentity(t *testing.T) {
	t.Parallel()
	s, _, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "live-q", Role: "lead",
		Text: "当前问题？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	for _, qid := range []string{"bad question", "live-q"} {
		if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "new body",
			Digest: j.Digest, QuestionID: qid}); err == nil {
			t.Fatalf("proposal with unusable question id %q must be refused", qid)
		}
	}
	if d, err := readDecision(ctx, pr, id); err != nil || d.Proposal != nil {
		t.Fatalf("refused proposal must not persist: %+v %v", d.Proposal, err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "live-q" {
		t.Fatalf("live wait must stay intact: %+v", it)
	}
}

// When the same question already has a confirmed answer, a body rejection
// record bound to that question neither reopens/clears other state nor
// confuses the confirmed answer's replay or a later valid answer to a
// replacement question.
func TestBodyRejectRecordAfterConfirmedAnswerDoesNotConfuseAnswers(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.proposeBody(ctx, j.Claim, p.Proposal{Title: "work", Body: "new body",
		Reason: "修正验收", Digest: j.Digest, QuestionID: "ask-1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-1", Role: "lead",
		Text: "确认正文修改吗？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	wait := "ask-1"
	answer := p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "按现状继续",
		RequestID: "ans-1", Source: "web", ExpectedWaitID: &wait}
	if err := s.Act(ctx, answer); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Proposal == nil || d.Proposal.ID == "" {
		t.Fatalf("confirming the ask does not decide the proposal: %+v", d.Proposal)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("confirmed answer must clear ask-1: %+v", it)
	}

	// Rejecting the still-open proposal records its own ask identity; the
	// confirmed answer already settled that question.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reject_body",
		Digest: d.Proposal.ID, RequestID: "web-rej-1"}); err != nil {
		t.Fatal(err)
	}
	cs := f.comments[id]
	if len(cs) != 3 {
		t.Fatalf("expected lead ask, confirmed answer and reject record: %+v", cs)
	}
	var answerCount, rejectCount int
	for _, c := range cs {
		if c.Role == "user" && c.QuestionID == "ask-1" {
			if c.RequestID == "ans-1" {
				answerCount++
			}
			if c.RequestID == "web-rej-1" {
				rejectCount++
			}
		}
	}
	if answerCount != 1 || rejectCount != 1 {
		t.Fatalf("answer and rejection record must stay distinct: answer=%d reject=%d %+v", answerCount, rejectCount, cs)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("rejection record must not reopen ask-1: %+v", it)
	}

	// Replaying the confirmed answer stays idempotent despite the reject
	// record sharing the same question identity.
	if err := s.Act(ctx, answer); err != nil {
		t.Fatalf("confirmed answer replay must stay idempotent: %v", err)
	}
	if len(f.comments[id]) != 3 {
		t.Fatalf("answer replay wrote again: %+v", f.comments[id])
	}

	// A replacement question's valid answer is not confused by the old
	// question's reject record.
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask-2", Role: "lead",
		Text: "改用哪个方案？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Comment(ctx, pr.Name, id, p.Comment{Role: "user", Text: "方案 B",
		RequestID: "ans-2", QuestionID: "ask-2"}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, pr.Name, id); it.QuestionID != "" {
		t.Fatalf("replacement answer must settle ask-2: %+v", it)
	}
	if len(f.comments[id]) != 5 {
		t.Fatalf("expected lead ask-2 and its answer: %+v", f.comments[id])
	}
}

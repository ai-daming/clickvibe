package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func wsp(s string) *string { return &s }

// A failed execution result must be stored as a structured fact with its
// verified detail and no question identity: Kind alone never proves a
// concrete question exists (#876).
func TestFinishRecordsFailedResultFact(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "托管 CI 连接失败"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Result == nil || d.Result.Kind != p.ResultFailed || d.Result.Detail != "托管 CI 连接失败" || d.Result.WaitID != "" || d.Result.Question != "" {
		t.Fatalf("the stored fact must carry kind and detail only: %+v", d.Result)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "needs_input" || it.Result == nil || it.Result.Kind != p.ResultFailed || it.Result.WaitID != "" {
		t.Fatalf("the read item must expose the failed fact: status=%s result=%+v", it.Status, it.Result)
	}
}

// A needs_input result that ended on the ask carrying an open proposal is
// the only result with a verifiable wait identity, and no question text is
// fabricated when the ask itself is not verified.
func TestFinishNeedsInputBindsProposalWaitIdentity(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "请确认正文修改"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Result == nil || d.Result.Kind != p.ResultNeedsInput || d.Result.WaitID != "ask-1" {
		t.Fatalf("the needs_input fact must bind the proposal ask: %+v", d.Result)
	}
	if d.Result.Question != "" {
		t.Fatalf("no question text may be fabricated: %+v", d.Result)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Result == nil || it.Result.WaitID != "ask-1" {
		t.Fatalf("the read item must expose the bound identity: %+v", it.Result)
	}
}

// Legacy records kept only the prefixed detail line; the read derives the
// kind from that line instead of leaving the result unclassified.
func TestItemDerivesLegacyResultFact(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Result = nil
	d.Detail = "no_changes: 对照原需求无需改动，已有评审依据。"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Result == nil || it.Result.Kind != p.ResultNoChanges ||
		it.Result.Detail != "对照原需求无需改动，已有评审依据。" || it.Result.WaitID != "" {
		t.Fatalf("the legacy detail must derive a kind: %+v", it.Result)
	}
}

// An action carrying expected_wait_id is refused when the identity was
// replaced or cannot be verified, before any external effect; a missing
// expectation keeps the existing behavior.
func TestActRefusesStaleWaitIdentity(t *testing.T) {
	t.Parallel()
	t.Run("stale id on a questionless failure", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-old")})
		if err == nil || !strings.Contains(err.Error(), "待答复") {
			t.Fatalf("an unverifiable identity must refuse the reply: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("no comment may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("replaced id on a proposal wait", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.started(j.Claim); err != nil {
			t.Fatal(err)
		}
		propose(t, s, j.Claim, j.Digest, "work", "new body")
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
		d.Hold = "needs_input"
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		err = s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-2")})
		if err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("a replaced identity must refuse the reply: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("no comment may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
		// The exact current identity passes and the reply lands.
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-1")}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("the bound reply must post exactly one comment: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("no expectation keeps existing behavior", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer", Source: "web"}); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("a legacy caller must keep working: %+v", f.comments[j.Issue.ID])
		}
	})
	t.Run("explicit empty expectation with a live identity refuses", func(t *testing.T) {
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("")}); err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("an explicit no-wait expectation must refuse while a question waits: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 1 {
			t.Fatalf("no reply may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
	})
}

// An active Lead question is a verified wait-bound fact: the running item
// carries its exact current wait identity and the matching Lead comment
// text, and a replacement carries the new identity with the new text.
func TestItemExposesVerifiedActiveLeadQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "部署到哪个环境？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	check := func(wait, question string) {
		t.Helper()
		it, err := s.Item(ctx, pr.Name, id)
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "running" || it.QuestionID != wait || it.Result == nil ||
			it.Result.Kind != p.ResultNeedsInput || it.Result.WaitID != wait || it.Result.Question != question {
			t.Fatalf("active question item = %+v result=%+v", it, it.Result)
		}
		dit, _, err := s.Discussion(ctx, pr.Name, id)
		if err != nil || dit.Result == nil || dit.Result.WaitID != wait || dit.Result.Question != question {
			t.Fatalf("discussion question = %+v %v", dit.Result, err)
		}
	}
	check("ask-1", "部署到哪个环境？")
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-2", Text: "改用预发布环境吗？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	check("ask-2", "改用预发布环境吗？")
	// A failed comment read never presents the previously verified text as
	// if it were freshly confirmed.
	f.commentErr = errors.New("comments unavailable")
	it, err := s.Item(ctx, pr.Name, id)
	f.commentErr = nil
	if err != nil {
		t.Fatal(err)
	}
	if it.Result == nil || it.Result.WaitID != "ask-2" || it.Result.Question != "" {
		t.Fatalf("unverified question must stay empty while its identity remains: %+v", it.Result)
	}
}

// A needs_input finish that stopped on a real Lead question stores exactly
// that verified question and identity; the question is not inferred from
// summary wording.
func TestFinishNeedsInputRecordsVerifiedLeadQuestion(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "登录失败后应跳转哪里？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	cs, err := f.Comments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "等待用户确认跳转地址",
		FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Result == nil || d.Result.Kind != p.ResultNeedsInput || d.Result.WaitID != "ask-1" || d.Result.Question != "登录失败后应跳转哪里？" {
		t.Fatalf("stored question fact = %+v", d.Result)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "needs_input" || it.Result == nil || it.Result.WaitID != "ask-1" || it.Result.Question != "登录失败后应跳转哪里？" {
		t.Fatalf("read question fact = %+v result=%+v", it, it.Result)
	}
	// Real handback payload: displayItem sets QuestionID only while a lease is
	// running; the stopped handback carries the ask on Result{Question,WaitID}
	// with no top-level QuestionID.
	if it.QuestionID != "" {
		t.Fatalf("handback item must not carry a top-level QuestionID: %+v", it)
	}
}

// A free-text reply to a stopped needs_input handback is bound to the
// structured result's expected_wait_id (the same identity Web binds), never
// to an unrelated or empty expectation, and stays free of question_id.
func TestNeedsInputHandbackFreeTextReplyBindsExpectedWaitID(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "登录失败后应跳转哪里？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	cs, err := f.Comments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "等待用户确认跳转地址",
		FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil || it.QuestionID != "" || it.Result == nil || it.Result.WaitID != "ask-1" || it.Result.Question != "登录失败后应跳转哪里？" {
		t.Fatalf("handback payload = %+v result=%+v err=%v", it, it.Result, err)
	}
	for _, stale := range []string{"", "ask-old"} {
		err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "返回登录页", Source: "web", ExpectedWaitID: wsp(stale)})
		if !errors.Is(err, p.ErrReplyConflict) {
			t.Fatalf("expected_wait_id %q must be a definite conflict, got %v", stale, err)
		}
	}
	cs, err = f.Comments(ctx, id)
	if err != nil || len(cs) != 1 {
		t.Fatalf("refused replies must not write: %+v %v", cs, err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "reply", Text: "返回登录页",
		Source: "web", ExpectedWaitID: wsp("ask-1")}); err != nil {
		t.Fatal(err)
	}
	cs, err = f.Comments(ctx, id)
	if err != nil || len(cs) != 2 || cs[1].Role != "user" || cs[1].Text != "返回登录页" || cs[1].QuestionID != "" {
		t.Fatalf("bound free-text handback reply did not land cleanly: %+v %v", cs, err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil || d.Hold != "" || d.Result != nil {
		t.Fatalf("a confirmed handback reply must release the hold and its result: hold=%q result=%+v err=%v", d.Hold, d.Result, err)
	}
}

// A proposal wait's question is filled only from the Lead comment bound to
// that exact ask; a record without the comment keeps the identity but no
// fabricated question.
func TestFinishProposalWaitQuestionFromBoundComment(t *testing.T) {
	t.Parallel()
	s, f, pr, j := currentQuestionTestSetup(t)
	ctx := t.Context()
	id := j.Issue.ID
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "请确认正文修改？", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	cs, err := f.Comments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "请确认正文修改",
		FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Result == nil || d.Result.WaitID != "ask-1" || d.Result.Question != "请确认正文修改？" {
		t.Fatalf("proposal wait question = %+v proposal=%+v", d.Result, d.Proposal)
	}
	// Replacing/deciding the proposal drops the stale wait identity and its
	// question while keeping the verified result kind and detail.
	d.Proposal = nil
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil {
		t.Fatal(err)
	}
	if it.Result == nil || it.Result.Kind != p.ResultNeedsInput || it.Result.WaitID != "" || it.Result.Question != "" {
		t.Fatalf("decided proposal exposed stale wait/question: %+v", it.Result)
	}
}

// Every later non-finish needs_input transition replaces the earlier hold,
// so an older failed/no_changes fact can never be presented as the new
// hold's outcome; historical stale records are also not exposed.
func TestLaterNeedsInputHoldsDoNotExposeStaleResultFact(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	seedFailed := func(t *testing.T) (*Server, *fixture, p.Project, p.Job, decision) {
		t.Helper()
		s, f, pr, _ := setup(t, false)
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "托管 CI 连接失败"}); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Result == nil || d.Result.Kind != p.ResultFailed {
			t.Fatalf("seed result = %+v %v", d, err)
		}
		return s, f, pr, j, d
	}
	assertCleared := func(t *testing.T, s *Server, pr p.Project, id, status string) {
		t.Helper()
		d, err := readDecision(ctx, pr, id)
		if err != nil || d.Result != nil {
			t.Fatalf("stored result must be cleared: %+v %v", d.Result, err)
		}
		it, err := s.Item(ctx, pr.Name, id)
		if err != nil || it.Status != status || it.Result != nil {
			t.Fatalf("stale fact exposed on current hold: %+v %v", it.Result, err)
		}
	}
	t.Run("uncertain delivery write", func(t *testing.T) {
		s, _, pr, j, d := seedFailed(t)
		d.Delivery = &delivery{Issue: j.Issue.ID, Pending: "publish", PR: p.PR{Head: "h"}}
		if err := s.uncertain(pr, j.Issue, &d, errors.New("publish response lost")); err == nil {
			t.Fatal("uncertain must report the unconfirmed write")
		}
		assertCleared(t, s, pr, j.Issue.ID, "needs_input")
	})
	t.Run("rest gate read refusal", func(t *testing.T) {
		s, _, pr, j, d := seedFailed(t)
		if err := s.restGateRead(ctx, pr, j.Issue, &d, errors.New("gate read refused")); err == nil {
			t.Fatal("restGateRead must report the refusal")
		}
		assertCleared(t, s, pr, j.Issue.ID, "needs_input")
	})
	t.Run("prepare closed prior PR", func(t *testing.T) {
		s, f, pr, j, d := seedFailed(t)
		f.mu.Lock()
		f.pr = p.PR{ID: "pr", Closed: true}
		f.mu.Unlock()
		if _, err := s.prepare(ctx, pr, j.Issue, d, ""); err != nil {
			t.Fatal(err)
		}
		assertCleared(t, s, pr, j.Issue.ID, "needs_input")
	})
	t.Run("lane resolves externally merged", func(t *testing.T) {
		s, _, pr, j, d := seedFailed(t)
		if err := s.laneResolveDelivered(ctx, pr, j.Issue, &d, p.PR{Merged: true}); err != nil {
			t.Fatal(err)
		}
		assertCleared(t, s, pr, j.Issue.ID, "needs_input")
	})
	t.Run("historical later detail rewrite", func(t *testing.T) {
		s, _, pr, j, d := seedFailed(t)
		d.Detail = "merge: connection refused"
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Status != "needs_input" || it.Result != nil {
			t.Fatalf("a historical rewritten hold must not expose the old fact: %+v %v", it.Result, err)
		}
	})
}

// A legacy needs_input record waiting on an open proposal keeps its
// operations through the verified ask its item now exposes: reply/resume
// bind that exact identity, a legacy caller omitting the expectation still
// works, while a stale non-empty identity or an explicit empty expectation
// refuses before any external effect. Empty never acts as deferred
// permission to write to a current or replacement wait.
func TestLegacyWaitingProposalOperationsStayAvailable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	seedLegacy := func(t *testing.T) (*Server, *fixture, p.Project, p.Job) {
		t.Helper()
		s, f, pr, _ := setup(t, false)
		j, _ := ready(t, s)
		propose(t, s, j.Claim, j.Digest, "work", "new body")
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.Comment(ctx, j.Issue.ID, p.Comment{Role: "lead", RequestID: "ask-1", Text: "请确认正文修改？"}); err != nil {
			t.Fatal(err)
		}
		cs, err := f.Comments(ctx, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "请确认正文修改",
			FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
			t.Fatal(err)
		}
		d, err = readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The shape written before structured result facts existed: the
		// prefixed detail only, with the live proposal ask still waiting.
		d.Result = nil
		d.Detail = "needs_input: 请确认正文修改"
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		return s, f, pr, j
	}
	t.Run("item supplies verified wait id and question", func(t *testing.T) {
		s, _, pr, j := seedLegacy(t)
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "needs_input" || it.Result == nil || it.Result.Kind != p.ResultNeedsInput ||
			it.Result.WaitID != "ask-1" || it.Result.Question != "请确认正文修改？" || it.Proposal == nil {
			t.Fatalf("legacy item did not supply its verified ask: %+v result=%+v", it, it.Result)
		}
	})
	t.Run("reply bound to the exposed wait id stays valid", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "按提案修改",
			Source: "web", ExpectedWaitID: wsp("ask-1")}); err != nil {
			t.Fatal(err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 2 || cs[1].Role != "user" || cs[1].Text != "按提案修改" {
			t.Fatalf("legacy reply did not land: %+v", cs)
		}
	})
	t.Run("resume bound to the exposed wait id stays valid", func(t *testing.T) {
		s, _, pr, j := seedLegacy(t)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume",
			ExpectedWaitID: wsp("ask-1")}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("legacy caller without expectation keeps working", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "按提案修改",
			Source: "web"}); err != nil {
			t.Fatal(err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 2 || cs[1].Role != "user" || cs[1].Text != "按提案修改" {
			t.Fatalf("legacy unbound reply did not land: %+v", cs)
		}
	})
	t.Run("empty expectation refuses before any effect", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("")}); err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("an empty identity must not act on the waiting ask: %v", err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 1 {
			t.Fatalf("refused empty expectation wrote a comment: %+v", cs)
		}
	})
	t.Run("stale non-empty identity still refuses", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-old")}); err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("stale identity must refuse the legacy operation: %v", err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 1 {
			t.Fatalf("refused action wrote a comment: %+v", cs)
		}
	})
	t.Run("replacement wait binds its new id and refuses old or empty", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal = &proposal{Title: "replacement", Body: "new replacement body", Base: d.Proposal.Base,
			ID: "prop-2", Question: "ask-2", Waiting: true, At: time.Now().UTC()}
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.Comment(ctx, j.Issue.ID, p.Comment{Role: "lead", RequestID: "ask-2", Text: "替换后的问题？"}); err != nil {
			t.Fatal(err)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.Result == nil || it.Result.WaitID != "ask-2" || it.Result.Question != "替换后的问题？" {
			t.Fatalf("replacement item did not expose its verified ask: %+v", it.Result)
		}
		for _, want := range []string{"", "ask-1"} {
			if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
				Source: "web", ExpectedWaitID: wsp(want)}); err == nil || !strings.Contains(err.Error(), "问题已更新") {
				t.Fatalf("expected_wait_id %q must refuse the replacement wait: %v", want, err)
			}
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 2 {
			t.Fatalf("refused actions wrote a comment: %+v", cs)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "按新提案修改",
			Source: "web", ExpectedWaitID: wsp("ask-2")}); err != nil {
			t.Fatal(err)
		}
		cs, _ = f.Comments(ctx, j.Issue.ID)
		if len(cs) != 3 || cs[2].Text != "按新提案修改" {
			t.Fatalf("bound replacement reply did not land: %+v", cs)
		}
	})
	t.Run("modern stored fact still refuses empty expectation", func(t *testing.T) {
		s, f, pr, j := seedLegacy(t)
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Result = &p.ResultFact{Kind: p.ResultNeedsInput, Detail: "请确认正文修改", WaitID: "ask-1", Question: "请确认正文修改？"}
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("")}); err == nil || !strings.Contains(err.Error(), "问题已更新") {
			t.Fatalf("a stored wait identity must still refuse an empty expectation: %v", err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if len(cs) != 1 {
			t.Fatalf("refused action wrote a comment: %+v", cs)
		}
	})
}

// A stored or legacy result fact's detail passes through the same
// Diagnostic boundary as every stalled hold detail before it reaches Web
// or Feishu: credentials are redacted and the text is collapsed to one
// bounded line, while the stored record keeps the raw summary so the
// hold-binding comparison still matches (#876 round 2 N1).
func TestResultFactDetailRedactedAtExposure(t *testing.T) {
	t.Parallel()
	summary := "托管 CI 失败：token=ghp_AAAABBBBCCCCDDDDEEEE\n第二行原因"
	t.Run("stored fact", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: summary}); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Result == nil {
			t.Fatalf("seed: %+v %v", d.Result, err)
		}
		if d.Result.Detail != summary {
			t.Fatalf("the stored fact must keep its raw detail: %q", d.Result.Detail)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.Result == nil {
			t.Fatal("the item must expose the fact")
		}
		if strings.Contains(it.Result.Detail, "ghp_") || strings.ContainsAny(it.Result.Detail, "\n") ||
			!strings.Contains(it.Result.Detail, "[redacted]") || !strings.Contains(it.Result.Detail, "第二行原因") {
			t.Fatalf("the exposed detail must be redacted and single-line: %q", it.Result.Detail)
		}
	})
	t.Run("legacy prefixed detail", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Result = nil
		d.Detail = "failed: " + summary
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Result == nil {
			t.Fatalf("legacy item: %+v %v", it.Result, err)
		}
		if strings.Contains(it.Result.Detail, "ghp_") || strings.ContainsAny(it.Result.Detail, "\n") ||
			!strings.Contains(it.Result.Detail, "[redacted]") {
			t.Fatalf("the legacy detail must be redacted too: %q", it.Result.Detail)
		}
	})
}

// Proposal.Waiting is bound to the round that armed it: a later finish
// that ends elsewhere clears the flag, and a withdrawn round clears it
// too — the next needs_input hold can never inherit the previous ask's
// identity or question (#876 round 2 N3).
func TestProposalWaitingClearsOnReplacementAndWithdrawal(t *testing.T) {
	t.Parallel()
	seedArmed := func(t *testing.T) (*Server, *fixture, p.Project, p.Job) {
		t.Helper()
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.started(j.Claim); err != nil {
			t.Fatal(err)
		}
		propose(t, s, j.Claim, j.Digest, "work", "new body")
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal.Question, d.Proposal.Waiting = "ask-1", true
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-1", Text: "请确认正文修改？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "请确认正文修改",
			FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
			t.Fatal(err)
		}
		d, err = readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Result == nil || d.Result.WaitID != "ask-1" || !d.Proposal.Waiting {
			t.Fatalf("the ask must be armed first: %+v waiting=%v %v", d.Result, d.Proposal.Waiting, err)
		}
		return s, f, pr, j
	}
	t.Run("later finish on another ask clears the flag", func(t *testing.T) {
		// The second round ends on a fresh Lead question while the previous
		// round's proposal ask is still flagged waiting — the reviewer's
		// probe: without the fix the new fact is hijacked by ask-1.
		s, f, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal = &proposal{Title: "old", Body: "old body", Base: j.Digest, ID: "prop-1", Question: "ask-1", Waiting: true, At: time.Now().UTC()}
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-2", Text: "改用预发布环境吗？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		cs, _ := f.Comments(ctx, j.Issue.ID)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "等待环境确认",
			FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}); err != nil {
			t.Fatal(err)
		}
		d, err = readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Proposal.Waiting {
			t.Fatal("the replaced round must clear the proposal's waiting flag")
		}
		if d.Result == nil || d.Result.WaitID != "ask-2" || d.Result.Question != "改用预发布环境吗？" {
			t.Fatalf("the new ask's identity must bind: %+v", d.Result)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Result == nil || it.Result.WaitID != "ask-2" || it.Result.Question != "改用预发布环境吗？" {
			t.Fatalf("the stale ask-1 identity must not surface: %+v %v", it.Result, err)
		}
	})
	t.Run("later failed finish clears the flag", func(t *testing.T) {
		s, _, pr, j := currentQuestionTestSetup(t)
		ctx := t.Context()
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		d.Proposal = &proposal{Title: "old", Body: "old body", Base: j.Digest, ID: "prop-1", Question: "ask-1", Waiting: true, At: time.Now().UTC()}
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "ask-2", Text: "改用预发布环境吗？", NeedsInput: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "构建失败"}); err != nil {
			t.Fatal(err)
		}
		d, err = readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Proposal.Waiting {
			t.Fatal("a failed finish rewrote the hold off the ask and must clear the waiting flag")
		}
		// The stale ask identity no longer authorizes an action either.
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("ask-1")}); err == nil || !strings.Contains(err.Error(), "待答复") {
			t.Fatalf("the cleared ask must not authorize a bound action: %v", err)
		}
	})
	t.Run("withdrawn round clears the flag", func(t *testing.T) {
		s, f, pr, j := seedArmed(t)
		ctx := t.Context()
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply",
			Text: "换个做法", Source: "web"}); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Proposal == nil || d.Proposal.Waiting {
			t.Fatalf("the withdrawn round must clear the waiting flag: %+v", d.Proposal)
		}
		if d.Result != nil || d.Hold != "" {
			t.Fatalf("the withdrawal must clear the hold and its fact: hold=%s result=%+v", d.Hold, d.Result)
		}
		if len(f.comments[j.Issue.ID]) != 2 {
			t.Fatalf("the withdrawal reply must land once: %+v", f.comments[j.Issue.ID])
		}
	})
}

package server

import (
	"strings"
	"testing"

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
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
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
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "answer",
			Source: "web", ExpectedWaitID: wsp("")}); err == nil {
			t.Fatalf("an explicit no-wait expectation must refuse while a question waits: %v", err)
		}
		if len(f.comments[j.Issue.ID]) != 0 {
			t.Fatalf("no comment may be written on refusal: %+v", f.comments[j.Issue.ID])
		}
	})
}

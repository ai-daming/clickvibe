package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type approvalDeliveryHost struct {
	*gateHost
	mergeVerdict string
	reviewed     func()
}

func (h *approvalDeliveryHost) Merge(ctx context.Context, pr p.PR) error {
	if h.mergeVerdict != "" {
		return checkError(h.mergeVerdict)
	}
	return h.fixture.Merge(ctx, pr)
}

func (h *approvalDeliveryHost) RecordReview(ctx context.Context, pr p.PR, r p.Review) error {
	err := h.fixture.RecordReview(ctx, pr, r)
	if h.reviewed != nil {
		h.reviewed()
	}
	return err
}

func setupApprovalDelivery(t *testing.T) (*Server, *approvalDeliveryHost, p.Project) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	pr.ProtectedPaths = []string{"protected.txt"}
	h := &approvalDeliveryHost{gateHost: &gateHost{fixture: f}}
	s.hosts[pr.Name] = h
	return restart(t, s, pr), h, pr
}

func approvalDeliveryResult(t *testing.T, s *Server, files map[string]string) (p.Job, p.Result) {
	t.Helper()
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Queue != nil {
		t.Fatalf("expected a new ordinary claim: %+v %v", j, err)
	}
	parent := j.Head
	if parent == "" {
		parent = j.Base
	}
	head := approvalCommit(t, j.Project, parent, "candidate", files)
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
	return j, p.Result{Status: "ready", Head: head, Summary: "ready",
		Review: p.Review{Decision: "approve", Message: "reviewed", Head: head, Base: j.Base, Digest: j.Digest}}
}

// After the initial gate passed, CI can still fail on the merge-time read.
// This withdraws the approved delivery entirely, just like other rework.
func approveBeforeCIFix(t *testing.T, s *Server, h *approvalDeliveryHost, credentialed bool) (p.Job, p.Result) {
	t.Helper()
	ctx := t.Context()
	j, r := approvalDeliveryResult(t, s, map[string]string{"protected.txt": "approved"})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	h.mergeVerdict = "failed"
	a := p.Action{Project: j.Project.Name, Issue: j.Issue.ID, Head: r.Head, Action: "approve"}
	if credentialed {
		a.Source, a.Actor, a.RequestID = "web", "web:basic:alice", "approve-original"
	}
	if err := s.Act(ctx, a); err == nil {
		t.Fatal("merge reported success despite failed CI")
	}
	d := readDecisionOr(t, ctx, j.Project, j.Issue.ID)
	if d.Delivery != nil || d.Handoff == nil || d.Handoff.Head != r.Head || h.merges != 0 {
		t.Fatalf("expected a CI fix handoff: %+v", d)
	}
	return j, r
}

func TestOrdinaryDeliveryInheritsApprovalThroughReworkAndRecovery667(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, h, pr := setupApprovalDelivery(t)
	j, original := approveBeforeCIFix(t, s, h, true)
	h.issues[0].Body = "revised acceptance"
	addFeedback(h.fixture, j.Issue.ID, "Review the CI repair too")
	s = restart(t, s, pr)
	next, r := approvalDeliveryResult(t, s, map[string]string{"fix.txt": "repair"})
	bad := r
	bad.Review.Digest = original.Review.Digest
	if err := s.Finish(ctx, next.Claim, bad); err != nil {
		t.Fatal(err)
	}
	if h.records != 1 || h.merges != 0 {
		t.Fatal("the old review was reused for changed requirements")
	}
	next, r = approvalDeliveryResult(t, s, map[string]string{"fix.txt": "reviewed repair"})
	h.mergeVerdict = "pending"
	if err := s.Finish(ctx, next.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Delivery == nil || d.Delivery.Pending != "checks" || d.Delivery.Approval == nil ||
		d.Delivery.Approval.Head != original.Head || h.records != 2 || h.merges != 0 {
		t.Fatalf("expected inherited approval, new review and pending CI: %+v", d)
	}
	s = restart(t, s, pr)
	h.mergeVerdict = ""
	advanceClock(t, s, time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.merges != 1 || !h.issues[0].Closed || h.pr.Head != r.Head {
		t.Fatalf("new candidate did not merge after its CI passed: %+v", h.pr)
	}
	events := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	audit := findAudit(events, "approval/noted")
	if audit == nil || audit.Candidate != r.Head || !strings.Contains(audit.Text, original.Head) ||
		!strings.Contains(audit.Text, original.Review.Base) || audit.Audit == nil ||
		audit.Audit.RequestID != "approve-original" || audit.Audit.Source != "web" ||
		audit.Audit.Actor != "web:basic:alice" || audit.Audit.Version != r.Review.Base {
		t.Fatalf("missing inheritance provenance: %+v", audit)
	}
}

func TestOrdinaryDeliveryApprovalReasonWaitsForCI667(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason   string
		credentialed   bool
		changePolicy   func(*p.Project)
		changeContents bool
		removeTree     bool
	}{
		{name: "changed protected content", reason: "不一致", credentialed: true, changeContents: true},
		{name: "legacy action without credentials", reason: "缺少可核验"},
		{name: "whole delivery required by policy", reason: "整份业务改动", credentialed: true,
			changePolicy: func(pr *p.Project) { pr.ProtectedBranches = []string{pr.Base} }},
		{name: "unreadable git tree", reason: "受保护路径核验失败", credentialed: true, removeTree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, h, pr := setupApprovalDelivery(t)
			j, _ := approveBeforeCIFix(t, s, h, tc.credentialed)
			if tc.changePolicy != nil {
				tc.changePolicy(&pr)
			}
			s = restart(t, s, pr)
			h.mergeVerdict = ""
			files := map[string]string{"fix.txt": "repair"}
			if tc.changeContents {
				files["protected.txt"] = "changed"
			}
			next, r := approvalDeliveryResult(t, s, files)
			if tc.removeTree {
				tree := gitTest(t, pr.Path, "rev-parse", r.Head+"^{tree}")
				if err := os.Remove(filepath.Join(pr.Path, ".git", "objects", tree[:2], tree[2:])); err != nil {
					t.Fatal(err)
				}
			}
			h.verdict = "pending"
			if err := s.Finish(ctx, next.Claim, r); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Delivery.Authorized ||
				!strings.Contains(d.Delivery.ApprovalReason, tc.reason) || h.merges != 0 {
				t.Fatalf("expected a pending pre-approval CI check: %+v", d)
			}
			s = restart(t, s, pr)
			notice := make(chan p.Comment, 4)
			s.OnIssueMessage(func(_ p.Item, c p.Comment) { notice <- c })
			h.verdict = ""
			advanceClock(t, s, time.Minute)
			if _, err := s.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			item, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || item.Status != "approval" || !strings.Contains(item.Detail, tc.reason) || h.merges != 0 {
				t.Fatalf("expected fresh approval with its reason: %+v, %v", item, err)
			}
			a := item.Approval
			if a == nil || a.Source != "重审交付" || a.CIStatus != "passed" ||
				!strings.Contains(a.ReapprovalReason, tc.reason) {
				t.Fatalf("expected current reapproval facts: %+v", a)
			}
			if tc.changePolicy != nil && !strings.Contains(a.Reason, "目标分支 "+pr.Base) {
				t.Fatalf("expected the protected target branch reason: %+v", a)
			}
			if tc.removeTree {
				if a.Stats != nil || len(a.ProtectedPaths) != 0 {
					t.Fatalf("unreadable diff must leave optional facts absent: %+v", a)
				}
			} else if a.Stats == nil || a.Stats.Files != 2 ||
				len(a.ProtectedPaths) != 1 || a.ProtectedPaths[0] != "protected.txt" {
				t.Fatalf("expected current changes and actual hit: %+v", a)
			}
			if c := nextNotice(t, notice); !strings.Contains(c.Text, tc.reason) {
				t.Fatalf("approval notification lost its reason: %+v", c)
			}
			events := deliveryAuditEvents(t, s, pr, j.Issue.ID)
			var found bool
			for _, e := range events {
				if e.To == "approval/refused" && e.Candidate == r.Head && strings.Contains(e.Audit.Reason, tc.reason) {
					found = true
				}
			}
			if !found {
				t.Fatal("no audited refusal for the exact candidate")
			}
		})
	}
}

func TestOrdinaryDeliveryWithdrawsStaleApprovalGate667(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"pending", ""} {
		t.Run("CI verdict "+state, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, h, pr := setupApprovalDelivery(t)
			h.verdict = state
			j, r := approvalDeliveryResult(t, s, map[string]string{"protected.txt": "protected"})
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatal(err)
			}
			pr.ProtectedPaths = nil
			s = restart(t, s, pr)
			h.verdict = ""
			advanceClock(t, s, time.Minute)
			if _, err := s.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Delivery != nil || d.Handoff == nil || d.Handoff.Head != r.Head || h.merges != 0 {
				t.Fatalf("policy drift must withdraw the unapproved candidate: %+v", d)
			}
			next, checked := approvalDeliveryResult(t, s, map[string]string{"fix.txt": "checked under new policy"})
			if err := s.Finish(ctx, next.Claim, checked); err != nil {
				t.Fatal(err)
			}
			if h.merges != 1 || h.pr.Head != checked.Head || h.records != 2 {
				t.Fatalf("new policy should merge after a fresh review: %+v", h.pr)
			}
		})
	}
}

func TestOrdinaryInheritedApprovalRechecksFeedbackBeforeMerge667(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, h, pr := setupApprovalDelivery(t)
	j, _ := approveBeforeCIFix(t, s, h, true)
	h.mergeVerdict = ""
	next, r := approvalDeliveryResult(t, s, map[string]string{"fix.txt": "repair"})
	h.reviewed = func() { addFeedback(h.fixture, j.Issue.ID, "Please also verify the restart path") }
	if err := s.Finish(ctx, next.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Handoff == nil || d.Handoff.Head != r.Head || h.merges != 0 || h.records != 2 {
		t.Fatalf("the inherited approval merged without a review of late feedback: %+v", d)
	}
	h.reviewed = nil
	next, r = approvalDeliveryResult(t, s, map[string]string{"fix.txt": "verified restart"})
	if !strings.Contains(next.Feedback, "verify the restart path") {
		t.Fatal("the next reviewer cannot see the new feedback")
	}
	if err := s.Finish(ctx, next.Claim, r); err != nil || h.merges != 1 || h.pr.Head != r.Head || h.records != 3 {
		t.Fatalf("the reviewed rework should merge with the original approval: %v, PR %+v", err, h.pr)
	}
}

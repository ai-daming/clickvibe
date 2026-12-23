package server

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type approvalContextHost struct{ *fixture }

func (h *approvalContextHost) Publish(ctx context.Context, i p.Issue, branch, head, base, summary string) (p.PR, error) {
	pr, err := h.fixture.Publish(ctx, i, branch, head, base, summary)
	pr.URL = "https://github.com/example/project/pull/17"
	h.pr, h.prs[i.ID] = pr, pr
	return pr, err
}

func TestApprovalContextProtectedDeliveryAndLegacyHold(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.ProtectedPaths = []string{"docs/**", "untouched.txt"}
	s.hosts[pr.Name] = &approvalContextHost{f}
	s = restart(t, s, pr)
	if err := os.Mkdir(filepath.Join(pr.Path, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "docs/replaced.txt", "old\nline\n")
	advance(t, f, pr, "docs/previous.txt", "unchanged after rename\n")
	ctx := t.Context()
	j, r := approvalDeliveryResult(t, s, map[string]string{
		"docs/replaced.txt":    "replacement\n",
		"docs/with\tspace.txt": "one\ntwo\n",
		"outside.bin":          "\x00binary",
	})
	gitTest(t, pr.Path, "mv", "docs/previous.txt", "docs/renamed.txt")
	gitTest(t, pr.Path, "commit", "--amend", "--no-edit")
	r.Head = gitTest(t, pr.Path, "rev-parse", "HEAD")
	r.Review.Head = r.Head
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)
	r.Summary = "完成交付，测试目录 " + filepath.Join(pr.Path, "private-dir") + " token=sample-secret"
	r.Review.Message = "审查确认，日志位于：`/tmp/private-review.log`"
	r.Review.Acceptance = "验收条件全部满足"
	r.Review.Round, r.Review.Reviewer, r.Review.Guidance = 1, "builtin", "test-guidance"
	if response := execCall(t, s, "review", j.Claim, r.Review); response.Code != 200 {
		t.Fatalf("record formal review: %d %s", response.Code, response.Body.String())
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	s = restart(t, s, pr)
	item, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || item.Status != "approval" || item.PR.URL != "https://github.com/example/project/pull/17" {
		t.Fatalf("expected approval and the verified PR URL: %+v, %v", item, err)
	}
	a := item.Approval
	if a == nil || a.Source != "首次交付" || a.ReapprovalReason != "" || a.CIStatus != "" ||
		!strings.Contains(a.Reason, "命中受保护路径") ||
		!reflect.DeepEqual(a.ProtectedPaths, []string{"docs/previous.txt", "docs/renamed.txt", "docs/replaced.txt", "docs/with\tspace.txt"}) ||
		a.Stats == nil || *a.Stats != (p.ApprovalStats{Files: 4, Additions: 3, Deletions: 2}) {
		t.Fatalf("expected exact candidate stats and protected matches: %+v", a)
	}
	if !strings.Contains(a.DeliverySummary, "完成交付") || !strings.Contains(a.ReviewSummary, "审查确认") ||
		!strings.Contains(a.ReviewSummary, r.Review.Acceptance) {
		t.Fatalf("missing candidate summaries: %+v", a)
	}
	for _, secret := range []string{pr.Path, "private-dir", "sample-secret", "/tmp/private-review.log"} {
		if strings.Contains(a.DeliverySummary+a.ReviewSummary, secret) {
			t.Fatal("approval summary leaked an internal path or credential")
		}
	}

	if err := s.Act(ctx, p.Action{Action: "pause", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatal(err)
	}
	paused, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || paused.Status != "paused" || paused.Approval != nil {
		t.Fatalf("approval leaked into paused item: %+v, %v", paused, err)
	}
	if err := s.Act(ctx, p.Action{Action: "resume", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || resumed.Status != "approval" || !reflect.DeepEqual(resumed.Approval, a) {
		t.Fatalf("resume lost approval facts for the same candidate: %+v, %v", resumed.Approval, err)
	}
	changedPolicy := pr
	changedPolicy.Manual = true
	stale, err := restart(t, s, changedPolicy).Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || stale.Approval != nil || stale.Detail != deliveryRulesChanged {
		t.Fatalf("outdated approval facts after the policy changed: %+v, %v", stale, err)
	}
	f.issues[0].Body = "updated acceptance criteria"
	stale, err = s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || stale.Approval != nil || stale.Detail != issueEdited {
		t.Fatalf("outdated approval facts after the issue changed: %+v, %v", stale, err)
	}
	f.issues[0].Body = j.Issue.Body

	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	d.Delivery.ApprovalContext = nil
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || legacy.Status != "approval" || legacy.Approval != nil {
		t.Fatalf("legacy approval did not read back: %+v, %v", legacy, err)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil || f.merges != 1 {
		t.Fatalf("legacy approval did not merge the candidate: %v", err)
	}
}

func TestApprovalContextMissingStatsDoesNotStopApproval(t *testing.T) {
	t.Parallel()
	s, h, pr := setupApprovalDelivery(t)
	ctx := t.Context()
	j, r := approvalDeliveryResult(t, s, map[string]string{"protected.txt": "candidate stats unavailable"})
	blob := gitTest(t, pr.Path, "rev-parse", r.Head+":protected.txt")
	h.reviewed = func() {
		if err := os.Remove(filepath.Join(pr.Path, ".git", "objects", blob[:2], blob[2:])); err != nil {
			t.Fatal(err)
		}
	}
	notice := make(chan p.Item, 4)
	s.OnIssueMessage(func(item p.Item, _ p.Comment) { notice <- item })
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	var item p.Item
	select {
	case item = <-notice:
	case <-time.After(5 * time.Second):
		t.Fatal("approval notification was not sent")
	}
	a := item.Approval
	if item.Status != "approval" || a == nil || a.Stats != nil || a.CIStatus != "passed" ||
		!reflect.DeepEqual(a.ProtectedPaths, []string{"protected.txt"}) {
		t.Fatalf("expected an approval notification with all verified facts except stats: %+v, %+v", item, a)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil || h.merges != 1 {
		t.Fatalf("stats failure stopped approval: %v", err)
	}
}

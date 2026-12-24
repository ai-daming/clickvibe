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
	// The per-file detail is bound to the exact candidate and matches the stats.
	if a.Head != r.Head || a.Base != j.Base || a.DetailUnavailable != "" {
		t.Fatalf("expected candidate-bound per-file detail: %+v", a)
	}
	wantFiles := map[string]p.ApprovalFileChange{
		"docs/renamed.txt":     {Path: "docs/renamed.txt"}, // pure rename, no line changes
		"docs/replaced.txt":    {Path: "docs/replaced.txt", Additions: 1, Deletions: 2},
		"docs/with\tspace.txt": {Path: "docs/with\tspace.txt", Additions: 2, Deletions: 0},
		"outside.bin":          {Path: "outside.bin", Binary: true},
	}
	if len(a.Files) != len(wantFiles) {
		t.Fatalf("expected %d per-file entries, got %+v", len(wantFiles), a.Files)
	}
	for _, got := range a.Files {
		want, ok := wantFiles[got.Path]
		if !ok || got != want {
			t.Fatalf("unexpected per-file entry %+v (want %+v)", got, want)
		}
	}
	if a.Files[0].Path != "docs/renamed.txt" {
		t.Fatalf("expected Git's numstat order to be preserved: %+v", a.Files)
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
	// The failure keeps the candidate binding and existing facts, explains why
	// the file detail is missing, and never echoes Git's stderr.
	if a.Head != r.Head || a.Base != j.Base || a.Files != nil || a.DetailUnavailable != "无法读取该候选的逐文件变更，版本比较失败" {
		t.Fatalf("expected an explained per-file detail gap for the same candidate: %+v", a)
	}
	// The hint must not point at facts that may also be missing.
	if strings.Contains(a.DetailUnavailable, "变更统计") || strings.Contains(a.DetailUnavailable, "PR") {
		t.Fatalf("the detail gap must not reference possibly-missing stats or PR: %q", a.DetailUnavailable)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil || h.merges != 1 {
		t.Fatalf("stats failure stopped approval: %v", err)
	}
}

// Approve binds the optional candidate baseline the Web Console showed. With
// the same head but a changed baseline, an approval that carries the stale
// seen baseline is refused with the existing rejected-audit path instead of
// recording the unseen baseline; a matching base and the legacy omitted-base
// call are both accepted.
func TestApproveBindsOptionalSeenBase(t *testing.T) {
	t.Run("stale seen baseline refused", func(t *testing.T) {
		s, f, pr, _ := setup(t, true)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		altBase := approvalCommit(t, pr, j.Base, "alternate baseline", map[string]string{"alt.txt": "alt"})
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Delivery == nil || d.Delivery.PR.Head != r.Head || d.Delivery.PR.Base != j.Base {
			t.Fatalf("unexpected candidate binding before drift: %+v", d.Delivery)
		}
		// The baseline moved while the head stayed identical.
		d.Delivery.PR.Base = altBase
		if d.Delivery.ApprovalContext != nil {
			d.Delivery.ApprovalContext.Base = altBase
		}
		if err := d.save(ctx, pr, j.Issue.ID); err != nil {
			t.Fatal(err)
		}
		stale := p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head, Base: j.Base,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-base-stale"}
		err := s.Act(ctx, stale)
		if err == nil || !strings.Contains(err.Error(), "approval requires the currently reviewed candidate baseline") {
			t.Fatalf("stale seen baseline must refuse: %v", err)
		}
		if f.merges != 0 || f.closes != 0 {
			t.Fatalf("a stale baseline must not deliver: %+v", f)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.Approval != nil || len(d.HumanApprovals) != 0 {
			t.Fatalf("a stale baseline must not authorize or record the unseen base: %+v", d)
		}
		es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "approve")
		if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "rejected" || es[0].Candidate != r.Head ||
			!strings.Contains(es[0].Audit.Reason, "baseline") ||
			!strings.Contains(es[0].Audit.Effect, r.Head) || !strings.Contains(es[0].Audit.Effect, altBase) {
			t.Fatalf("stale baseline rejection audit: %+v", es)
		}
	})
	for _, tc := range []struct {
		name     string
		seenBase bool
	}{
		{"matching seen baseline accepted", true},
		{"legacy omitted base accepted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, _ := setup(t, true)
			ctx := t.Context()
			j, r := ready(t, s)
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatal(err)
			}
			base := ""
			if tc.seenBase {
				base = j.Base
			}
			a := p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head, Base: base,
				Source: "web", Actor: "web:basic:alice", RequestID: "req-base-ok"}
			if err := s.Act(ctx, a); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if f.merges != 1 || f.closes != 1 {
				t.Fatalf("%s must deliver once: %+v", tc.name, f)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Delivery == nil || d.Delivery.Approval == nil || d.Delivery.Approval.Head != r.Head ||
				d.Delivery.Approval.Base != j.Base {
				t.Fatalf("%s must record the approved head and baseline: %+v", tc.name, d.Delivery)
			}
		})
	}
}

func TestApprovalContextFollowsNewCandidate(t *testing.T) {
	s, h, pr := setupApprovalDelivery(t)
	ctx := t.Context()
	j1, r1 := approvalDeliveryResult(t, s, map[string]string{"protected.txt": "first candidate\n"})
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	first, err := s.Item(ctx, pr.Name, j1.Issue.ID)
	if err != nil || first.Status != "approval" || first.Approval == nil {
		t.Fatalf("expected the first candidate to wait for approval: %+v %v", first, err)
	}
	a := first.Approval
	if a.Head != r1.Head || a.Base != j1.Base ||
		!reflect.DeepEqual(a.Files, []p.ApprovalFileChange{{Path: "protected.txt", Additions: 1}}) {
		t.Fatalf("expected the first candidate's file detail: %+v", a)
	}

	// A failed merge sends the work back; the reworked candidate must get its
	// own file detail instead of reusing the old one.
	h.mergeVerdict = "failed"
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j1.Issue.ID, Head: r1.Head}); err == nil {
		t.Fatal("merge reported success despite failed CI")
	}
	h.mergeVerdict = ""
	j2, r2 := approvalDeliveryResult(t, s, map[string]string{
		"protected.txt": "second candidate\nmore\n",
		"notes.bin":     "\x00\x01",
	})
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	second, err := s.Item(ctx, pr.Name, j2.Issue.ID)
	if err != nil || second.Status != "approval" || second.Approval == nil {
		t.Fatalf("expected the reworked candidate to wait for approval again: %+v %v", second, err)
	}
	a2 := second.Approval
	if a2.Head != r2.Head || a2.Head == r1.Head || a2.Source != "重审交付" || a2.ReapprovalReason == "" {
		t.Fatalf("expected the reworked candidate's own binding: %+v", a2)
	}
	if *a2.Stats != (p.ApprovalStats{Files: 2, Additions: 2}) || a2.DetailUnavailable != "" ||
		!reflect.DeepEqual(a2.Files, []p.ApprovalFileChange{
			{Path: "notes.bin", Binary: true},
			{Path: "protected.txt", Additions: 2},
		}) {
		t.Fatalf("expected the second candidate's file detail: %+v", a2)
	}
}

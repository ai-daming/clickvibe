package server

import (
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func approvalCommit(t *testing.T, pr p.Project, parent, message string, files map[string]string) string {
	t.Helper()
	gitTest(t, pr.Path, "checkout", "--detach", parent)
	for name, content := range files {
		candidateFile(t, pr, name, content)
	}
	gitTest(t, pr.Path, "commit", "--allow-empty", "-m", message)
	return gitTest(t, pr.Path, "rev-parse", "HEAD")
}

func approvalToRecord(pr p.Project, base, head string) (decision, p.Action) {
	d := decision{Hold: "approval", Delivery: &delivery{
		Issue: "667", Policy: policy(pr), PR: p.PR{Head: head, Base: base},
	}}
	return d, p.Action{
		Action: "approve", Project: pr.Name, Issue: "667", Head: head,
		Source: "web", Actor: "web:basic:alice", RequestID: "approved-667",
	}
}

func TestHumanApprovalReuseProtectedDiff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pr := p.Project{Name: "demo", Path: testRepo(t), Base: "main", ProtectedPaths: []string{"protected.txt", "also.txt"}}
	base := approvalCommit(t, pr, seed.base, "base", map[string]string{"protected.txt": "before"})
	original := approvalCommit(t, pr, base, "original", map[string]string{"protected.txt": "after", "also.txt": "added", "outside.txt": "old"})
	d, action := approvalToRecord(pr, base, original)
	if err := recordHumanApproval(ctx, pr, &d, action); err != nil {
		t.Fatal(err)
	}
	newBase := approvalCommit(t, pr, base, "target advanced", map[string]string{"target.txt": "target change"})
	rework := approvalCommit(t, pr, newBase, "rework", map[string]string{"protected.txt": "after", "also.txt": "added", "outside.txt": "new"})
	later := approvalCommit(t, pr, rework, "CI fix", map[string]string{"outside.txt": "fixed"})
	changed := approvalCommit(t, pr, later, "changed content", map[string]string{"protected.txt": "different"})
	if got := judgeHumanApproval(ctx, pr, &d, newBase, changed, nil); !got.NeedsApproval || got.Inherited != nil {
		t.Fatalf("unapproved protected content was accepted: %+v", got)
	}
	missing := approvalCommit(t, pr, newBase, "removed protected change", map[string]string{"outside.txt": "fixed"})
	partial := approvalCommit(t, pr, missing, "one protected change remains", map[string]string{"also.txt": "added"})
	differentBase := approvalCommit(t, pr, newBase, "target edited protected file", map[string]string{"protected.txt": "different before"})
	sameResult := approvalCommit(t, pr, differentBase, "same resulting file", map[string]string{"protected.txt": "after", "also.txt": "added"})
	gitTest(t, pr.Path, "checkout", "--detach", later)
	gitTest(t, pr.Path, "update-index", "--chmod=+x", "protected.txt")
	gitTest(t, pr.Path, "commit", "-m", "changed mode")
	mode := gitTest(t, pr.Path, "rev-parse", "HEAD")

	// A different human approval can coexist with the old one. Revisions
	// matching either scope are still recognized after a reload.
	d.Delivery.PR.Head, d.Delivery.PR.Base = changed, newBase
	another := action
	another.Head, another.Source, another.Actor = changed, "feishu", "feishu:ou_alice"
	another.RequestID, another.MessageID = "om_667", "om_667"
	if err := recordHumanApproval(ctx, pr, &d, another); err != nil {
		t.Fatal(err)
	}
	d.Delivery, d.Hold = nil, ""
	if err := d.save(ctx, pr, action.Issue); err != nil {
		t.Fatal(err)
	}
	reloaded, err := readDecision(ctx, pr, action.Issue)
	if err != nil {
		t.Fatal(err)
	}
	other, err := readDecision(ctx, pr, "another-issue")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		base, head     string
		paths          []string
		d              *decision
		origin, reason string
	}{
		{"ordinary rework", newBase, rework, pr.ProtectedPaths, &reloaded, original, ""},
		{"CI fix after rework", newBase, later, pr.ProtectedPaths, &reloaded, original, ""},
		{"another approved scope", newBase, changed, pr.ProtectedPaths, &reloaded, changed, ""},
		{"mode changed", newBase, mode, pr.ProtectedPaths, &reloaded, "", "不一致"},
		{"different preimage", differentBase, sameResult, pr.ProtectedPaths, &reloaded, "", "不一致"},
		{"policy expanded", base, original, []string{"protected.txt", "also.txt", "outside.txt"}, &reloaded, "", "不一致"},
		{"original change disappeared with another gate", newBase, partial, pr.ProtectedPaths, &reloaded, "", "不一致"},
		{"original change disappeared with no gate", newBase, missing, pr.ProtectedPaths, &reloaded, "", ""},
		{"another issue", newBase, rework, pr.ProtectedPaths, &other, "", "凭据"},
		{"current Git read failed", newBase, strings.Repeat("a", 40), pr.ProtectedPaths, &reloaded, "", "核验失败"},
		{"malformed path pattern", newBase, rework, []string{"["}, &reloaded, "", "核验失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := pr
			current.ProtectedPaths = tc.paths
			got := judgeHumanApproval(ctx, current, tc.d, tc.base, tc.head, nil)
			if got.NeedsApproval != (tc.reason != "") || (got.Inherited != nil) != (tc.origin != "") ||
				!strings.Contains(got.Reason, tc.reason) || (tc.reason == "" && got.Reason != "") {
				t.Fatalf("approval judgment = %+v", got)
			}
			if got.Inherited == nil {
				return
			}
			want, wantBase := action, base
			if tc.origin == changed {
				want, wantBase = another, newBase
			}
			if got.Inherited.Head != want.Head || got.Inherited.Base != wantBase ||
				got.Inherited.Actor != want.Actor || got.Inherited.RequestID != want.RequestID ||
				got.Inherited.MessageID != want.MessageID {
				t.Fatalf("approval origin changed: %+v", got.Inherited)
			}
		})
	}
	t.Run("another project sharing the checkout", func(t *testing.T) {
		current := pr
		current.Name = "other-project"
		got := judgeHumanApproval(ctx, current, &reloaded, newBase, rework, nil)
		if !got.NeedsApproval || got.Inherited != nil {
			t.Fatalf("approval escaped its project: %+v", got)
		}
	})
}

func TestHumanApprovalReuseRejectsUnverifiableReceipts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pr := p.Project{Name: "demo", Path: testRepo(t), Base: "main", ProtectedPaths: []string{"protected.txt"}}
	head := approvalCommit(t, pr, seed.base, "change", map[string]string{"protected.txt": "protected"})
	d, action := approvalToRecord(pr, seed.base, head)
	d.Delivery.Approval = &approvalTrace{Head: head, Base: seed.base, Source: action.Source, Actor: action.Actor, RequestID: action.RequestID}
	if got := judgeHumanApproval(ctx, pr, &d, seed.base, head, nil); !got.NeedsApproval || got.Inherited != nil {
		t.Fatalf("legacy delivery receipt carried into rework: %+v", got)
	}
	for _, tc := range []struct {
		name string
		edit func(*decision, *p.Action)
	}{
		{"wrong issue", func(_ *decision, a *p.Action) { a.Issue = "other" }},
		{"wrong project", func(_ *decision, a *p.Action) { a.Project = "other" }},
		{"wrong head", func(_ *decision, a *p.Action) { a.Head = seed.base }},
		{"wrong base", func(_ *decision, a *p.Action) { a.Base = strings.Repeat("b", 40) }},
		{"wrong action", func(_ *decision, a *p.Action) { a.Action = "resume" }},
		{"wrong hold", func(d *decision, _ *p.Action) { d.Hold = "paused" }},
		{"changed delivery policy", func(d *decision, _ *p.Action) { d.Delivery.Policy = "old" }},
		{"unknown channel", func(_ *decision, a *p.Action) { a.Source = "" }},
		{"bad baseline", func(d *decision, _ *p.Action) { d.Delivery.PR.Base = strings.Repeat("a", 40) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, action := approvalToRecord(pr, seed.base, head)
			tc.edit(&d, &action)
			if err := recordHumanApproval(ctx, pr, &d, action); err == nil || len(d.HumanApprovals) != 0 {
				t.Fatalf("recorded an unprovable approval: %+v, err = %v", d.HumanApprovals, err)
			}
		})
	}
}

func TestHumanApprovalReuseWholeGateRequiresVerifiedQueueSynthesis(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, pr := range []p.Project{{Manual: true}, {ProtectedBranches: []string{"main"}}} {
		pr.Name, pr.Path, pr.Base = "demo", testRepo(t), "main"
		pr.ProtectedPaths = []string{"protected.txt"}
		original := approvalCommit(t, pr, seed.base, "origin", map[string]string{"outside.txt": "original"})
		newBase := approvalCommit(t, pr, seed.base, "target advanced", map[string]string{"target.txt": "target change"})
		same := approvalCommit(t, pr, newBase, "same change", map[string]string{"outside.txt": "original"})
		changed := approvalCommit(t, pr, same, "changed business scope", map[string]string{"outside.txt": "different"})
		d, action := approvalToRecord(pr, seed.base, original)
		slot := &laneSlot{Issue: action.Issue, Head: original, Base: seed.base, Policy: policy(pr),
			Review: p.Review{Head: original, Base: seed.base}, Approval: &approvalTrace{
				Head: original, Base: seed.base, Source: action.Source, Actor: action.Actor, RequestID: action.RequestID,
			}}
		d.Lane = slot
		if got := judgeHumanApproval(ctx, pr, &d, newBase, same, nil); !got.NeedsApproval || got.Inherited != nil {
			t.Fatalf("branch-wide gate authorized ordinary rework: %+v", got)
		}
		if got := judgeHumanApproval(ctx, pr, &d, newBase, same, slot); got.NeedsApproval || got.Inherited == nil {
			t.Fatalf("branch-wide gate refused identical verified queue change: %+v", got)
		}
		if got := judgeHumanApproval(ctx, pr, &d, newBase, changed, slot); !got.NeedsApproval || got.Inherited != nil || !strings.Contains(got.Reason, "业务改动") {
			t.Fatalf("branch-wide gate authorized changed business scope: %+v", got)
		}
	}
}

func TestHumanApprovalReuseUsesCompleteGitDelta(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pr := p.Project{Name: "demo", Path: testRepo(t), Base: "main", ProtectedPaths: []string{"dependency", "protected.txt"}}
	candidateFile(t, pr, "protected.txt", "protected")
	gitTest(t, pr.Path, "update-index", "--add", "--cacheinfo", "160000,"+seed.head+",dependency")
	gitTest(t, pr.Path, "commit", "-m", "set protected file and gitlink")
	head := gitTest(t, pr.Path, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "config", "diff.ignoreSubmodules", "all")
	d, action := approvalToRecord(pr, seed.base, head)
	if err := recordHumanApproval(ctx, pr, &d, action); err != nil {
		t.Fatal(err)
	}

	writeWorkFile(t, pr.Path, "diff-order", "protected.txt\n")
	gitTest(t, pr.Path, "config", "diff.orderFile", filepath.Join(pr.Path, "diff-order"))
	if got := judgeHumanApproval(ctx, pr, &d, seed.base, head, nil); got.NeedsApproval || got.Inherited == nil {
		t.Fatalf("Git output order changed approval of identical entries: %+v", got)
	}

	gitTest(t, pr.Path, "update-index", "--cacheinfo", "160000,"+seed.base+",dependency")
	gitTest(t, pr.Path, "commit", "-m", "change protected gitlink")
	head = gitTest(t, pr.Path, "rev-parse", "HEAD")
	if got := judgeHumanApproval(ctx, pr, &d, seed.base, head, nil); !got.NeedsApproval || got.Inherited != nil {
		t.Fatalf("a changed protected gitlink escaped approval: %+v", got)
	}
}

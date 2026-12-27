package host

import (
	"context"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestLocalReadPRExactNumber reads one specific PR back by its recorded
// reference and checks that the mapped truth comes from the PR's own
// record: the target branch and the base commit it recorded at publish
// time, not the project's configured tip (#992). Ordinary Lookup is
// exercised unchanged in TestLocalPublishReviewMergeClose.
func TestLocalReadPRExactNumber(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	reader, ok := h.(protocol.PRReader)
	if !ok {
		t.Fatal("local host must implement protocol.PRReader")
	}
	ctx := context.Background()

	issue, err := h.Create(ctx, "Fix the login bug", "steps", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	base, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	branch := "worker/fix-login"
	head := commitOnBranch(t, p.Path, branch, "fix.txt", "fixed")
	pr, err := h.Publish(ctx, issue, branch, head, base, "fix the login bug")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	got, err := reader.ReadPR(ctx, issue.ID, pr.ID)
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if got.ID != pr.ID || got.Branch != branch || got.Head != head {
		t.Fatalf("ReadPR identity = %+v, want PR %q at head %s", got, pr.ID, head)
	}
	// The base the PR itself recorded, even though the target has since
	// moved on: advance main and re-read.
	commitOnBranch(t, p.Path, "main", "other.txt", "later")
	if got.Base != base {
		t.Fatalf("ReadPR base = %s, want the recorded baseline %s", got.Base, base)
	}
	if got.BaseBranch != p.Base {
		t.Fatalf("ReadPR base branch = %q, want the PR's own target %q", got.BaseBranch, p.Base)
	}
	// An open PR carries no merge-result commit: the platform has not
	// merged it, and nothing may stand in for that fact.
	if got.MergeCommit != "" {
		t.Fatalf("ReadPR merge commit = %q, want empty before the merge", got.MergeCommit)
	}
	// After the merge, the platform's own record supplies the exact
	// merge-result fact a resume verification judges (#992).
	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if got, err = reader.ReadPR(ctx, issue.ID, pr.ID); err != nil {
		t.Fatalf("ReadPR after merge: %v", err)
	}
	if !got.Merged || got.MergeCommit == "" {
		t.Fatalf("ReadPR after merge = %+v, want merged with a recorded merge result", got)
	}
	tip, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	if !isAncestor(p.Path, got.MergeCommit, tip) {
		t.Fatalf("recorded merge result %s must sit in the target history (tip %s)", got.MergeCommit, tip)
	}

	// A reference that names no readable PR of this issue reads as absent.
	for _, tc := range []struct{ name, issueID, id string }{
		{"unknownID", issue.ID, "deadbeefdead"},
		{"otherIssue", "no-such-issue", pr.ID},
	} {
		if got, err := reader.ReadPR(ctx, tc.issueID, tc.id); err != nil || got.ID != "" || got.Branch != "" {
			t.Fatalf("%s: ReadPR = %+v (err %v), want an absent PR", tc.name, got, err)
		}
	}
}

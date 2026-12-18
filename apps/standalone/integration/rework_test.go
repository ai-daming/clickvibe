package integration

import (
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestLocalReviewReworkAndExternalMerge(t *testing.T) {
	pr := repo(t)
	pr.Manual = true
	ctx := t.Context()
	archive := t.TempDir()
	s, h := open(t, pr, archive)
	i, e := s.Create(ctx, pr.Name, "export", "one file", "rework")
	if e != nil {
		t.Fatal(e)
	}
	submit := func(content string) (string, string) {
		t.Helper()
		j, e := s.Claim(ctx)
		if e != nil || j.Claim == "" {
			t.Fatal(e, j)
		}
		from := j.Base
		if j.Head != "" {
			from = j.Head
		}
		wt := t.TempDir()
		git(t, pr.Path, "worktree", "add", "--detach", wt, from)
		if e := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte(content), 0600); e != nil {
			t.Fatal(e)
		}
		git(t, wt, "add", "feature.txt")
		git(t, wt, "commit", "-m", "new revision")
		sha := git(t, wt, "rev-parse", "HEAD")
		git(t, pr.Path, "worktree", "remove", wt)
		git(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, sha, j.Head)
		if e := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: sha, Summary: "ready", Evidence: "feature verified", Review: p.Review{Decision: "approve", Message: "verified", Head: sha, Base: j.Base, Digest: j.Digest}}); e != nil {
			t.Fatal(e)
		}
		return sha, j.Branch
	}
	a, b := submit("first")
	old, e := h.Lookup(ctx, i.ID, b)
	if e != nil || old.Head != a {
		t.Fatal(old, e)
	}
	if e = s.Act(ctx, p.Action{Project: pr.Name, Issue: i.ID, Action: "reply", Text: "replace the first version"}); e != nil {
		t.Fatal(e)
	}
	c, b := submit("complete")
	current, e := h.Lookup(ctx, i.ID, b)
	if e != nil || current.ID != old.ID || current.Head != c {
		t.Fatal(current, e)
	}
	approve := p.Action{Project: pr.Name, Issue: i.ID, Action: "approve", Head: a}
	if err := s.Act(ctx, approve); err == nil {
		t.Fatal("old head accepted")
	}
	// External merge happened with a matching candidate. The approval must
	// not apply it a second time, but the Issue and PR need their receipts.
	git(t, pr.Path, "merge", "--ff-only", c)
	if j, e := s.Claim(ctx); e != nil || j.Claim != "" {
		t.Fatal(j, e)
	}
	verifyClosed(t, pr, i.ID, archive, b)
}

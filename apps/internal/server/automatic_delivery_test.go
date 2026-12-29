package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type concurrentMergeHost struct {
	*fixture
	remote string
}

func (h *concurrentMergeHost) Publish(ctx context.Context, i p.Issue, b, head, base, summary string) (p.PR, error) {
	if head == h.remote {
		return h.fixture.Publish(ctx, i, b, head, base, summary)
	}
	h.pr = p.PR{ID: "pr", Branch: b, Head: h.remote, Base: base}
	return p.PR{}, errors.New("github push branch: non-fast-forward")
}

func TestAutomaticDeliveryConcurrentMerge(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	tree := gitTest(t, pr.Path, "rev-parse", r.Head+"^{tree}")
	merge := func(msg string) string {
		return gitTest(t, pr.Path, "commit-tree", tree, "-p", seed.head, "-p", j.Base, "-m", msg)
	}
	r.Head = merge("local")
	r.Review.Head = r.Head
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)
	remote := merge("remote")
	s.hosts[pr.Name] = &concurrentMergeHost{f, remote}
	notices := make(chan p.Item, 4)
	s.OnIssueMessage(func(it p.Item, _ p.Comment) { notices <- it })
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	select {
	case it := <-notices:
		if it.Status != "available" || it.Progress.NeedsAction || it.Result != nil || it.QuestionID != "" {
			t.Fatal(it)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing release")
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Head != remote || next.Handoff == nil || next.Handoff.Head != r.Head || next.ResumeEvidence != "" || next.Recovery != nil || f.merges != 0 || f.records != 0 {
		t.Fatalf("expected fresh review on remote head, got %+v %v", next, err)
	}
	r.Head, r.Review.Head = remote, remote
	if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 || f.records != 1 || f.closes != 1 {
		t.Fatalf("delivery after re-review: %v %+v", err, f)
	}
}

func TestAutomaticDeliveryReceipts(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	i := f.issues[0]
	for _, stage := range []string{"publish", "review", "merge", "close", "gate"} {
		d := decision{Hold: "needs_input", Detail: "unconfirmed", Delivery: &delivery{Issue: i.ID, Pending: stage}}
		it := s.item(pr.Name, i, d)
		if it.Status != "blocked" || it.Progress.NeedsAction || it.WaitKind != stage || it.WaitText == "" || !strings.Contains(it.Reply(), it.WaitText) || it.Result != nil || it.QuestionID != "" {
			t.Fatalf("%s: %+v", stage, it)
		}
		d.Hold = "paused"
		if it = s.item(pr.Name, i, d); it.Status != "paused" || !it.Progress.NeedsAction {
			t.Fatal(it)
		}
	}
}

func TestAutomaticDeliveryDifferentMerges(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	tree := gitTest(t, pr.Path, "rev-parse", seed.head+"^{tree}")
	merge := func(tr, a, b string) string {
		return gitTest(t, pr.Path, "commit-tree", tr, "-p", a, "-p", b, "-m", "merge")
	}
	local := merge(tree, seed.head, j.Base)
	ref := "refs/heads/" + j.Branch
	gitTest(t, pr.Path, "update-ref", ref, local)
	// Both seed commits have the same empty tree. Put a real entry in
	// the other tree so the test never depends on commit timestamps.
	blob := gitTest(t, pr.Path, "hash-object", "-w", "--stdin")
	gitTest(t, pr.Path, "update-index", "--add", "--cacheinfo", "100644,"+blob+",other.txt")
	other := gitTest(t, pr.Path, "write-tree")
	if other == tree {
		t.Fatal("fixture did not change the tree")
	}
	for _, remote := range []string{merge(tree, j.Base, seed.head), merge(other, seed.head, j.Base)} {
		got, err := alignMerge(t.Context(), pr, f, j.Branch, local, p.PR{ID: "pr", Branch: j.Branch, Head: remote})
		if err != nil || got != local || gitTest(t, pr.Path, "rev-parse", ref) != local {
			t.Fatalf("changed merge must stay separate: %s %v", got, err)
		}
	}
}

func TestAutomaticDeliveryNoChanges(t *testing.T) {
	for _, mode := range []string{"current", "edited", "lost", "latePR"} {
		t.Run(mode, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			j := waitClaim(t, s)
			r := p.Result{Status: "no_changes", IssueTitle: j.Issue.Title, IssueBody: j.Issue.Body, Summary: "目标已经满足"}
			switch mode {
			case "edited":
				f.issues[0].Body = "revised"
			case "lost":
				s.hosts[pr.Name] = &lostClose{f}
			case "latePR":
				f.pr = p.PR{ID: "pr", Head: seed.head, Branch: j.Branch}
			}
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatal(err)
			}
			if mode == "edited" || mode == "latePR" {
				if f.closes != 0 || waitClaim(t, s).Issue.ID != j.Issue.ID {
					t.Fatal("stale conclusion must be reconsidered")
				}
				return
			}
			if mode == "lost" {
				if f.closes != 1 {
					t.Fatal(f.closes)
				}
				d := readDecisionOr(t, ctx, pr, j.Issue.ID)
				if d.Wait == nil || d.Wait.Kind != "close" {
					t.Fatalf("missing read-back wait %+v", d)
				}
				next := d.Wait.Next
				s.now = func() time.Time { return next }
				f.issues[0].Closed = true
				if _, err := s.Claim(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Hold != "closed" || d.Delivery != nil || d.Wait != nil {
				t.Fatalf("unsettled closure %+v", d)
			}
			it, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || it.Status != "closed" || it.Progress.NeedsAction || f.closes != 1 || f.merges != 0 || it.PR.Merged || it.Outcome != p.OutcomeClosed || !strings.Contains(it.Reply(), r.Summary) {
				t.Fatalf("%+v %v", it, err)
			}
		})
	}
}

type lostClose struct{ *fixture }

func (h *lostClose) Close(context.Context, string) error {
	h.closes++
	return errors.New("receipt lost")
}

// A second baseline advance after the competing merge must keep the
// newer local work while making an ordinary PR push a fast-forward.
func TestAutomaticDeliveryOlderEquivalentMerge(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	git := func(args ...string) string { return gitTest(t, pr.Path, args...) }
	tree := git("rev-parse", seed.head+"^{tree}")
	merge := func(msg string) string { return git("commit-tree", tree, "-p", seed.head, "-p", j.Base, "-m", msg) }
	older, remote := merge("local"), merge("remote")
	blob := git("hash-object", "-w", "--stdin")
	git("update-index", "--add", "--cacheinfo", "100644,"+blob+",later.txt")
	newerTree := git("write-tree")
	local := git("commit-tree", newerTree, "-p", older, "-m", "later work")
	ref := "refs/heads/" + j.Branch
	git("update-ref", ref, local)
	tip := p.PR{ID: "pr", Branch: j.Branch, Head: remote}
	got, err := alignMerge(t.Context(), pr, f, j.Branch, local, tip)
	if err != nil || git("show", "-s", "--format=%T %P", got) != newerTree+" "+local+" "+remote || git("rev-parse", ref) != got {
		t.Fatalf("lost later work or remote ancestry: %s %v", got, err)
	}
	again, err := alignMerge(t.Context(), pr, f, j.Branch, got, tip)
	if err != nil || again != got {
		t.Fatalf("already integrated: %s %v", again, err)
	}
}

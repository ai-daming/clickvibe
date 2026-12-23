package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Server-side development-progress lifecycle tests (#689): an ordinary
// claim hands the saved candidate to the Team without touching the formal
// task branch, head or approval facts; a formal receipt with nothing
// pending and a confirmed cancel clean the ref by compare-and-swap; a
// ref that cannot be read back fails the claim instead of being treated
// as no progress.

func writeProgress(t *testing.T, ctx context.Context, pr p.Project, issueID, candidate, base, digest string, sources ...string) string {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	tree := gitTest(t, pr.Path, "mktree")
	if len(sources) == 0 {
		sources = []string{candidate}
	}
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: base, Digest: digest, Sources: sources}
	commit := gitTest(t, pr.Path, "commit-tree", tree, "-p", candidate, "-m", p.ProgressCommitMessage(meta))
	gitTest(t, pr.Path, "update-ref", ref, commit)
	return commit
}

func progressRefVersion(t *testing.T, ctx context.Context, pr p.Project, issueID string) string {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := git(ctx, pr.Path, nil, "show-ref", "--hash", "--verify", ref)
	if err != nil {
		return ""
	}
	return out
}

func TestClaimAttachesProgress(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	candidate := seed.head
	i := f.issues[0]
	version := writeProgress(t, ctx, pr, i.ID, candidate, seed.base, digest(i), seed.head)

	// Prior facts the claim must preserve alongside the progress block.
	d := decision{Spec: "plan", SpecDigest: "sd", Handoff: &p.Handoff{Reason: "returned"}, Rounds: []p.Review{{Decision: "approve"}}}
	if err := d.save(ctx, pr, i.ID); err != nil {
		t.Fatal(err)
	}

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if j.Progress == nil {
		t.Fatal("claim did not carry the saved progress")
	}
	if j.Progress.Version != version || j.Progress.Candidate != candidate || j.Progress.Base != seed.base ||
		j.Progress.Digest != digest(i) || len(j.Progress.Sources) != 1 || j.Progress.Sources[0] != seed.head {
		t.Fatalf("progress block mismatch: %+v", j.Progress)
	}
	// The progress never becomes the formal start point: the task branch
	// head, the handoff and the recorded history keep their own semantics,
	// and no approval is inferred from a saved candidate.
	if j.Head == candidate {
		t.Fatal("progress candidate leaked into the formal head")
	}
	if j.Handoff == nil || j.Handoff.Reason != "returned" || len(j.Rounds) != 1 || j.SpecDigest != "sd" {
		t.Fatalf("claim dropped recorded history: %+v", j)
	}
}

func TestClaimWithoutProgress(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if j.Progress != nil {
		t.Fatalf("unexpected progress block: %+v", j.Progress)
	}
}

func TestClaimUnreadableProgressFails(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	i := f.issues[0]
	// A real code commit, not an empty-tree metadata commit, is never a
	// progress version: the claim must fail rather than hand out a job
	// that would silently restart the work.
	ref, err := p.ProgressRef(i.ID)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, pr.Path, "update-ref", ref, seed.head)
	j, err := s.Claim(ctx)
	if j.Claim != "" {
		t.Fatalf("claim handed out a job past an unreadable progress ref: %+v", j)
	}
	if err == nil || !strings.Contains(err.Error(), "claim progress") {
		t.Fatalf("claim error does not carry the progress phase: %v", err)
	}
	// The failed read never destroys the saved ref.
	if progressRefVersion(t, ctx, pr, i.ID) != seed.head {
		t.Fatal("failed progress read removed the ref")
	}
}

func TestClearProgressOnReceiptAndCancel(t *testing.T) {
	t.Parallel()
	t.Run("receipt", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		i := f.issues[0]
		writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i))
		j, r := ready(t, s)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		if f.closes != 1 {
			t.Fatalf("delivery did not complete: %+v", f)
		}
		if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
			t.Fatalf("formal receipt kept the progress ref at %s", v)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		i := f.issues[0]
		writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i))
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %+v %v", j, err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: i.ID, Action: "cancel", Text: "cancelled"}); err != nil {
			t.Fatal(err)
		}
		if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
			t.Fatalf("confirmed cancel kept the progress ref at %s", v)
		}
	})
}

func TestClearProgressRefPaths(t *testing.T) {
	t.Parallel()
	_, f, pr, _ := setup(t, false)
	ctx := t.Context()
	i := f.issues[0]
	// A missing ref is a no-op, never an error.
	if err := clearProgressRef(ctx, pr, i.ID); err != nil {
		t.Fatalf("missing ref cleanup: %v", err)
	}
	version := writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i))
	if err := clearProgressRef(ctx, pr, i.ID); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
		t.Fatalf("ref still present at %s", v)
	}
	// A delete whose report fails while the ref still holds the observed
	// value is a definite failure, not a silent success.
	version = writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i))
	ref, err := p.ProgressRef(i.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A stale lock file blocks the CAS delete while the ref keeps its
	// observed value: the cleanup must report a definite failure, and the
	// ref must survive untouched.
	lock := filepath.Join(pr.Path, ".git", filepath.FromSlash(ref)) + ".lock"
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := clearProgressRef(ctx, pr, i.ID); err == nil {
		t.Fatal("blocked delete reported success")
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != version {
		t.Fatalf("ref changed under a failed cleanup: %s", v)
	}
}

package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Server development-progress lifecycle tests (#689): obsolete progress is
// retired by exact confirmed version once it is contained in the formal
// head, archived-approval resume never skips new progress, and progress
// that has not been formally received is never deleted.

func progressChild(t *testing.T, repo, parent, msg string) string {
	t.Helper()
	return gitTest(t, repo, "commit-tree", parent+"^{tree}", "-p", parent, "-m", msg)
}

func setTaskHead(t *testing.T, pr p.Project, issueID, head string) {
	t.Helper()
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+branch(issueID), head)
}

func blockProgressDelete(t *testing.T, pr p.Project, issueID string) func() {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(pr.Path, ".git", filepath.FromSlash(ref)) + ".lock"
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("locked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(lock) }
}

func TestClaimArchivedApprovalWithNewProgress(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	_, r, _ := archivedApproval(t, s, "")
	i := f.issues[0]
	newer := progressChild(t, pr.Path, seed.head, "new work")
	version := writeProgress(t, ctx, pr, i.ID, newer, seed.base, digest(i), seed.head)

	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatalf("claim: %+v %v", next, err)
	}
	if next.Progress == nil || next.Progress.Candidate != newer || next.Progress.Version != version {
		t.Fatalf("claim did not carry the saved new progress: %+v", next.Progress)
	}
	if next.ResumeEvidence != "" {
		t.Fatal("archived approval resumed over newer saved progress")
	}
	if next.Head != seed.head {
		t.Fatalf("progress changed the formal head: %q", next.Head)
	}
	// The archived approval for the old head must not deliver over the new
	// saved work, and the failed attempt must not destroy that progress.
	if err := s.Finish(ctx, next.Claim, r); err == nil {
		t.Fatal("old archived approval delivered over newer progress")
	}
	if f.merges != 0 || f.records != 0 || f.pr.ID != "" {
		t.Fatalf("old approval published: %+v", f)
	}
	if progressRefVersion(t, ctx, pr, i.ID) != version {
		t.Fatal("rejected delivery removed the pending progress")
	}

	// A fresh review of the newer candidate still delivers normally.
	nr := p.Review{Decision: "approve", Message: "new candidate ok", Head: newer, Base: next.Base,
		Digest: next.Digest, Reviewer: "builtin", Guidance: "aa110001", Round: 2}
	if err := s.recordRound(ctx, next.Claim, nr); err != nil {
		t.Fatal(err)
	}
	setTaskHead(t, pr, i.ID, newer)
	if err := s.Finish(ctx, next.Claim, p.Result{Status: "ready", Summary: "done", Head: newer, Review: nr}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.records != 1 {
		t.Fatalf("fresh candidate did not deliver: %+v", f)
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
		t.Fatalf("accepted delivery kept progress %s", v)
	}
}

func TestSameClaimLaterUploadBlocksArchivedApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	_, r, _ := archivedApproval(t, s, "")
	i := f.issues[0]
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.ResumeEvidence == "" || next.Progress != nil {
		t.Fatalf("claim with archived approval: %+v %v", next, err)
	}
	newer := progressChild(t, pr.Path, seed.head, "new upload")
	version := writeProgress(t, ctx, pr, i.ID, newer, seed.base, digest(i), seed.head)
	err = s.Finish(ctx, next.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "development progress") {
		t.Fatalf("same-claim new upload still delivered on old credential: %v", err)
	}
	if f.merges != 0 || f.records != 0 || f.pr.ID != "" {
		t.Fatalf("old credential published over new upload: %+v", f)
	}
	if progressRefVersion(t, ctx, pr, i.ID) != version {
		t.Fatal("rejected delivery removed the new upload")
	}
}

func TestClaimRetiresProgressContainedInFormalHead(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"equal", "ancestor"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			i := f.issues[0]
			formal := seed.head
			if name == "ancestor" {
				formal = progressChild(t, pr.Path, seed.head, "later formal work")
			}
			setTaskHead(t, pr, i.ID, formal)
			writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i), seed.head)

			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %+v %v", j, err)
			}
			if j.Progress != nil {
				t.Fatalf("obsolete progress handed out as a start point: %+v", j.Progress)
			}
			if j.Head != formal {
				t.Fatalf("formal head changed: got %s want %s", j.Head, formal)
			}
			if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
				t.Fatalf("obsolete progress ref was not retired: %s", v)
			}
		})
	}
}

func TestClaimRetiresStaleProgressAndPreservesArchivedResume(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	_, r, _ := archivedApproval(t, s, "")
	i := f.issues[0]
	// Leftover progress already contained in the formal head (for example
	// a cleanup that failed after formal receipt): no pending work remains.
	setTaskHead(t, pr, i.ID, seed.head)
	writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i), seed.head)

	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatalf("claim: %+v %v", next, err)
	}
	if next.Progress != nil {
		t.Fatalf("obsolete progress was handed out: %+v", next.Progress)
	}
	if next.ResumeEvidence != r.Evidence {
		t.Fatalf("no-new-work archived recovery was lost: %+v", next)
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
		t.Fatalf("obsolete progress ref was not retired: %s", v)
	}
	if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 {
		t.Fatalf("preserved approved recovery failed: %v %+v", err, f)
	}
}

func TestClaimStaleProgressCleanupFailureRecovers(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	_, r, _ := archivedApproval(t, s, "")
	i := f.issues[0]
	setTaskHead(t, pr, i.ID, seed.head)
	version := writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i), seed.head)
	unblock := blockProgressDelete(t, pr, i.ID)

	// The obsolete ref cannot be retired yet: no claim may be handed out,
	// because a job without a progress block would upload with an empty
	// expected old value while the ref still holds this version.
	j, err := s.Claim(ctx)
	if err == nil || j.Claim != "" {
		t.Fatalf("claim past uncleaned obsolete progress: %+v %v", j, err)
	}
	if !strings.Contains(err.Error(), "claim progress") {
		t.Fatalf("claim error does not carry the progress phase: %v", err)
	}
	if progressRefVersion(t, ctx, pr, i.ID) != version {
		t.Fatal("failed claim changed the obsolete ref")
	}

	unblock()
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatalf("claim after cleanup unblocked: %+v %v", next, err)
	}
	if next.Progress != nil {
		t.Fatalf("stale progress handed out after retry: %+v", next.Progress)
	}
	if next.ResumeEvidence != r.Evidence {
		t.Fatalf("archived recovery not preserved after cleanup: %+v", next)
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
		t.Fatalf("stale progress ref survived retry: %s", v)
	}
	if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 {
		t.Fatalf("approved recovery after cleanup failed: %v %+v", err, f)
	}
}

func TestFormalAcceptanceRetiresContainedProgress(t *testing.T) {
	t.Parallel()
	t.Run("rework late comment", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, digest(j.Issue), seed.head)
		addFeedback(f, j.Issue.ID, "new requirement")
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Handoff == nil || d.Delivery != nil {
			t.Fatalf("late comment did not return the round: %+v %v", d, err)
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("late-comment round published: %+v", f)
		}
		if v := progressRefVersion(t, ctx, pr, j.Issue.ID); v != "" {
			t.Fatalf("formal acceptance kept contained progress at %s", v)
		}
		next, err := s.Claim(ctx)
		if err != nil || next.Claim == "" || next.Progress != nil {
			t.Fatalf("rework claim fell back to old progress: %+v %v", next, err)
		}
	})
	t.Run("queue park", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, digest(j.Issue), seed.head)
		f.base = seed.head // target advanced past the reviewed baseline
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Hold != "queue" || d.Lane == nil {
			t.Fatalf("candidate did not park in queue: %+v %v", d, err)
		}
		if f.merges != 0 {
			t.Fatalf("parked candidate merged: %+v", f)
		}
		if v := progressRefVersion(t, ctx, pr, j.Issue.ID); v != "" {
			t.Fatalf("queued receipt kept contained progress at %s", v)
		}
	})
}

func TestPartialDeliveryRetiresOnlyContainedProgress(t *testing.T) {
	t.Parallel()
	t.Run("contained progress retired", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		if err := s.Act(ctx, p.Action{Action: "partial", Text: "manual step pending", Issue: "opaque", Project: "demo"}); err != nil {
			t.Fatal(err)
		}
		j, r := ready(t, s)
		writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, digest(j.Issue), seed.head)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		if f.merges != 1 || f.closes != 0 {
			t.Fatalf("partial delivery shape: %+v", f)
		}
		if v := progressRefVersion(t, ctx, pr, j.Issue.ID); v != "" {
			t.Fatalf("contained progress survived partial delivery: %s", v)
		}
	})
	t.Run("uncontained progress kept", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		if err := s.Act(ctx, p.Action{Action: "partial", Text: "manual step pending", Issue: "opaque", Project: "demo"}); err != nil {
			t.Fatal(err)
		}
		j, r := ready(t, s)
		pending := progressChild(t, pr.Path, seed.head, "pending new work")
		version := writeProgress(t, ctx, pr, j.Issue.ID, pending, seed.base, digest(j.Issue), seed.head)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		if f.merges != 1 || f.closes != 0 {
			t.Fatalf("partial delivery shape: %+v", f)
		}
		if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != version {
			t.Fatalf("partial merge deleted progress not contained in formal head: %q want %q", got, version)
		}
	})
}

func TestUnreceivedDeliveryKeepsPendingProgress(t *testing.T) {
	t.Parallel()
	t.Run("failed run", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		ctx := t.Context()
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %+v %v", j, err)
		}
		version := writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, digest(j.Issue), seed.head)
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
		if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != version {
			t.Fatalf("failed result deleted pending progress: %q want %q", got, version)
		}
	})
	t.Run("refused ready result", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		version := writeProgress(t, ctx, pr, j.Issue.ID, seed.head, seed.base, digest(j.Issue), seed.head)
		r.Review.Decision = "changes"
		if err := s.Finish(ctx, j.Claim, r); err == nil {
			t.Fatal("rejected ready result accepted")
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("rejected ready result published: %+v", f)
		}
		if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != version {
			t.Fatalf("refused delivery deleted pending progress: %q want %q", got, version)
		}
	})
}

type closeAtMergeHost struct{ *fixture }

func (h *closeAtMergeHost) Merge(ctx context.Context, x p.PR) error {
	if err := h.fixture.Merge(ctx, x); err != nil {
		return err
	}
	for i := range h.fixture.issues {
		h.fixture.issues[i].Closed = true
	}
	return nil
}

func TestAlreadyClosedMergeStillClearsProgress(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	pending := progressChild(t, pr.Path, seed.head, "unreceived branch")
	writeProgress(t, ctx, pr, j.Issue.ID, pending, seed.base, digest(j.Issue), seed.head)
	s.hosts[pr.Name] = &closeAtMergeHost{fixture: f}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("already-closed delivery shape: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Hold != "closed" {
		t.Fatalf("delivery did not settle closed: %+v %v", d, err)
	}
	if v := progressRefVersion(t, ctx, pr, j.Issue.ID); v != "" {
		t.Fatalf("closed delivery kept progress at %s", v)
	}
}

func TestCloseReceiptPendingKeepsProgressUntilConfirmed(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	s.hosts[pr.Name] = &closeThenLostRead{fixture: f}
	j, r := ready(t, s)
	pending := progressChild(t, pr.Path, seed.head, "unreceived branch")
	version := writeProgress(t, ctx, pr, j.Issue.ID, pending, seed.base, digest(j.Issue), seed.head)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("merge/close issue shape: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Wait == nil || d.Hold != "needs_input" {
		t.Fatalf("lost close receipt did not arm the wait: %+v %v", d, err)
	}
	if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != version {
		t.Fatalf("unconfirmed close removed pending progress: %q want %q", got, version)
	}
	advanceClock(t, s, waitBackoff(1, "close")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatalf("due close reconciliation: %+v %v", job, err)
	}
	if f.closes != 1 {
		t.Fatalf("close was issued twice: %+v", f)
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("confirmed close did not settle delivery: %+v %v", d, err)
	}
	if v := progressRefVersion(t, ctx, pr, j.Issue.ID); v != "" {
		t.Fatalf("confirmed close kept progress at %s", v)
	}
}

func TestCancelCleanupFailureKeepsTransitionAndRecovers(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	i := p.Issue{ID: "opaque"}
	version := writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i), seed.head)
	unblock := blockProgressDelete(t, pr, i.ID)
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: i.ID, Action: "cancel", Text: "cancelled"}); err != nil {
		t.Fatalf("cancel failed because of best-effort cleanup: %v", err)
	}
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil || d.Hold != "cancelled" {
		t.Fatalf("cancel not persisted: %+v %v", d, err)
	}
	if got := progressRefVersion(t, ctx, pr, i.ID); got != version {
		t.Fatalf("blocked cancel cleanup changed the ref: %q want %q", got, version)
	}
	unblock()
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: i.ID, Action: "cancel", Text: "cancelled"}); err != nil {
		t.Fatalf("retried cancel cleanup: %v", err)
	}
	if v := progressRefVersion(t, ctx, pr, i.ID); v != "" {
		t.Fatalf("confirmed cancel retry kept progress at %s", v)
	}
}

func TestClearProgressRefReadFailureIsError(t *testing.T) {
	t.Parallel()
	_, _, pr, _ := setup(t, false)
	bad := pr
	bad.Path = t.TempDir() // not a Git repository: the read itself fails
	if err := clearProgressRef(t.Context(), bad, "opaque"); err == nil ||
		!strings.Contains(err.Error(), "progress cleanup") {
		t.Fatalf("read failure was treated as an absent ref: %v", err)
	}
}

// fakeGit writes a PATH shim around the real git for one failure scenario.
// The test using it must not run in parallel because PATH is process-wide.
func fakeGit(t *testing.T, body string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := "#!/bin/sh\n" + body + "\nexec \"$LC_REAL_GIT\" \"$@\"\n"
	path := filepath.Join(dir, "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LC_REAL_GIT", realGit)
	t.Setenv("LC_COUNT", count)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestClearProgressRefReadBackFailureIsError(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	ctx := t.Context()
	version := writeProgress(t, ctx, pr, "opaque", seed.head, seed.base, digest(p.Issue{ID: "opaque"}), seed.head)
	fakeGit(t, `
case "$*" in
  *" for-each-ref "*)
    n=0
    [ -f "$LC_COUNT" ] && n=$(cat "$LC_COUNT")
    n=$((n+1))
    echo "$n" > "$LC_COUNT"
    if [ "$n" -gt 1 ]; then
      echo "simulated read-back failure" >&2
      exit 128
    fi
    ;;
  *" update-ref "*)
    echo "simulated delete failure" >&2
    exit 1
    ;;
esac
`)
	err := clearProgressRef(ctx, pr, "opaque")
	if err == nil || !strings.Contains(err.Error(), "read back") {
		t.Fatalf("read-back failure was treated as a landed delete: %v", err)
	}
	if progressRefVersion(t, ctx, pr, "opaque") != version {
		t.Fatal("simulated failure changed the ref")
	}
}

func TestClearProgressRefLostDeleteReportReconciles(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	ctx := t.Context()
	version := writeProgress(t, ctx, pr, "opaque", seed.head, seed.base, digest(p.Issue{ID: "opaque"}), seed.head)
	fakeGit(t, `
case "$*" in
  *" update-ref "*)
    "$LC_REAL_GIT" "$@"
    echo "simulated lost delete report" >&2
    exit 1
    ;;
esac
`)
	if err := clearProgressRef(ctx, pr, "opaque"); err != nil {
		t.Fatalf("lost delete report not reconciled by read-back: %v", err)
	}
	if got := progressRefVersion(t, ctx, pr, "opaque"); got != "" {
		t.Fatalf("deleted ref still present at %s (version was %s)", got, version)
	}
}

func TestDeleteProgressRefVersionNeverRemovesNewerVersion(t *testing.T) {
	_, _, pr, _ := setup(t, false)
	ctx := t.Context()
	i := p.Issue{ID: "opaque"}
	old := writeProgress(t, ctx, pr, i.ID, seed.head, seed.base, digest(i), seed.head)
	newer := progressChild(t, pr.Path, seed.head, "newer confirmed progress")
	version := writeProgress(t, ctx, pr, i.ID, newer, seed.base, digest(i), seed.head)
	if version == old {
		t.Fatal("fixture versions must differ")
	}
	ref, err := p.ProgressRef(i.ID)
	if err != nil {
		t.Fatal(err)
	}
	fakeGit(t, `
case "$*" in
  *" update-ref "*)
    echo "simulated old-value mismatch" >&2
    exit 1
    ;;
esac
`)
	superseded, err := deleteProgressRefVersion(ctx, pr, ref, old)
	if err != nil || !superseded {
		t.Fatalf("newer confirmed version was not reported superseded: %v %v", superseded, err)
	}
	if got := progressRefVersion(t, ctx, pr, i.ID); got != version {
		t.Fatalf("stale version cleanup changed newer ref: %q want %q", got, version)
	}
}

package team

// The merge queue's mechanical re-verification: integrate the candidate on
// the current tip, prove the synthesis carries exactly the reviewed patch,
// run every configured check on the synthesized commit and import the
// result — without any model and without touching any ref. The branch is
// moved only by the Server, with a compare-and-swap after it verified the
// evidence, so an interrupted or stale job can never strand a candidate.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func gitOut2(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func newCandidateBranch(t *testing.T, repo, branch string) {
	t.Helper()
	gitOut2(t, repo, "checkout", "-q", "-b", branch)
	gitOut2(t, repo, "checkout", "-q", "main")
}

func commitFile(t *testing.T, repo, branch, name, content, msg string) string {
	t.Helper()
	gitOut2(t, repo, "checkout", "-q", branch)
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut2(t, repo, "add", name)
	gitOut2(t, repo, "commit", "-qm", msg)
	return gitOut2(t, repo, "rev-parse", "refs/heads/"+branch)
}

// queueJob builds the dispatch for a candidate sitting on candBase while
// the target tip has moved on: the reviewed baseline and the candidate
// baseline are the candidate's own history, the dispatch baseline is the
// current tip the synthesis integrates onto.
func queueJob(t *testing.T, repo, branch, head, candBase, tip string) protocol.Job {
	t.Helper()
	j := baseJob(repo)
	j.Branch = branch
	j.Head = head
	j.Base = tip
	j.Queue = &protocol.QueueVerify{
		Base:          tip,
		CandidateBase: candBase,
		Review: protocol.Review{
			Decision: "approve", Message: "ok", Head: head, Base: candBase, Digest: "digest-1",
		},
	}
	return j
}

func TestQueueVerifySynthesizesChecksAndImportsWithoutMovingRefs(t *testing.T) {
	repo := initRepo(t)
	// initRepo isolates the environment at a fresh GOCACHE: that would
	// send this verification down the inherited, unmanaged path. This
	// serial case must exercise the managed cache, so the ambient
	// GOCACHE is cleared and the context-carried cache below is used.
	t.Setenv("GOCACHE", "")
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	branch := "clickvibe/t1"
	j := queueJob(t, repo, branch, cand, candBase, main)
	j.Project.Checks = [][]string{{"sh", "-c", "test -f cand.txt && test -f par.txt"}}
	// The managed build cache reaches the queue verification through the
	// same run context as a team round, and its shared lease is released
	// once the verification ends, so the runner's trim can proceed.
	cache := filepath.Join(t.TempDir(), "go-cache")
	l := gocache.Layout{Path: cache, Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	res, err := QueueVerify(gocache.WithCache(t.Context(), cache), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "ready" || res.Head == "" || res.Head == cand {
		t.Fatalf("the synthesized candidate must be a new commit: %+v", res)
	}
	// After the verification ends the cache lease must be released: an
	// exclusive acquirer (the runner's trim) can take the lock again.
	probe, err := os.OpenFile(filepath.Join(cache, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the queue verification must release its cache lease when it ends: %v", err)
	}
	syscall.Flock(int(probe.Fd()), syscall.LOCK_UN)
	if parents := gitOut2(t, repo, "log", "--format=%P", "-1", res.Head); parents != main+" "+cand {
		t.Fatalf("the synthesis merges the current tip with the candidate: %q", parents)
	}
	// The Runner imports the objects only: the branch keeps the exact
	// reviewed candidate until the Server publishes with its own CAS.
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/"+branch); tip != cand {
		t.Fatalf("the Runner must not move the branch: %s", tip)
	}
	if state := gitOut2(t, repo, "cat-file", "-t", res.Head); state != "commit" {
		t.Fatalf("the synthesized commit must be imported into the repository: %s", state)
	}
	// The result echoes the recorded review untouched: the original review
	// keeps pointing at the original candidate on its reviewed baseline,
	// never at the synthesis or the moved target.
	if res.Review.Head != cand || res.Review.Base != candBase || res.Review.Digest != "digest-1" || res.Review.Message != "ok" {
		t.Fatalf("the result must not rewrite the recorded review: %+v", res.Review)
	}
	if !strings.Contains(res.Evidence, "check 0") || !strings.Contains(res.Evidence, "passed") {
		t.Fatalf("the evidence must carry the check outcomes: %q", res.Evidence)
	}
}

func TestQueueVerifyConflictReportsFilesWithoutImporting(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "base.txt", "candidate edit\n", "candidate edit")
	main := commitFile(t, repo, "main", "base.txt", "parallel edit\n", "parallel edit")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "base.txt") {
		t.Fatalf("a conflict must name the conflicted path: %v", err)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("a conflicted verification must not move the branch: %s", tip)
	}
}

func TestQueueVerifyFailedCheckKeepsRepository(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	j.Project.Checks = [][]string{{"sh", "-c", "exit 3"}}
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("a failed check fails the verification: %v", err)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("nothing publishes past a failed check: %s", tip)
	}
}

// A merge git can auto-resolve is still a synthesis beyond the reviewed
// patch when the content diverges: the baseline edited other lines of the
// same file, so the synthesized blob differs from the reviewed one. The
// job must refuse it conservatively — renames, deletions and directory
// conflicts fail the same way.
func TestQueueVerifyRefusesContentBeyondReviewedPatch(t *testing.T) {
	repo := initRepo(t)
	seed := commitFile(t, repo, "main", "shared.txt", "one\ntwo\nthree\nfour\nfive\n", "seed")
	gitOut2(t, repo, "checkout", "-q", "-b", "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "shared.txt", "one\ntwo\nTHREE\nfour\nfive\n", "candidate edit")
	main := commitFile(t, repo, "main", "shared.txt", "ONE\ntwo\nthree\nfour\nfive\n", "parallel edit")
	if seed == cand || seed == main {
		t.Fatal("fixture commits must differ")
	}
	j := queueJob(t, repo, "clickvibe/t1", cand, seed, main)
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "reviewed patch") {
		t.Fatalf("a diverging synthesis must be refused: %v", err)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("a refused verification must not move the branch: %s", tip)
	}
}

// A check that tampers with the working tree must not let the synthesis
// pass: the same clean-tree assertion as a team round guards the result.
func TestQueueVerifyRefusesWorktreeTouchedByChecks(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	j.Project.Checks = [][]string{{"sh", "-c", "echo tampered >> cand.txt"}}
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("a check that dirties the tree must fail the verification: %v", err)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("a refused verification must not move the branch: %s", tip)
	}
}

func TestQueueVerifyRefusesStaleDispatch(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	t.Run("dispatch baseline superseded", func(t *testing.T) {
		j2 := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
		j2.Queue.Base = cand
		if _, err := QueueVerify(t.Context(), j2, protocol.Models{}, t.TempDir(), &memSink{repo: repo}); err == nil ||
			!strings.Contains(err.Error(), "stale dispatch baseline") {
			t.Fatalf("a result never runs on a baseline it was not dispatched for: %v", err)
		}
	})
	t.Run("carried candidate baseline missing", func(t *testing.T) {
		j3 := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
		j3.Queue.CandidateBase = ""
		if _, err := QueueVerify(t.Context(), j3, protocol.Models{}, t.TempDir(), &memSink{repo: repo}); err == nil ||
			!strings.Contains(err.Error(), "candidate baseline") {
			t.Fatalf("the patch identity needs the exact candidate baseline: %v", err)
		}
	})
	t.Run("forged review binding", func(t *testing.T) {
		j4 := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
		j4.Queue.Review.Base = cand
		if _, err := QueueVerify(t.Context(), j4, protocol.Models{}, t.TempDir(), &memSink{repo: repo}); err == nil {
			t.Fatalf("a forged review binding is refused: %v", err)
		}
		if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
			t.Fatalf("a refused verification must not move the branch: %s", tip)
		}
	})
	t.Run("external branch move is irrelevant", func(t *testing.T) {
		commitFile(t, repo, "clickvibe/t1", "cand.txt", "external edit\n", "external edit")
		gitOut2(t, repo, "update-ref", "refs/heads/clickvibe/t1", cand)
		// The Runner owns no refs: an externally moved branch neither blocks
		// its work nor gets fixed up by it — the Server's CAS decides.
		res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
		if err != nil {
			t.Fatal(err)
		}
		if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
			t.Fatalf("the Runner must leave the branch alone: %s", tip)
		}
		if res.Head == "" {
			t.Fatal("the synthesis must still be reported")
		}
	})
}

func TestQueueVerifyWithoutChecksStillPublishes(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	j.Project.Checks = nil
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Evidence, "none configured") {
		t.Fatalf("the evidence states the check situation: %q", res.Evidence)
	}
}

// The Runner entry routes by the directive alone: a job carrying QueueVerify
// runs the mechanical pass without any model wake, and every other job goes
// through the team run.
func TestQueueDispatchEntryRoutesMechanicalJobs(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	// The model CLIs do not exist: a wake would fail the job loudly.
	models := protocol.Models{Lead: []string{"/nonexistent/lead-cli"}, Worker: []string{"/nonexistent/worker-cli"}, Reviewer: []string{"/nonexistent/reviewer-cli"}}
	res, err := Dispatch(t.Context(), j, models, t.TempDir(), &memSink{repo: repo})
	if err != nil || res.Status != "ready" || res.Head == cand {
		t.Fatalf("the queue directive must run the mechanical pass: %+v %v", res, err)
	}
	// A normal job takes the model path, which cannot run here.
	j.Queue = nil
	if _, err := Dispatch(t.Context(), j, models, t.TempDir(), &memSink{repo: repo}); err == nil {
		t.Fatal("a team round must run its models, which do not exist here")
	}
}

// A composite re-synthesis — the carried candidate is itself an earlier
// accepted synthesis of the recorded review — is a legal re-verification:
// the Runner proves the carried candidate still carries the reviewed patch
// unchanged, then integrates it onto the newer dispatch baseline and proves
// the new synthesis carries exactly that carried patch again.
func TestQueueVerifyCompositeResynthesisProvesCarriedFaithfulness(t *testing.T) {
	repo := initRepo(t)
	reviewBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	b1 := commitFile(t, repo, "main", "par.txt", "parallel\n", "first drift")
	// The carried candidate S1 is the accepted first synthesis: the reviewed
	// candidate merged onto the first drift, imported as objects only.
	clone := t.TempDir()
	gitOut2(t, clone, "clone", "--shared", "--no-checkout", repo, ".")
	gitOut2(t, clone, "checkout", "--detach", b1)
	gitOut2(t, clone, "merge", "--no-ff", "--no-edit", cand)
	s1 := gitOut2(t, clone, "rev-parse", "HEAD")
	gitOut2(t, repo, "fetch", clone, "HEAD")
	b2 := commitFile(t, repo, "main", "more.txt", "more\n", "second drift")

	j := baseJob(repo)
	j.Branch = "clickvibe/t1"
	j.Head = s1
	j.Base = b2
	j.Queue = &protocol.QueueVerify{
		Base: b2, CandidateBase: b1,
		Review: protocol.Review{Decision: "approve", Message: "ok", Head: cand, Base: reviewBase, Digest: "digest-1"},
	}
	j.Project.Checks = [][]string{{"sh", "-c", "test -f cand.txt && test -f par.txt && test -f more.txt"}}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err != nil {
		t.Fatalf("a faithful carried synthesis must re-verify: %v", err)
	}
	if parents := gitOut2(t, repo, "log", "--format=%P", "-1", res.Head); parents != b2+" "+s1 {
		t.Fatalf("the composite synthesis merges the current tip with the carried candidate: %q", parents)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("the Runner must not move the branch: %s", tip)
	}
	if res.Review.Head != cand || res.Review.Base != reviewBase {
		t.Fatalf("the recorded review is echoed untouched: %+v", res.Review)
	}
}

// A carried candidate that no longer carries the reviewed patch — whatever
// moved it — is refused before any check runs: the composite proof proves
// faithfulness first, and a diverging carried state imports nothing.
func TestQueueVerifyRefusesUnfaithfulCarriedCandidate(t *testing.T) {
	repo := initRepo(t)
	reviewBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	b1 := commitFile(t, repo, "main", "par.txt", "parallel\n", "first drift")
	clone := t.TempDir()
	gitOut2(t, clone, "clone", "--shared", "--no-checkout", repo, ".")
	gitOut2(t, clone, "checkout", "--detach", b1)
	gitOut2(t, clone, "merge", "--no-ff", "--no-edit", cand)
	// The carried state gains a file nobody reviewed after the merge.
	if err := os.WriteFile(filepath.Join(clone, "smuggled.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut2(t, clone, "add", "smuggled.txt")
	gitOut2(t, clone, "commit", "-qm", "carried plus extra")
	s1 := gitOut2(t, clone, "rev-parse", "HEAD")
	gitOut2(t, repo, "fetch", clone, "HEAD")
	b2 := commitFile(t, repo, "main", "more.txt", "more\n", "second drift")

	j := baseJob(repo)
	j.Branch = "clickvibe/t1"
	j.Head = s1
	j.Base = b2
	j.Queue = &protocol.QueueVerify{
		Base: b2, CandidateBase: b1,
		Review: protocol.Review{Decision: "approve", Message: "ok", Head: cand, Base: reviewBase, Digest: "digest-1"},
	}
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err == nil || !strings.Contains(err.Error(), "reviewed patch") {
		t.Fatalf("an unfaithful carried candidate must be refused: %v", err)
	}
	if tip := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/t1"); tip != cand {
		t.Fatalf("a refused verification must not move the branch: %s", tip)
	}
}

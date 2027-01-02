package team

// The merge queue's mechanical re-verification: integrate the candidate on
// the current tip, prove the synthesis carries exactly the reviewed patch,
// run every configured check on the synthesized commit and import the
// result — without any model and without touching any ref. The branch is
// moved only by the Server, with a compare-and-swap after it verified the
// evidence, so an interrupted or stale job can never strand a candidate.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func gitOut2(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	// Git launchers may emit warnings even on success. Only stdout holds
	// the commit IDs and other values the fixtures use as inputs.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s%s", args, err, out, stderr.String())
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
	if err := tryLockTestFileExclusive(probe); err != nil {
		t.Fatalf("the queue verification must release its cache lease when it ends: %v", err)
	}
	_ = unlockStateFile(probe)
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

// queueCheckSummaries collects the archived check-evidence summaries a
// queue verification logged.
func queueCheckSummaries(t *testing.T, sink *memSink) []protocol.JournalSummary {
	t.Helper()
	var out []protocol.JournalSummary
	summaries, _ := journalKinds(sink)
	for _, e := range summaries {
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil || js.Kind != EvidenceCheck {
			continue
		}
		out = append(out, js)
	}
	return out
}

func queueCheckBody(t *testing.T, adir string, js protocol.JournalSummary, rel string) []byte {
	t.Helper()
	for _, en := range js.Files {
		if en.Rel != rel {
			continue
		}
		got, _ := readPublishedOriginal(t, adir, en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read %d bytes, recorded %d", rel, len(got), en.Size)
		}
		return got
	}
	t.Fatalf("evidence body %q missing from %+v", rel, js.Files)
	return nil
}

// Queue verification archives its project checks like a formal round: the
// real entry attaches the same production claim journal a team run
// attaches, so every check's record — full stdout, stderr, exit status,
// duration, the real queue baseline and the system initiator — hands off
// into the issue's original store exactly once.
func TestQueueVerifyArchivesCheckEvidence(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	adir := t.TempDir()
	j.Project.Checks = [][]string{
		{"sh", "-c", `i=0
while [ $i -lt 200 ]; do printf 'filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i"; i=$((i+1)); done
printf 'QUEUE-MIDDLE-MARKER\n'
while [ $i -lt 400 ]; do printf 'filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i"; i=$((i+1)); done
printf 'QUEUE-ERR\n' >&2`},
		{"sh", "-c", "test -f cand.txt && test -f par.txt"},
	}
	sink := &memSink{repo: repo, artifactRoot: adir}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), sink)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "ready" {
		t.Fatalf("status: %+v", res)
	}
	checks := eventsOfKind(t, sink, "check")
	if len(checks) != 2 {
		t.Fatalf("expected a check event for each command, got %+v", checks)
	}
	for _, check := range checks {
		if !strings.Contains(check.Text, " at "+res.Head+" in ") || !strings.Contains(check.Text, "target baseline "+main) {
			t.Fatalf("queue check must name the synthesized candidate and its target baseline: %s", check.Text)
		}
	}
	reports := queueCheckSummaries(t, sink)
	if len(reports) != 2 {
		t.Fatalf("two archived check records expected, got %d (%v)", len(reports), sink.kinds())
	}
	_, originals := journalKinds(sink)
	if originals == 0 {
		t.Fatalf("the check bodies must reach the original store (%v)", sink.kinds())
	}
	wantSession := protocol.RunSession(j.Claim)
	for i, js := range reports {
		if js.Member != "@checks" || js.Role != "system" || js.Delegation != 0 ||
			js.Session != wantSession || js.Instance == "" {
			t.Fatalf("check %d must attribute the system initiator under the claim's session: %+v", i, js)
		}
		if js.Outcome != CheckPassed || js.Launch != i+1 {
			t.Fatalf("check %d summary wrong: %+v", i, js)
		}
		var rep checkReport
		body := queueCheckBody(t, adir, js, "bodies/report.json")
		if err := json.Unmarshal(body, &rep); err != nil {
			t.Fatalf("report json: %v (%s)", err, body)
		}
		if rep.Phase != "queue-verify" || rep.Baseline != main || rep.CheckIndex != i ||
			rep.Status != "complete" || rep.ExitCode == nil || *rep.ExitCode != 0 ||
			rep.Member != "@checks" || rep.Role != "system" {
			t.Fatalf("check %d report wrong: %+v", i, rep)
		}
		if i == 0 && (rep.StdoutBytes <= 0 || rep.StderrBytes <= 0) {
			t.Fatalf("check 0 must record both stream sizes: %+v", rep)
		}
	}
	// The over-long stdout is archived whole: its middle can be checked.
	if got := string(queueCheckBody(t, adir, reports[0], "bodies/stdout.raw")); !strings.Contains(got, "QUEUE-MIDDLE-MARKER") {
		t.Fatalf("the over-long stdout's middle must be verifiable in the archive")
	}
	if got := string(queueCheckBody(t, adir, reports[0], "bodies/stderr.raw")); got != "QUEUE-ERR\n" {
		t.Fatalf("a successful command's stderr must be archived: %q", got)
	}
}

// A failed check still archives its record with the observed exit status
// and fails the verification with the unchanged wording; and a stale spool
// a previous crash of this claim left behind recovers at journal
// initialization — its fragments hand off once, marked interrupted, and
// nothing is re-run or double-archived.
func TestQueueVerifyFailedCheckArchivesAndRecoversStaleSpool(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/t1")
	cand := commitFile(t, repo, "clickvibe/t1", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/t1", cand, candBase, main)
	adir := t.TempDir()
	dir := t.TempDir()
	j.Project.Checks = [][]string{{"sh", "-c", "echo still-running; exit 3"}}

	// A stale spool from a previous crash of this claim: open marker, an
	// attributable identity and one captured fragment.
	stale := filepath.Join(dir, protocol.JournalRoot,
		"staleinst-evd-check-@checks-d0-s1")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, protocol.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleMeta := protocol.JournalSummary{
		Version: 1, Kind: EvidenceCheck, Session: protocol.RunSession(j.Claim),
		Member: "@checks", Role: "system", Launch: 1, Instance: "staleinst",
	}
	if err := os.WriteFile(filepath.Join(stale, protocol.JournalMetaName), mustJSON(t, staleMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stale, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "bodies", "stdout.raw"), []byte("STALE-BYTES\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sink := &memSink{repo: repo, artifactRoot: adir}
	_, err := QueueVerify(t.Context(), j, protocol.Models{}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("a failed check fails the verification with its wording: %v", err)
	}

	// The stale spool recovered exactly once and is gone; the failed check
	// of this run archived its own record.
	entries, rerr := os.ReadDir(filepath.Join(dir, protocol.JournalRoot))
	if rerr != nil && !os.IsNotExist(rerr) {
		t.Fatal(rerr)
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Fatalf("no spool may stay behind after recovery: %s", e.Name())
		}
	}
	reports := queueCheckSummaries(t, sink)
	var interrupted, failed *protocol.JournalSummary
	for i := range reports {
		js := reports[i]
		switch js.Outcome {
		case LaunchInterrupted:
			if interrupted != nil {
				t.Fatalf("the stale spool must recover exactly once: %+v", js)
			}
			interrupted = &reports[i]
		case CheckFailed:
			if failed != nil {
				t.Fatalf("one failed-check record expected: %+v", js)
			}
			failed = &reports[i]
		default:
			t.Fatalf("unexpected outcome: %+v", js)
		}
	}
	if interrupted == nil || failed == nil {
		t.Fatalf("an interrupted recovery and a failed record are both expected: %v", sink.kinds())
	}
	if got := string(queueCheckBody(t, adir, *interrupted, "bodies/stdout.raw")); got != "STALE-BYTES\n" {
		t.Fatalf("the stale fragments must be archived byte-exact: %q", got)
	}
	for _, g := range interrupted.Gaps {
		if strings.Contains(g, "interrupted before its record completed") {
			// This run's own failed check: the unchanged gate wording, the
			// observed exit status and its own sequence, distinct from the
			// recovered stale record.
			var rep checkReport
			if err := json.Unmarshal(queueCheckBody(t, adir, *failed, "bodies/report.json"), &rep); err != nil {
				t.Fatalf("report json: %v", err)
			}
			if rep.Phase != "queue-verify" || rep.Outcome != CheckFailed || rep.ExitCode == nil || *rep.ExitCode != 3 {
				t.Fatalf("failed check report wrong: %+v", rep)
			}
			if failed.Launch != 1 {
				t.Fatalf("this run's record starts its own sequence: %+v", failed)
			}
			return
		}
	}
	t.Fatalf("the interrupted record must name its gap: %+v", interrupted.Gaps)
}

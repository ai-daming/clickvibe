package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The ProgressSaver seam supplies the fetched snapshot. All revisions are
// real Git objects. These tests never create the original Team's worktrees.
func reclaimInput(t *testing.T, repo string, job p.Job, meta p.ProgressCommitMeta, summaries ...p.WorkerProgressSummary) (p.Job, *progressSink) {
	t.Helper()
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		t.Fatal(err)
	}
	tree := privateGitTestRun(t, repo, "mktree")
	args := []string{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit-tree", tree}
	for _, parent := range meta.Parents() {
		args = append(args, "-p", parent)
	}
	version := privateGitTestRun(t, repo, append(args, "-m", p.ProgressCommitMessage(meta))...)
	job.ProgressFormat = p.ProgressFormatV2
	job.Progress = &p.JobProgress{
		Ref: progressRefFor(t, job.Issue.ID), Version: version, Start: meta.Start,
		Candidate: meta.Candidate, Base: meta.Base, Target: meta.Target, Digest: meta.Digest,
	}
	job.WorkerProgress = summaries
	return job, &progressSink{memSink: &memSink{repo: repo, issue: &job.Issue}, loadMeta: meta, loadVersion: version}
}

func reclaimJob(repo, base string) p.Job {
	job := baseJob(repo)
	job.Base, job.Branch, job.Claim = base, "clickvibe/reclaim-flow", "reclaim-current"
	job.Digest = p.Digest(job.Issue)
	return job
}

func reclaimWorker(member, base, head string, handedBack bool) p.ProgressWorker {
	return p.ProgressWorker{
		Session: p.RunSession("reclaim-original"), Member: member, Delegation: 1,
		Start: base, Head: head, HandedBack: handedBack,
	}
}

func reclaimQuery(member string) string {
	return fmt.Sprintf(`{"name":"cv_team","arguments":{"member":%q}}`, member)
}

func reclaimAssertVisible(t *testing.T, sink *memSink, want ...string) {
	t.Helper()
	var replies []string
	for _, e := range eventsOfKind(t, sink, "tool_result") {
		if e.Agent == "lead" && e.To == "cv_team" {
			replies = append(replies, e.Text)
			matches := true
			for _, fragment := range want {
				matches = matches && strings.Contains(e.Text, fragment)
			}
			if matches {
				return
			}
		}
	}
	var failures []string
	for _, e := range eventsOfKind(t, sink, "tool_error") {
		if e.Agent == "lead" && e.To == "cv_team" {
			failures = append(failures, e.Text)
		}
	}
	t.Errorf("cv_team did not expose %q together: replies %q, errors %q", want, replies, failures)
}

func reclaimAssertEvent(t *testing.T, sink *memSink, kind, to string, source p.WorkerSource) p.Event {
	t.Helper()
	for _, e := range eventsOfKind(t, sink, kind) {
		if e.To == to && e.WorkerSource != nil && *e.WorkerSource == source {
			return e
		}
	}
	t.Errorf("no %s event for %s linked to %+v: %+v", kind, to, source, eventsOfKind(t, sink, kind))
	return p.Event{}
}

func reclaimAssertTree(t *testing.T, repo, head string, present map[string]string, absent ...string) {
	t.Helper()
	for path, want := range present {
		if got := privateGitTestRun(t, repo, "ls-tree", "--name-only", head, "--", path); got != path {
			t.Errorf("%s lacks %s", head, path)
		} else if got := privateGitTestRun(t, repo, "show", head+":"+path); got != want {
			t.Errorf("%s:%s = %q, want %q", head, path, got, want)
		}
	}
	if len(absent) > 0 {
		if got := privateGitTestRun(t, repo, append([]string{"ls-tree", "--name-only", head, "--"}, absent...)...); got != "" {
			t.Errorf("%s incorporates pending or withdrawn paths: %s", head, got)
		}
	}
}

func reclaimLead(t *testing.T, bin string, turns []string) []string {
	t.Helper()
	pre := fmt.Sprintf(`[ "$n" -le %d ] || { echo 'reclaim scenario exhausted' >&2; exit 41; }
git rev-parse HEAD > %q/lead-head-"$n" || exit 42`, len(turns), bin)
	return fakeModelIn(t, bin, "lead", pre, turns)
}

func reclaimHead(t *testing.T, bin string, turn int) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(bin, fmt.Sprintf("lead-head-%d", turn)))
	if err != nil {
		t.Errorf("Lead did not reach turn %d: %v", turn, err)
		return ""
	}
	return strings.TrimSpace(string(body))
}

const (
	reclaimNoChanges = `{"name":"cv_no_changes","arguments":{"summary":"no pending changes"}}`
	reclaimReview    = `{"name":"cv_review","arguments":{}}`
	reclaimApprove   = `{"name":"cv_approve","arguments":{"summary":"checked the present candidate"}}`
	reclaimAssignB   = `{"name":"cv_assign","arguments":{"assignments":[{"id":"b","task":"finish the recovered regression"}]}}`
)

func TestReclaimFlowIntegrateAndResume(t *testing.T) {
	parallelUnlessStandin(t)
	for _, mode := range []string{"default", "selected"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			job := reclaimJob(repo, base)
			start := commitFiles(t, repo, base, "saved candidate", map[string]string{"prior.txt": "already integrated\n"})
			a := reclaimWorker("a", start, commitFiles(t, repo, start, "A delivery", map[string]string{"a.txt": "confirmed implementation\n"}), true)
			redTest := "test -f fixed.txt && grep -qx fixed fixed.txt"
			b := reclaimWorker("b", start, commitFiles(t, repo, start, "B regression", map[string]string{"regression.sh": redTest + "\n"}), false)
			c := reclaimWorker("c", start, commitFiles(t, repo, start, "C draft", map[string]string{"c.txt": "superseded\n"}), false)
			job.Project.Checks = [][]string{{"sh", "-c", "test ! -e regression.sh || sh regression.sh"}}
			job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
				Start: start, Candidate: start, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{a, b, c},
			}, p.WorkerProgressSummary{Source: a.Source(), Task: "Implement the first feature", ApplicableDigest: job.Digest},
				p.WorkerProgressSummary{Source: b.Source(), Task: "Reproduce and fix the regression"},
				p.WorkerProgressSummary{Source: c.Source(), Task: "Explore a discarded alternative"})

			integrate := `{"name":"cv_integrate","arguments":{}}`
			if mode == "selected" {
				integrate = `{"name":"cv_integrate","arguments":{"integrate":["a"]}}`
			}
			turns := []string{
				reclaimQuery("a"), reclaimQuery("b"), reclaimNoChanges,
				`{"name":"cv_integrate","arguments":{"integrate":["b"]}}`,
				integrate,
				`{"name":"cv_review","arguments":{"integrate":[]}}`, // B and C still block delivery
				`{"name":"cv_stop","arguments":{"to":"c","summary":"drop the alternative"}}`,
				reclaimAssignB,
				reclaimReview,
			}
			worker := fakeModelIn(t, bin, "worker", fmt.Sprintf(`
git merge-base --is-ancestor %s HEAD && git merge-base --is-ancestor %s HEAD || exit 43
test -f a.txt && test -f prior.txt && test ! -e c.txt && test ! -e fixed.txt || exit 43
test -f regression.sh && ! sh regression.sh || exit 44
echo fixed > fixed.txt || exit 45
sh regression.sh || exit 46`, a.Head, b.Head), []string{`{"name":"cv_done","arguments":{"summary":"fixed the recovered regression"}}`})
			reviewer := fakeModelIn(t, bin, "reviewer", "", []string{reclaimApprove, reclaimApprove})
			res, err := Run(t.Context(), job, p.Models{
				Lead: reclaimLead(t, bin, turns), Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 20,
			}, dir, sink)

			reclaimAssertVisible(t, sink.memSink, "ready to integrate", "Implement the first feature", short(a.Head))
			reclaimAssertVisible(t, sink.memSink, "needs continuation", "Reproduce and fix the regression", short(b.Head))
			if prompt, _ := leadModelIn(sink.memSink, 1); !strings.Contains(prompt, "Implement the first feature") || !strings.Contains(prompt, "Reproduce and fix the regression") {
				t.Error("the cold-start Lead prompt omits historical assignments")
			}
			if !sink.hasEvent("note", "before reporting no changes") {
				t.Error("cv_no_changes did not explain the pending work")
			}
			if got := reclaimHead(t, bin, 5); got != start {
				t.Errorf("explicit draft attempt changed the candidate: got %s, want %s", got, start)
			}
			candidate := reclaimHead(t, bin, 6)
			if candidate != "" {
				reclaimAssertTree(t, repo, candidate, map[string]string{"prior.txt": "already integrated", "a.txt": "confirmed implementation"}, "regression.sh", "fixed.txt", "c.txt")
			}
			adopt := reclaimAssertEvent(t, sink.memSink, "adopt", "a", a.Source())
			if adopt.Candidate != candidate || !slices.Contains(adopt.Commits, a.Head) {
				t.Errorf("A adoption lacks source commit or integrated revision: %+v, candidate %s", adopt, candidate)
			}
			reclaimAssertEvent(t, sink.memSink, "stop", "c", c.Source())
			reclaimAssertEvent(t, sink.memSink, "assign", "b", b.Source())
			if !sink.hasEvent("note", "before final review") {
				t.Error("approval of A did not report remaining work before delivery")
			}
			if err != nil || res.Status != "ready" {
				t.Fatalf("the resumed Worker and withdrawal should clear the delivery gate: status %q, %v", res.Status, err)
			}
			reclaimAssertTree(t, repo, res.Head, map[string]string{
				"prior.txt": "already integrated", "a.txt": "confirmed implementation", "regression.sh": redTest, "fixed.txt": "fixed",
			}, "c.txt")
			if res.Review.Head != res.Head || res.Review.Digest != job.Digest || len(publishes(sink.memSink)) != 1 {
				t.Errorf("final review or publication was not bound to the completed candidate: %+v", res)
			}
			if strings.Count(res.Evidence, "worker a (") != 1 || !strings.Contains(res.Evidence, short(a.Head)) ||
				!strings.Contains(res.Evidence, "worker b (") || strings.Contains(res.Evidence, "worker c (") {
				t.Errorf("incorrect delivery evidence: %s", res.Evidence)
			}
		})
	}
}

func TestReclaimFlowSecondMachineAfterAdoptAndWithdraw(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	a := reclaimWorker("a", base, commitFiles(t, repo, base, "A delivery", map[string]string{"base.txt": "A's implementation\n"}), true)
	b := reclaimWorker("b", base, commitFiles(t, repo, base, "B diverging draft", map[string]string{"base.txt": "B's experiment\n", "draft.txt": "preserve me\n"}), false)
	c := reclaimWorker("c", base, commitFiles(t, repo, base, "C draft", map[string]string{"c.txt": "withdrawn\n"}), true)
	aSummary := p.WorkerProgressSummary{Source: a.Source(), Task: "Deliver implementation", ApplicableDigest: job.Digest}
	bSummary := p.WorkerProgressSummary{Source: b.Source(), Task: "Continue the experiment"}
	cSummary := p.WorkerProgressSummary{Source: c.Source(), Task: "Close the obsolete alternative", ApplicableDigest: job.Digest}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{a, b, c},
	}, aSummary, bSummary, cSummary)
	res, err := Run(t.Context(), job, p.Models{Lead: reclaimLead(t, bin, []string{
		`{"name":"cv_integrate","arguments":{"integrate":["a"]}}`,
		`{"name":"cv_stop","arguments":{"to":"c","summary":"close the obsolete alternative"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"simulated interruption before resuming B"}}`,
	}), TimeoutSeconds: 20}, dir, sink)
	assertAsked(t, sink.memSink, res, err, "simulated interruption before resuming B")
	reclaimAssertEvent(t, sink.memSink, "stop", "c", c.Source())
	saves := sink.savesSnapshot()
	if len(saves) == 0 {
		t.Fatal("no v2 progress saved after adopting restored A")
	}
	saved := saves[len(saves)-1].meta
	adopt := reclaimAssertEvent(t, sink.memSink, "adopt", "a", a.Source())
	// Withdrawal clears the withdrawn source from the saved Workers list;
	// the adopted source and the still-pending draft remain unchanged.
	if len(saved.Workers) != 2 {
		t.Fatalf("withdrawal from %+v must leave A and B only: %+v", c.Source(), saved)
	}
	for _, w := range []p.ProgressWorker{a, b} {
		i := slices.IndexFunc(saved.Workers, func(w2 p.ProgressWorker) bool { return w2.Source() == w.Source() })
		if i < 0 {
			t.Fatalf("saved progress lost source %+v: %+v", w.Source(), saved)
		}
		if w.Member == "a" {
			w.AdoptedBy = adopt.Candidate
			if w.AdoptedBy == "" {
				t.Fatal("A adoption has no candidate revision")
			}
		}
		if saved.Workers[i] != w {
			t.Errorf("saved source %+v, want %+v", saved.Workers[i], w)
		}
	}
	if slices.IndexFunc(saved.Workers, func(w2 p.ProgressWorker) bool { return w2.Source() == c.Source() }) >= 0 {
		t.Fatalf("withdrawn source %+v remained in saved progress: %+v", c.Source(), saved)
	}
	for _, pair := range [][2]string{{a.Head, adopt.Candidate}, {adopt.Candidate, saved.Candidate}} {
		if ok, err := gitIsAncestor(t.Context(), repo, pair[0], pair[1]); err != nil || !ok {
			t.Fatalf("saved adoption ancestry %s -> %s: %v, %v", pair[0], pair[1], ok, err)
		}
	}

	// Job summaries are the server projection boundary. Now that withdrawal
	// cleared C from the saved snapshot, the server projects only A and B;
	// the withdrawn source is not recoverable on the next machine.
	archiveJob, _ := reclaimInput(t, repo, job, saved)
	archiveRef := archiveJob.Progress.Ref
	privateGitTestRun(t, repo, "update-ref", archiveRef, archiveJob.Progress.Version)
	nextRepo, nextBin, nextDir := serialFixture(t)
	privateGitTestRun(t, nextRepo, "fetch", "--no-tags", repo, archiveRef)
	privateGitTestRun(t, nextRepo, "reset", "--hard", base)
	nextJob := reclaimJob(nextRepo, base)
	nextJob.Claim = "another-machine"
	nextJob.ProgressFormat, nextJob.Progress = archiveJob.ProgressFormat, archiveJob.Progress
	nextJob.WorkerProgress = []p.WorkerProgressSummary{aSummary, bSummary}
	fetchedVersion := privateGitTestRun(t, nextRepo, "rev-parse", "FETCH_HEAD")
	fetchedMeta, ok := p.ParseProgressCommitMessage(privateGitTestRun(t, nextRepo, "show", "-s", "--format=%B", fetchedVersion))
	if !ok || fetchedVersion != nextJob.Progress.Version {
		t.Fatalf("next repository did not retrieve the saved progress version %s: %s", nextJob.Progress.Version, fetchedVersion)
	}
	nextSink := &progressSink{memSink: &memSink{repo: nextRepo, issue: &nextJob.Issue}, loadVersion: fetchedVersion, loadMeta: fetchedMeta}
	worker := fakeModelIn(t, nextBin, "worker", "echo unexpected fallback to an empty checkout >&2; exit 47", nil)
	reviewer := fakeModelIn(t, nextBin, "reviewer", "", []string{reclaimApprove, reclaimApprove})
	res, err = Run(t.Context(), nextJob, p.Models{Lead: reclaimLead(t, nextBin, []string{
		reclaimQuery("a"), reclaimQuery("b"), reclaimQuery("c"),
		reclaimAssignB, // A and B edit the same line of the same file
		reclaimQuery("b"),
		`{"name":"cv_review","arguments":{"integrate":[]}}`, // failed continuation still blocks delivery
		`{"name":"cv_stop","arguments":{"to":"b","summary":"withdraw the conflicting draft"}}`,
		reclaimReview,
	}), Worker: worker, Reviewer: reviewer, TimeoutSeconds: 20}, nextDir, nextSink)

	reclaimAssertVisible(t, nextSink.memSink, "adopted", "Deliver implementation")
	reclaimAssertVisible(t, nextSink.memSink, "needs continuation", "Continue the experiment", short(b.Head))
	if !nextSink.hasEvent("tool_error", `unknown member "c"`) || nextSink.hasEvent("tool_result", "Close the obsolete alternative") {
		t.Error("withdrawn C must not be recoverable or listed on the second machine")
	}
	bQueries := 0
	for _, e := range eventsOfKind(t, nextSink.memSink, "tool_result") {
		if e.Agent == "lead" && e.To == "cv_team" && strings.Contains(e.Text, short(b.Head)) {
			bQueries++
		}
	}
	if bQueries != 2 {
		t.Errorf("B's head must remain queryable before and after the conflict, got %d matching replies", bQueries)
	}
	if started := eventsOfKind(t, nextSink.memSink, "worker_started"); len(started) != 0 {
		t.Errorf("resume conflict started a Worker instead of preserving its draft: %+v", started)
	}
	for _, e := range eventsOfKind(t, nextSink.memSink, "model_in") {
		if e.Agent == "b" {
			t.Error("resume conflict reached the Worker model")
		}
	}
	prompt, _ := leadModelIn(nextSink.memSink, 5)
	for _, want := range []string{"resume", "conflict", short(saved.Candidate), short(b.Head), "base.txt"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("Lead did not see %q in the resume failure", want)
		}
	}
	reclaimAssertTree(t, nextRepo, b.Head, map[string]string{"base.txt": "B's experiment", "draft.txt": "preserve me"})
	if !nextSink.hasEvent("note", "before final review") {
		t.Error("failed continuation silently cleared the pending delivery gate")
	}
	reclaimAssertEvent(t, nextSink.memSink, "stop", "b", b.Source())
	if adoptions := eventsOfKind(t, nextSink.memSink, "adopt"); len(adoptions) != 0 {
		t.Errorf("second machine repeated an adoption or adopted a closed result: %+v", adoptions)
	}
	if err != nil || res.Status != "ready" || res.Head != saved.Candidate {
		t.Fatalf("expected the already integrated candidate after withdrawing B: %+v, %v", res, err)
	}
	reclaimAssertTree(t, nextRepo, res.Head, map[string]string{"base.txt": "A's implementation"}, "draft.txt", "c.txt")
	nextSaves := nextSink.savesSnapshot()
	if len(nextSaves) == 0 {
		t.Fatal("withdrawing B on the second machine did not save the cleared progress")
	}
	for _, s := range nextSaves {
		if s.meta.Candidate != saved.Candidate || s.meta.Base != saved.Base || len(s.meta.Sources) != 0 {
			t.Errorf("withdrawing B changed the saved candidate: %+v", s.meta)
		}
		wantA := a
		wantA.AdoptedBy = adopt.Candidate
		if len(s.meta.Workers) == 0 || len(s.meta.Workers) > 2 || s.meta.Workers[0] != wantA {
			t.Errorf("withdrawal rewrote adopted A: %+v", s.meta)
		}
		if len(s.meta.Workers) == 2 && s.meta.Workers[1] != b {
			t.Errorf("withdrawal rewrote pending B: %+v", s.meta)
		}
	}
	last := nextSaves[len(nextSaves)-1].meta
	wantA := a
	wantA.AdoptedBy = adopt.Candidate
	if len(last.Workers) != 1 || last.Workers[0] != wantA {
		t.Errorf("withdrawing B did not clear B while keeping adopted A: %+v", last)
	}
	if strings.Count(res.Evidence, "worker a (") != 1 || !strings.Contains(res.Evidence, short(a.Head)) ||
		strings.Contains(res.Evidence, "worker b (") || strings.Contains(res.Evidence, "worker c (") {
		t.Errorf("second machine lost or misattributed contribution evidence: %s", res.Evidence)
	}
}

func TestReclaimFlowIncompleteHandoffEvidence(t *testing.T) {
	parallelUnlessStandin(t)
	for _, mode := range []string{"missing", "old issue version"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			job := reclaimJob(repo, base)
			oldDigest := job.Digest
			job.Issue.Body += "\nNew requirement after the handback."
			job.Digest = p.Digest(job.Issue)
			b := reclaimWorker("b", base, commitFiles(t, repo, base, "old handback", map[string]string{"draft.txt": "earlier work\n"}), true)
			summary := p.WorkerProgressSummary{Source: b.Source(), Task: "Earlier assignment"}
			if mode == "old issue version" {
				summary.ApplicableDigest = oldDigest
			}
			job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
				Start: base, Base: base, Digest: oldDigest, Workers: []p.ProgressWorker{b},
			}, summary)
			res, err := Run(t.Context(), job, p.Models{Lead: reclaimLead(t, bin, []string{
				reclaimQuery("b"),
				`{"name":"cv_integrate","arguments":{"integrate":["b"]}}`,
				`{"name":"cv_integrate","arguments":{}}`,
				reclaimNoChanges,
				`{"name":"cv_stop","arguments":{"to":"b","summary":"superseded by the new requirement"}}`,
				reclaimNoChanges,
			}), TimeoutSeconds: 20}, dir, sink)
			reclaimAssertVisible(t, sink.memSink, "needs continuation", summary.Task, short(b.Head))
			if !sink.hasEvent("note", "before reporting no changes") {
				t.Error("incomplete handoff did not block no_changes until withdrawal")
			}
			if got := reclaimHead(t, bin, 4); got != base {
				t.Errorf("handback without applicable evidence changed the candidate: got %s, want %s", got, base)
			}
			reclaimAssertEvent(t, sink.memSink, "stop", "b", b.Source())
			if err != nil || res.Status != "no_changes" || hasPublish(sink.memSink) {
				t.Errorf("withdrawal should clear pending work and allow no_changes: %+v, %v", res, err)
			}
			reclaimAssertTree(t, repo, b.Head, map[string]string{"draft.txt": "earlier work"})
		})
	}
}

func TestReclaimFlowSameMemberRoundAndReply(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	b := reclaimWorker("b", base, commitFiles(t, repo, base, "first B", map[string]string{"first.txt": "first assignment\n"}), true)
	other := reclaimWorker("b", base, commitFiles(t, repo, base, "other B", map[string]string{"other.txt": "different session\n"}), true)
	other.Session = p.RunSession("another-original-session")
	selectB := fmt.Sprintf("b@%s/%d", b.Session, b.Delegation)
	selectOther := fmt.Sprintf("b@%s/%d", other.Session, other.Delegation)
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{b, other},
	}, p.WorkerProgressSummary{Source: b.Source(), Task: "First assignment", ApplicableDigest: job.Digest},
		p.WorkerProgressSummary{Source: other.Source(), Task: "Different session assignment", Withdrawn: true})

	worker := fakeModelIn(t, bin, "worker", `
test -f first.txt && test ! -e other.txt || exit 48
[ "$n" = 1 ] || { echo 'reply ended without handback' >&2; exit 49; }`, []string{
		`{"name":"cv_talk","arguments":{"to":"lead","message":"I can only answer this question so far."}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: reclaimLead(t, bin, []string{
		reclaimQuery(selectB), reclaimQuery(selectOther),
		fmt.Sprintf(`{"name":"cv_assign","arguments":{"assignments":[{"id":%q,"task":"Extend the first assignment for the new requirement"}]}}`, selectB),
		reclaimReview, // wait for the reply-only attempt and try all finished work
		fmt.Sprintf(`{"name":"cv_integrate","arguments":{"integrate":[%q]}}`, selectB),
		reclaimNoChanges,
		fmt.Sprintf(`{"name":"cv_stop","arguments":{"to":%q,"summary":"withdraw the unconfirmed extension"}}`, selectB),
		reclaimNoChanges,
	}), Worker: worker, Reviewer: []string{"false"}, TimeoutSeconds: 20}, dir, sink)
	reclaimAssertVisible(t, sink.memSink, "ready to integrate", "First assignment", short(b.Head))
	reclaimAssertVisible(t, sink.memSink, "withdrawn", "Different session assignment")
	assign := reclaimAssertEvent(t, sink.memSink, "assign", "b", b.Source())
	if assign.Delegation != b.Delegation || assign.Session != p.RunSession(job.Claim) || assign.Session == b.Session {
		t.Errorf("same member and round must be attributed to distinct sessions: %+v", assign)
	}
	if !sink.hasEvent("message", "I can only answer this question so far.") || len(eventsOfKind(t, sink.memSink, "done")) != 0 {
		t.Error("expected a real Worker reply without any handback")
	}
	saves := sink.savesSnapshot()
	if len(saves) == 0 {
		t.Fatal("withdrawing the unconfirmed extension did not save the cleared progress")
	}
	for _, s := range saves {
		if s.meta.Candidate != "" || len(s.meta.Sources) != 0 {
			t.Errorf("reply-only continuation saved a candidate or sources: %+v", s.meta)
		}
		for _, w := range s.meta.Workers {
			if w.Session == p.RunSession(job.Claim) {
				t.Errorf("reply-only continuation saved a successor: %+v", s.meta)
			}
			if w.Source() == b.Source() {
				t.Errorf("withdrawal left the resumed source %+v: %+v", w, s.meta)
			}
			if w.Source() != other.Source() || w != other {
				t.Errorf("reply-only continuation changed another saved source: %+v in %+v", w, s.meta)
			}
		}
	}
	last := saves[len(saves)-1].meta
	if len(last.Workers) != 1 || last.Workers[0].Source() != other.Source() || last.Workers[0] != other ||
		last.Start != base || last.Base != base || last.Digest != job.Digest {
		t.Fatalf("withdrawal did not clear the resumed source and keep the unrelated one: %+v", last)
	}
	if adoptions := eventsOfKind(t, sink.memSink, "adopt"); len(adoptions) != 0 {
		t.Errorf("the reply or same-name result was adopted: %+v", adoptions)
	}
	if got := reclaimHead(t, bin, 6); got != base {
		t.Errorf("a reply without handback changed the candidate: got %s, want %s", got, base)
	}
	if !sink.hasEvent("note", "before reporting no changes") {
		t.Error("the unfinished extension stopped counting as pending")
	}
	reclaimAssertEvent(t, sink.memSink, "stop", "b", b.Source())
	if err != nil || res.Status != "no_changes" || hasPublish(sink.memSink) {
		t.Errorf("expected no changes only after withdrawal: status %q, %v", res.Status, err)
	}
}

type reclaimRejectingHandbackSink struct {
	*progressSink
	err error
}

func (s reclaimRejectingHandbackSink) Log(ctx context.Context, event p.Event) error {
	if event.Kind == "done" && event.Role == "worker" {
		return s.err
	}
	return s.progressSink.Log(ctx, event)
}

func TestReclaimFlowHandbackWriteFailure(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	b := reclaimWorker("b", base, commitFiles(t, repo, base, "draft", map[string]string{"draft.txt": "original\n"}), true)
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{b},
	}, p.WorkerProgressSummary{Source: b.Source(), Task: "original", ApplicableDigest: job.Digest})
	worker := fakeModelIn(t, bin, "worker", "test -f draft.txt && echo fixed > fixed.txt || exit 50", []string{
		`{"name":"cv_done","arguments":{"summary":"finished the continuation"}}`,
	})
	logErr := errors.New("handback write rejected")
	_, err := Run(t.Context(), job, p.Models{
		Lead: reclaimLead(t, bin, []string{reclaimAssignB, reclaimReview,
			`{"name":"cv_stop","arguments":{"to":"b","summary":"withdraw after the write failed"}}`, reclaimNoChanges}),
		Worker: worker, Reviewer: []string{"false"}, TimeoutSeconds: 20,
	}, dir, reclaimRejectingHandbackSink{sink, logErr})
	reclaimAssertEvent(t, sink.memSink, "assign", "b", b.Source())
	if !sink.hasEvent("note", "record Worker handback: "+logErr.Error()) {
		t.Fatal("Lead did not receive the handback write failure")
	}
	saves := sink.savesSnapshot()
	if !errors.Is(err, logErr) || hasPublish(sink.memSink) {
		t.Fatalf("failed handback entered delivery: %v, saves %+v", err, saves)
	}
	if len(saves) == 0 {
		t.Fatal("withdrawing after the failed handback did not save the cleared progress")
	}
	for _, s := range saves {
		m := s.meta
		if m.Candidate != "" || len(m.Sources) != 0 || m.Start != base || m.Base != base || m.Digest != job.Digest {
			t.Fatalf("failed handback entered recovery or delivery: %+v", m)
		}
		for _, w := range m.Workers {
			// A failed handback may at most keep the unconfirmed commit as an
			// unfinished source; it must never record a confirmed handback or
			// adoption, and only current-round work may appear.
			if w.HandedBack || w.AdoptedBy != "" {
				t.Fatalf("failed handback recorded a confirmed submission: %+v in %+v", w, m)
			}
			if w.Session != p.RunSession(job.Claim) || w.Member != "b" || w.Delegation != 1 {
				t.Fatalf("failed handback saved an unexpected source: %+v in %+v", w, m)
			}
		}
	}
	reclaimAssertTree(t, repo, b.Head, map[string]string{"draft.txt": "original"}, "fixed.txt")
}

// Both claims use the Team tools. The second claim's summaries model the
// Server projection of the first claim's observed assign and done records.
func TestReclaimFlowContinuedHandback(t *testing.T) {
	parallelUnlessStandin(t)
	for _, mode := range []string{"handback", "adoption", "changed digest", "verify without edit", "second round", "withdraw successor",
		"full handed-back source", "full draft without adoption evidence", "full draft with adoption evidence"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			job := reclaimJob(repo, base)
			original := reclaimWorker("b", base, commitFiles(t, repo, base, "draft", map[string]string{"draft.txt": "original\n"}), mode == "full handed-back source")
			meta := p.ProgressCommitMeta{Start: base, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{original}}
			summaries := []p.WorkerProgressSummary{{Source: original.Source(), Task: "original task"}}
			full := strings.HasPrefix(mode, "full")
			adopted := mode == "adoption" || full
			if full {
				for i := 1; i < p.ProgressMaxSources; i++ {
					w := reclaimWorker(fmt.Sprintf("worker-%d", i), base, base, false)
					meta.Workers = append(meta.Workers, w)
					summaries = append(summaries, p.WorkerProgressSummary{Source: w.Source(), Withdrawn: true})
				}
			}
			job, sink := reclaimInput(t, repo, job, meta, summaries...)
			turns := []string{reclaimAssignB}
			if mode == "second round" {
				turns = append(turns, `{"name":"cv_assign","arguments":{"assignments":[{"id":"b","task":"complete the second round"}]}}`)
			}
			if adopted {
				turns = append(turns, `{"name":"cv_integrate","arguments":{}}`)
			}
			const move = `{"name":"cv_needs_input","arguments":{"summary":"move the claim"}}`
			turns = append(turns, move)
			pre := "grep -qx original draft.txt || exit 50"
			workerTurns := []string{`{"name":"cv_done","arguments":{"summary":"completed the continuation"}}`}
			switch mode {
			case "verify without edit":
			case "second round":
				pre += "\nprintf '%s\\n' \"$n\" >> fixed.txt"
				workerTurns = append(workerTurns, workerTurns[0])
			default:
				pre += "\necho fixed > fixed.txt"
			}
			worker := fakeModelIn(t, bin, "worker", pre, workerTurns)
			res, err := Run(t.Context(), job, p.Models{Lead: reclaimLead(t, bin, turns), Worker: worker, TimeoutSeconds: 20}, dir, sink)
			assertAsked(t, sink.memSink, res, err, "move the claim")
			done := eventsOfKind(t, sink.memSink, "done")
			if len(done) != len(workerTurns) {
				t.Fatalf("lost a confirmed handback: %+v", done)
			}
			last := done[len(done)-1]
			for _, e := range done {
				if e.WorkerDigest != job.Digest || len(e.Commits) != 1 {
					t.Fatalf("handback lacks its exact requirement version or head: %+v", e)
				}
			}
			var assignments []p.Event
			for _, e := range eventsOfKind(t, sink.memSink, "assign") {
				if e.WorkerSource != nil && *e.WorkerSource == original.Source() {
					assignments = append(assignments, e)
				}
			}
			if len(assignments) != len(done) || assignments[len(assignments)-1].Delegation != last.Delegation {
				t.Fatalf("handbacks lack their linked original assignment: %+v", assignments)
			}
			assign := assignments[len(assignments)-1]
			saves := sink.savesSnapshot()
			if len(saves) == 0 {
				t.Fatal("continuation has no saved snapshot")
			}
			saved := saves[len(saves)-1].meta
			old := saved.Workers[0]
			wantOriginal := original
			wantOriginal.AdoptedBy = old.AdoptedBy
			if old != wantOriginal {
				t.Fatalf("rewrote original contribution: %+v", old)
			}
			nextSource := p.WorkerSource{Session: assign.Session, Member: assign.To, Delegation: assign.Delegation}
			if full {
				if len(saved.Workers) != p.ProgressMaxSources || (old.AdoptedBy != "") != original.HandedBack || !sink.hasEvent("note", "32 Worker sources") {
					t.Fatalf("capacity fallback lacks accurate adoption or diagnosis: %+v", saved)
				}
			} else {
				if len(saved.Workers) != 1+len(done) {
					t.Fatalf("missing successor: %+v", saved)
				}
				w := saved.Workers[len(saved.Workers)-1]
				if w.Source() != nextSource || !w.HandedBack || w.Head != last.Commits[0] || (w.AdoptedBy != "") != adopted {
					t.Fatalf("incorrect successor handback or adoption: %+v", w)
				}
				if mode == "verify without edit" && w.Head != w.Start {
					t.Fatalf("verifying the existing draft changed the Worker checkout: %+v", w)
				}
				summaries[0].CoveredBy = nextSource
				if mode == "second round" {
					summaries = append(summaries, p.WorkerProgressSummary{Source: saved.Workers[1].Source(), Task: assignments[0].Text, CoveredBy: nextSource})
				}
				summaries = append(summaries, p.WorkerProgressSummary{Source: nextSource, Task: assign.Text, ApplicableDigest: last.WorkerDigest})
			}
			if adopted {
				reclaimAssertTree(t, repo, saved.Candidate, map[string]string{"draft.txt": "original", "fixed.txt": "fixed"})
				if mode == "full draft with adoption evidence" {
					// The Server projects this exact omitted continuation as
					// summary adoption while the original remains a draft in Git.
					adopt := reclaimAssertEvent(t, sink.memSink, "adopt", original.Member, original.Source())
					if adopt.Session != assign.Session || adopt.Delegation != last.Delegation ||
						adopt.Candidate != saved.Candidate || !slices.Equal(adopt.Commits, last.Commits) {
						t.Fatalf("adopt does not name the omitted continuation handback: %+v", adopt)
					}
					summaries[0].AdoptedBy = adopt.Candidate
				}
			} else if saved.ResumeHead() != base {
				t.Fatalf("handback changed the candidate: %+v", saved)
			}

			archive, _ := reclaimInput(t, repo, job, saved)
			privateGitTestRun(t, repo, "update-ref", archive.Progress.Ref, archive.Progress.Version)
			nextRepo, nextBin, nextDir := serialFixture(t)
			privateGitTestRun(t, nextRepo, "fetch", "--no-tags", repo, archive.Progress.Ref)
			privateGitTestRun(t, nextRepo, "reset", "--hard", base)
			nextJob := reclaimJob(nextRepo, base)
			nextJob.Claim = "third-machine"
			nextJob.ProgressFormat, nextJob.Progress, nextJob.WorkerProgress = archive.ProgressFormat, archive.Progress, summaries
			if mode == "changed digest" {
				nextJob.Issue.Body += "\nA further requirement."
				nextJob.Digest = p.Digest(nextJob.Issue)
			}
			version := privateGitTestRun(t, nextRepo, "rev-parse", "FETCH_HEAD")
			fetched, ok := p.ParseProgressCommitMessage(privateGitTestRun(t, nextRepo, "show", "-s", "--format=%B", version))
			if !ok {
				t.Fatal("invalid fetched snapshot")
			}
			if full && (len(fetched.Workers) != p.ProgressMaxSources || fetched.Workers[0] != old) {
				t.Fatalf("reclaimed snapshot changed the capacity or the original source: %+v", fetched)
			}
			nextSink := &progressSink{memSink: &memSink{repo: nextRepo, issue: &nextJob.Issue}, loadVersion: version, loadMeta: fetched}
			var advancedTarget string
			if mode == "full draft with adoption evidence" {
				// Advance the target after the claim so review must save a
				// successor snapshot of the recovered candidate.
				advancedTarget = commitFiles(t, nextRepo, base, "advance target", map[string]string{"target.txt": "advanced\n"})
				nextSink.readBase = func() (string, error) { return advancedTarget, nil }
			}
			nextTurns := []string{reclaimQuery(workerSourceSelector(original.Source())), reclaimReview, move}
			if mode == "withdraw successor" {
				nextTurns = []string{nextTurns[0], fmt.Sprintf(`{"name":"cv_stop","arguments":{"to":%q,"summary":"withdraw the continuation"}}`, workerSourceSelector(nextSource)), reclaimNoChanges}
			}
			reviewer := fakeModelIn(t, nextBin, "reviewer", "", []string{reclaimApprove})
			res, err = Run(t.Context(), nextJob, p.Models{Lead: reclaimLead(t, nextBin, nextTurns), Reviewer: reviewer, TimeoutSeconds: 20}, nextDir, nextSink)
			reclaimAssertTree(t, nextRepo, original.Head, map[string]string{"draft.txt": "original"}, "fixed.txt")
			adoptions := eventsOfKind(t, nextSink.memSink, "adopt")
			if mode == "withdraw successor" {
				if err != nil || res.Status != "no_changes" {
					t.Fatalf("withdrawing the successor left pending work: %+v, %v", res, err)
				}
				for i := range summaries {
					summary := &summaries[i]
					stop := reclaimAssertEvent(t, nextSink.memSink, "stop", summary.Source.Member, summary.Source)
					summary.Withdrawn, summary.CoveredBy, summary.ApplicableDigest = stop.Delegation == 0 && stop.WorkerSource != nil, p.WorkerSource{}, ""
				}
				nextJob.Claim = "fourth-machine"
				fourthSink := &progressSink{memSink: &memSink{repo: nextRepo, issue: &nextJob.Issue}, loadVersion: version, loadMeta: fetched}
				// The fake lead writes its counter under bin, so the bin must
				// live in the writable cache root serialFixture resolves: the
				// Linux sandbox keeps /tmp read-only for every member.
				_, fourthBin, fourthDir := serialFixture(t)
				res, err = Run(t.Context(), nextJob, p.Models{Lead: reclaimLead(t, fourthBin, []string{
					reclaimQuery(workerSourceSelector(original.Source())), reclaimQuery(workerSourceSelector(nextSource)), reclaimNoChanges,
				}), TimeoutSeconds: 20}, fourthDir, fourthSink)
				reclaimAssertVisible(t, fourthSink.memSink, original.Head, "withdrawn")
				reclaimAssertVisible(t, fourthSink.memSink, last.Commits[0], "withdrawn")
				if err != nil || res.Status != "no_changes" {
					t.Fatalf("withdrawn work reappeared after reclaim: %+v, %v", res, err)
				}
				return
			}
			if mode == "changed digest" || mode == "full draft without adoption evidence" {
				reclaimAssertVisible(t, nextSink.memSink, original.Head, "needs continuation")
				assertAsked(t, nextSink.memSink, res, err, "move the claim")
				if hasPublish(nextSink.memSink) || len(adoptions) != 0 {
					t.Fatal("missing applicable handback did not block delivery")
				}
				return
			}
			if full {
				reclaimAssertVisible(t, nextSink.memSink, original.Head, "adopted")
			} else {
				reclaimAssertVisible(t, nextSink.memSink, original.Head, "covered by", workerSourceSelector(nextSource))
			}
			if err != nil || res.Status != "ready" || !strings.Contains(res.Evidence, short(original.Head)) {
				t.Fatalf("delivery missed original contribution evidence: %+v, %v; notes: %+v", res, err, eventsOfKind(t, nextSink.memSink, "note"))
			}
			if mode == "full draft with adoption evidence" {
				if strings.Count(res.Evidence, "recovered contribution "+workerSourceSelector(original.Source())) != 1 {
					t.Fatalf("delivery duplicated the original contribution: %+v", res)
				}
				reclaimAssertTree(t, nextRepo, res.Head, map[string]string{"draft.txt": "original", "fixed.txt": "fixed", "target.txt": "advanced"})
				nextSaves := nextSink.savesSnapshot()
				if len(nextSaves) == 0 {
					t.Fatal("no successor snapshot after refreshing the target")
				}
				nextSaved := nextSaves[len(nextSaves)-1].meta
				if err := p.ProgressCommitMetaValid(nextSaved); err != nil {
					t.Fatalf("successor snapshot is invalid: %v", err)
				}
				if nextSaved.Candidate != res.Head || nextSaved.Base != advancedTarget || !slices.Equal(nextSaved.Workers, fetched.Workers) {
					t.Fatalf("successor snapshot changed original Worker facts or lost the refreshed candidate: %+v", nextSaved)
				}
			}
			if adopted && len(adoptions) != 0 || !adopted && (len(adoptions) != 1 || !slices.Contains(adoptions[0].Commits, last.Commits[0])) {
				t.Errorf("reclaimed claim repeated or missed adoption: %+v", adoptions)
			}
		})
	}
}

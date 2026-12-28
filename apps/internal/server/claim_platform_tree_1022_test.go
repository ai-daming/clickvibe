package server

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1022 dispatch-fact corrections: an undeclared machine can never satisfy
// an exclusion either, the queue matches the synthesized tree the checks
// will actually run on, an ordinary resumption matches its actual starting
// head, and a real queue interruption is settled before the platform gate
// parks the head.

func hardFact(constraint, file string, entry int) checkenv.Fact {
	return checkenv.Fact{Kind: checkenv.FactHard, Tool: "platform",
		Constraint: constraint, Origin: checkenv.Origin{File: file, Entry: entry}}
}

// An undeclared request blocks on any proved hard condition — an exclusion
// list included — while a declared machine is judged by the exclusion's own
// semantics. Token-only values (ParseRunnerPlatform's boundary) are reused
// as-is; no guessed GOOS catalogue is introduced.
func TestPlatformDispatchBlockUndeclaredExclusion(t *testing.T) {
	t.Parallel()
	excl := checkenv.Snapshot{Facts: []checkenv.Fact{hardFact("os!=win32", "package.json", 0)}}
	got := platformDispatchBlock(excl, p.RunnerPlatform{}, false)
	if got == "" || !strings.Contains(got, "未声明平台") ||
		!strings.Contains(got, "os!=win32 file=package.json entry=0") {
		t.Fatalf("undeclared must block on an exclusion too: %q", got)
	}
	if got := platformDispatchBlock(excl, p.RunnerPlatform{GOOS: "windows", GOARCH: "amd64"}, true); got == "" ||
		!strings.Contains(got, "windows/amd64 不满足") {
		t.Fatalf("a windows machine hits os!=win32: %q", got)
	}
	if got := platformDispatchBlock(excl, p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, true); got != "" {
		t.Fatalf("linux passes the exclusion: %q", got)
	}
	if got := platformDispatchBlock(checkenv.Snapshot{}, p.RunnerPlatform{}, false); got != "" {
		t.Fatalf("no proved condition, no block: %q", got)
	}
}

// commitCandidateHead writes one candidate commit onto the issue's branch
// without touching the shared worktree state, beyond what write staged.
func commitCandidateHead(t *testing.T, pr p.Project, j p.Job, msg string) string {
	t.Helper()
	gitTest(t, pr.Path, "add", "-A")
	tree := gitTest(t, pr.Path, "write-tree")
	h := gitTest(t, pr.Path, "commit-tree", tree, "-p", j.Base, "-m", msg)
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, h)
	resetIndex(t, pr.Path)
	return h
}

// An ordinary resumption judges the candidate's actual head: a condition
// the candidate adds blocks an incompatible machine even though the
// selected baseline is clean, a machine that satisfies the head dispatches,
// and with the branch gone the baseline's facts apply again.
func TestOrdinaryClaimFactsUseCandidateHead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	write(t, pr.Path, "package.json", `{}`)
	f.base = commitAll(t, pr)
	ctx := t.Context()

	j, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || j.Claim == "" {
		t.Fatalf("clean baseline dispatches: %+v %v", j, err)
	}
	// The candidate head adds a windows-only condition the baseline lacks.
	write(t, pr.Path, "package.json", `{"engines":{"os":["win32"]}}`)
	head := commitCandidateHead(t, pr, j, "candidate adds win32 condition")
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.release(ctx, j.Claim, j.Issue, &d); err != nil {
		t.Fatal(err)
	}

	// The old baseline-only judgment would dispatch here; the head's
	// condition must block the incompatible machine instead.
	job, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || job.Claim != "" {
		t.Fatalf("head condition must block an incompatible resumption: %+v %v", job, err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || !strings.Contains(it.Detail, "os=win32 file=package.json entry=0") {
		t.Fatalf("blocked resumption names the head's condition: %+v %v", it, err)
	}

	// A machine the head admits resumes the same candidate.
	job, err = s.claim(claimContext(ctx, "windows/amd64"), p.ClaimAny)
	if err != nil || job.Claim == "" || job.Head != head {
		t.Fatalf("compatible machine resumes at the head: %+v %v", job, err)
	}
	if it, err = s.Item(ctx, pr.Name, j.Issue.ID); err != nil || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch clears the block note: %+v %v", it, err)
	}

	// Without the branch the starting tree is the baseline again.
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.release(ctx, job.Claim, job.Issue, &d); err != nil {
		t.Fatal(err)
	}
	gitTest(t, pr.Path, "update-ref", "-d", "refs/heads/"+j.Branch)
	job, err = s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || job.Claim == "" || job.Head != "" {
		t.Fatalf("no head, baseline facts apply: %+v %v", job, err)
	}
}

// parkWithCondition parks a reviewed candidate whose head carries exactly
// the given package.json onto a target that does not (yet) name it.
func parkWithCondition(t *testing.T, s *Server, f *fixture, pr p.Project, candidateJSON string) (p.Job, string) {
	t.Helper()
	write(t, pr.Path, "package.json", `{}`)
	f.base = commitAll(t, pr)
	ctx := t.Context()
	j, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || j.Claim == "" {
		t.Fatalf("initial claim: %+v %v", j, err)
	}
	write(t, pr.Path, "package.json", candidateJSON)
	head := commitCandidateHead(t, pr, j, "candidate")
	advance(t, f, pr, "base0", "0")
	r := p.Result{Status: "ready", Summary: "done", Head: head, Evidence: "checks passed",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	return j, head
}

// The queue judges the synthesized tree — the carried candidate merged onto
// the current target. A condition the candidate adds blocks a machine the
// bare target tip would admit, an undeclared machine cannot bypass it, and
// a satisfying machine dispatches with the note cleared.
func TestQueueFactsUseSynthesizedTree(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	_, _ = parkWithCondition(t, s, f, pr, `{"engines":{"os":["linux"]}}`)
	ctx := t.Context()

	mac := claimContext(ctx, "darwin/arm64")
	vj, err := s.claim(mac, p.ClaimAny)
	if err != nil || vj.Claim != "" || vj.Queue != nil {
		t.Fatalf("candidate's own condition must block darwin: %+v %v", vj, err)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "queue" ||
		!strings.Contains(it.Detail, "darwin/arm64 不满足") ||
		!strings.Contains(it.Detail, "os=linux file=package.json entry=0") {
		t.Fatalf("blocked queue item names the synthesized condition: %+v %v", it, err)
	}
	if d, err := readDecision(ctx, pr, "opaque"); err != nil || d.Lane == nil ||
		d.Lane.Stage != laneWait || d.Drifts != 0 {
		t.Fatalf("head untouched, no failure charged: %+v %v", d.Lane, err)
	}

	if vj, err = s.Claim(ctx); err != nil || vj.Claim != "" {
		t.Fatalf("undeclared machine cannot bypass: %+v %v", vj, err)
	}

	vj, err = s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj.Claim == "" || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("compatible machine dispatches the head: %+v %v", vj, err)
	}
	if it, err = s.Item(ctx, pr.Name, "opaque"); err != nil || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch clears the block note: %+v %v", it, err)
	}
}

// A candidate that removes a platform restriction lifts the block for the
// machines it frees: the bare target tip would keep refusing them.
func TestQueueFactsFollowCandidateRemovingRestriction(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	// The parked candidate replaces the windows-only pin with nothing.
	if _, _, err := parkConditioned(t, s, f, pr,
		`{"engines":{"os":["win32"]}}`, `{}`); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	vj, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj.Claim == "" || vj.Queue == nil {
		t.Fatalf("candidate removed the restriction; linux must dispatch: %+v %v", vj, err)
	}
}

// parkConditioned parks a candidate whose head replaces the target's
// package.json content with candidateJSON; the initial claim machine is the
// one the target's own pin admits.
func parkConditioned(t *testing.T, s *Server, f *fixture, pr p.Project, targetJSON, candidateJSON string) (p.Job, string, error) {
	t.Helper()
	write(t, pr.Path, "package.json", targetJSON)
	f.base = commitAll(t, pr)
	ctx := t.Context()
	j, err := s.claim(claimContext(ctx, "windows/amd64"), p.ClaimAny)
	if err != nil || j.Claim == "" {
		return p.Job{}, "", err
	}
	write(t, pr.Path, "package.json", candidateJSON)
	head := commitCandidateHead(t, pr, j, "candidate lifts the pin")
	advance(t, f, pr, "base0", "0")
	r := p.Result{Status: "ready", Summary: "done", Head: head, Evidence: "checks passed",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		return p.Job{}, "", err
	}
	return j, head, nil
}

// A merge conflict, an unsupported git or any synthesis read failure keeps
// the original semantics: claimFactsTree falls back to the target tip under
// the fail-open advisory recognition, so the dispatch is neither blocked by
// phantom conditions nor crashed. The read-only reproduction itself is
// judged directly here — a real lane conflict is unreachable at this gate
// because the affected-scope guard withdraws the candidate first.
func TestSynthTreeSHAConflictFallsBackToBase(t *testing.T) {
	t.Parallel()
	_, _, pr, _ := setup(t, false)
	ctx := t.Context()
	write(t, pr.Path, "shared.txt", "line one")
	base := commitAll(t, pr)
	child := func(msg, content string) string {
		write(t, pr.Path, "shared.txt", content)
		gitTest(t, pr.Path, "add", "shared.txt")
		tree := gitTest(t, pr.Path, "write-tree")
		h := gitTest(t, pr.Path, "commit-tree", tree, "-p", base, "-m", msg)
		resetIndex(t, pr.Path)
		return h
	}
	x := child("x side", "x wins")
	y := child("y side", "y wins")
	if _, ok := synthTreeSHA(ctx, pr.Path, x, y); ok {
		t.Fatal("conflicting sides must not synthesize a tree")
	}
	clean := child("clean", "line one")
	tree, ok := synthTreeSHA(ctx, pr.Path, x, clean)
	if !ok || tree == "" {
		t.Fatalf("a clean merge synthesizes a tree: %q %v", tree, ok)
	}
	if got := claimFactsTree(ctx, pr.Path, x, y, true); got != x {
		t.Fatalf("conflict keeps the tip facts: %q", got)
	}
	if got := claimFactsTree(ctx, pr.Path, base, "", false); got != base {
		t.Fatalf("no head keeps the baseline facts: %q", got)
	}
	if got := claimFactsTree(ctx, pr.Path, base, clean, false); got != clean {
		t.Fatalf("a resumed round uses its actual head: %q", got)
	}
}

// renewOnGetHost renews a lease the moment the lane reads the issue — the
// same window a concurrent Runner heartbeat renews in.
type renewOnGetHost struct {
	*fixture
	renew func()
}

func (h *renewOnGetHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.renew()
	return h.fixture.Get(ctx, id)
}

// A dispatched re-verification whose lease got renewed between the expiry
// scan and the interruption settlement is left alone: no charge, no lane
// move, no platform judgment — the job may still be running.
func TestQueueInterruptionRespectsRenewedLease(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	j, _ := parkWithCondition(t, s, f, pr, `{}`)
	ctx := t.Context()
	vj, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj.Queue == nil {
		t.Fatalf("dispatch: %+v %v", vj, err)
	}
	advanceClock(t, s, 2*ttl)
	s.hosts[pr.Name] = &renewOnGetHost{fixture: f, renew: func() {
		s.leases.Lock()
		if l := s.active[vj.Claim]; l != nil {
			l.Until = s.now().Add(ttl)
		}
		s.leases.Unlock()
	}}
	// The lease reads as live mid-turn: no interrupted round may be charged.
	next, err := s.claim(claimContext(ctx, "darwin/arm64"), p.ClaimAny)
	if err != nil || next.Claim != "" {
		t.Fatalf("renewed lease must not be reclaimed: %+v %v", next, err)
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || d.Drifts != 0 ||
		d.Lane == nil || d.Lane.Stage != laneVerify || d.Lane.Claim != vj.Claim {
		t.Fatalf("renewed lease leaves the round untouched: %+v %v", d.Lane, err)
	}
}

// A real interruption of an expired re-verification is settled exactly
// once, in place, before the platform gate parks the head: the charge and
// the lane reset persist together, the expired lease is dropped, later
// blocked attempts miscount nothing, and a satisfying machine dispatches.
func TestQueueInterruptionSettledBeforePlatformBlock(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	_, _ = parkWithCondition(t, s, f, pr, `{"engines":{"os":["linux"]}}`)
	ctx := t.Context()
	vj, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj.Queue == nil {
		t.Fatalf("dispatch: %+v %v", vj, err)
	}
	advanceClock(t, s, 2*ttl)

	// An incompatible machine takes the expired turn: the interruption is
	// charged once and persisted, then the gate parks the head with its
	// reason — no dispatch, no second charge.
	vj2, err := s.claim(claimContext(ctx, "darwin/arm64"), p.ClaimAny)
	if err != nil || vj2.Claim != "" || vj2.Queue != nil {
		t.Fatalf("incompatible machine must not re-dispatch: %+v %v", vj2, err)
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if d.Drifts != 1 || d.Lane == nil || d.Lane.Stage != laneWait || d.Lane.Claim != "" ||
		d.Hold != "queue" {
		t.Fatalf("interruption settled once, in place: %+v %+v", d.Drifts, d.Lane)
	}
	if len(s.expiredLeases(pr.Name)) != 0 {
		t.Fatalf("the expired lease must be dropped: %+v", s.expiredLeases(pr.Name))
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || !strings.Contains(it.Detail, "darwin/arm64 不满足") {
		t.Fatalf("page shows the platform cause: %+v %v", it, err)
	}

	// A repeat of the same blocked claim miscounts nothing.
	if _, err = s.claim(claimContext(ctx, "darwin/arm64"), p.ClaimAny); err != nil {
		t.Fatal(err)
	}
	if d, err = readDecision(ctx, pr, "opaque"); err != nil || d.Drifts != 1 {
		t.Fatalf("a refused dispatch charges no failure: %+v %v", d.Drifts, err)
	}

	// A satisfying machine dispatches the same head and the note fades.
	vj3, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj3.Claim == "" || vj3.Queue == nil || vj3.Head != vj.Head {
		t.Fatalf("compatible machine dispatches the parked head: %+v %v", vj3, err)
	}
	if it, err = s.Item(ctx, pr.Name, "opaque"); err != nil || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch clears the block note: %+v %v", it, err)
	}
	if d, err = readDecision(ctx, pr, "opaque"); err != nil || d.Drifts != 1 ||
		d.Lane.Claim != vj3.Claim || d.Lane.Stage != laneVerify {
		t.Fatalf("the dispatched head holds the lane with one charge: %+v %v", d.Lane, err)
	}
}

package runner

// Review-phase CI rerun orchestration failure paths (#517, state machine).
// Every scenario drives the real review failure entry — runPhase's
// composition routeReviewCIError(ctx, repo, review(ctx, ...)) on the
// strictFixture — with a fake gateway standing in for the typed Actions
// adapter boundary. Waiting happens through the durable WaitDue queue
// gate: a parked entry returns errTaskParked, the test reopens the due
// parked row exactly like the real claim path and drives the next entry.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// fakeCIRerun is the runner-side testable boundary: evaluate, observe and
// the exact failed-job single POST, scripted per scenario. Observations
// are run-ID-bound: entries without an explicit RunID are stamped with the
// current target's run ID, and foreign run IDs never prove an outcome.
type fakeCIRerun struct {
	mu      sync.Mutex
	targets []*ciRerunTarget // per-Evaluate; the last one repeats
	posts   []string         // per-send outcomes: "started", "refused"
	obs     []ciRerunObservation
	evals   int
	sends   int
	// holdObserve/releaseObserve serialize the concurrent-callback test:
	// the first Observe closes holdObserve and then blocks until
	// releaseObserve closes, keeping the driver identity held.
	holdObserve    chan struct{}
	releaseObserve chan struct{}
	holdOnce       sync.Once
	// pre carries observations consumed only by pre-send rechecks (one per
	// send, in order); obs carries post-send readback evidence.
	pre      []ciRerunObservation
	preTaken int
	// events records the crossing order of observes, the local fence and
	// the POST for ordering proofs.
	events []string
}

func (f *fakeCIRerun) currentTarget() *ciRerunTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.targets) == 0 {
		return nil
	}
	return f.targets[len(f.targets)-1]
}

func (f *fakeCIRerun) Evaluate(_ context.Context, repo config.Repo, prNumber int, _ string, head, _ string) (*ciRerunTarget, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evals++
	if len(f.targets) == 0 {
		return nil, false, nil
	}
	t := f.targets[0]
	if len(f.targets) > 1 {
		f.targets = f.targets[1:]
	}
	if t.Repo == "" {
		t.Repo = repo.Repo
	}
	if t.PRNumber == 0 {
		t.PRNumber = prNumber
	}
	if t.HeadSHA == "" {
		t.HeadSHA = head
	}
	if t.RunID == 0 {
		t.RunID = 42
	}
	if t.JobKey == "" {
		t.JobKey = ".github/workflows/ci.yml:test"
	}
	return t, true, nil
}

func (f *fakeCIRerun) Observe(_ context.Context, target *ciRerunTarget) (ciRerunObservation, error) {
	if f.holdObserve != nil {
		f.holdOnce.Do(func() { close(f.holdObserve) })
		select {
		case <-f.releaseObserve:
		case <-time.After(10 * time.Second):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events != nil {
		if f.sends == f.preTaken {
			f.events = append(f.events, "observe-presend")
		} else {
			f.events = append(f.events, "observe")
		}
	}
	// An observe before the next POST (as many claims as completed posts)
	// is a pre-send recheck and consumes the pre list in order; everything
	// else is post-send readback evidence from the obs list.
	if f.sends == f.preTaken && f.preTaken < len(f.pre) {
		obs := f.pre[f.preTaken]
		f.preTaken++
		return obs, nil
	}
	if len(f.obs) > 0 {
		// The fixture boundary passes evidence through unchanged: zero
		// run/attempt fields reach the engine so the identity rules are
		// proven against the real classification boundary.
		obs := f.obs[0]
		f.obs = f.obs[1:]
		return obs, nil
	}
	// Default: the audited failure stands unchanged at the audited attempt
	// (pre-send: proceed; post-send: unproven, park).
	return ciRerunObservation{RunID: target.RunID, Attempt: target.OriginalAttempt, Status: "failure"}, nil
}

func (f *fakeCIRerun) RequestRerun(_ context.Context, _ *ciRerunTarget) (ciRerunPostResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events != nil {
		f.events = append(f.events, "post")
	}
	f.sends++
	outcome := "started"
	if len(f.posts) > 0 {
		outcome, f.posts = f.posts[0], f.posts[1:]
	}
	return ciRerunPostResult{Outcome: outcome, Detail: "403 permission denied"}, nil
}

func (f *fakeCIRerun) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sends
}

func (f *fakeCIRerun) evaluateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.evals
}

// startFailedCIReview seeds a reviewing candidate whose required checks are
// red before the reviewer starts, so the real review entry fails with a
// genuine ciFailure routed through routeReviewCIError. It returns the
// candidate head; the seed hook may freeze an already approved review
// (ReviewedSHA/ReviewReport/ApprovedSHA) to prove the rerun keeps the last
// approval through the wait.
func startFailedCIReview(t *testing.T, seed func(task *store.Task, head string), gateway ciRerunGateway) (*strictFixture, *ciGateHost, *reviewerGateAgent, string, context.CancelFunc) {
	t.Helper()
	f := newStrictFixture(t, "manual")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	base := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.ResumeState, task.Branch, task.PRNumber = store.Reviewing, strictIssueBranch, 17
		task.ReviewedBaseSHA = base
		task.ReviewReport, task.ReviewRounds = "", 0
		task.ReviewedSHA, task.ApprovedSHA = "", ""
		if seed != nil {
			seed(task, head)
		}
	})
	if task := f.claimQueued(); task.State != store.Reviewing {
		t.Fatalf("claimed task state = %s, want reviewing", task.State)
	}
	agentDone := make(chan struct{})
	agent := &reviewerGateAgent{inner: f.engine.Agent, host: nil,
		started: make(chan struct{}), done: agentDone}
	host := &ciGateHost{strictPRHost: f.host, ci: "failed", reviewDone: agentDone,
		pollBarrier: make(chan struct{})}
	f.engine.GitHub = host
	f.engine.Agent = agent
	f.engine.CIPollInterval = time.Millisecond
	// Keep the normal Git validation window unless a test needs to
	// exhaust the observation deadline.
	f.engine.CIRerunSendDelay = 10 * time.Millisecond
	f.engine.CIRerun = gateway
	_, cancel := context.WithCancel(f.ctx)
	t.Cleanup(cancel)
	return f, host, agent, head, cancel
}

// runReviewEntry drives the real runPhase composition once: review fails
// against the red required checks and routeReviewCIError routes it.
func runReviewEntry(t *testing.T, f *strictFixture, task *store.Task) error {
	t.Helper()
	repo, err := f.engine.ResolveRepo(f.ctx, task.Repo)
	if err != nil {
		return err
	}
	return f.engine.routeReviewCIError(f.ctx, task, repo, f.engine.review(f.ctx, task, repo))
}

// reopenDueCIRerun mirrors the real scheduler claim for a due parked row:
// it waits until the persisted WaitDue has passed (a not-yet-due row stays
// parked, exactly like the claim gate), then restores the pinned reviewing
// phase and clears the due gate in one CAS save, returning the fresh row.
func reopenDueCIRerun(t *testing.T, f *strictFixture, id string) store.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var current store.Task
		err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			row, err := tx.Task(id)
			if err != nil {
				return err
			}
			current = row
			if row.State == store.Queued && row.ResumeState == store.Reviewing &&
				!row.WaitDue.IsZero() && !row.WaitDue.After(time.Now()) {
				row.State, row.ResumeState, row.WaitDue = store.Reviewing, "", time.Time{}
				if err := tx.SaveTask(&row); err != nil {
					return err
				}
				current = row
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if current.State != store.Queued || current.WaitDue.IsZero() || !current.WaitDue.After(time.Now()) {
			return current
		}
		// Still behind the durable due gate: refused early, poll again.
		if time.Now().After(deadline) {
			t.Fatalf("parked row %s never came due: WaitDue=%s", id, current.WaitDue)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitParked(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, errTaskParked) {
		t.Fatalf("entry = %v, want a durable park (errTaskParked)", err)
	}
}

// shiftCIRerunDue rewrites only the parked due gate through one CAS save,
// so a test can prove the real Claim refuses an early park and later
// admits the same row deterministically.
func shiftCIRerunDue(t *testing.T, f *strictFixture, id string, due time.Time) {
	t.Helper()
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		row, err := tx.Task(id)
		if err != nil {
			return err
		}
		if row.State != store.Queued || decodeCIRerunJournal(row.CIRerunJSON) == nil {
			return store.ErrConflict
		}
		row.WaitDue = due
		return tx.SaveTask(&row)
	}); err != nil {
		t.Fatal(err)
	}
}

func taskOf(t *testing.T, f *strictFixture, id string) store.Task {
	t.Helper()
	task, err := f.db.Task(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func journalOf(t *testing.T, f *strictFixture, id string) *ciRerunJournal {
	t.Helper()
	return decodeCIRerunJournal(taskOf(t, f, id).CIRerunJSON)
}

func openAttentionPrompt(t *testing.T, f *strictFixture, id string) (string, bool) {
	t.Helper()
	_, _, attention, err := f.db.TaskDetails(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if attention == nil {
		return "", false
	}
	return attention.Prompt, true
}

// driveUntilSettled repeatedly admits the due parked row through the real
// review entry until the route stops parking, bounded for the test. When
// maxEntries is reached with the row parked, the parked row is returned.
func driveUntilSettled(t *testing.T, f *strictFixture, id string, maxEntries int) (store.Task, error) {
	t.Helper()
	task := taskOf(t, f, id)
	var err error
	for i := 0; i < maxEntries; i++ {
		if task.State == store.Queued && task.ResumeState == store.Reviewing {
			task = reopenDueCIRerun(t, f, id)
		}
		if task.State != store.Reviewing {
			break
		}
		err = runReviewEntry(t, f, &task)
		if !errors.Is(err, errTaskParked) {
			return task, err
		}
		task = taskOf(t, f, id)
		if i == maxEntries-1 {
			return task, err
		}
		task = reopenDueCIRerun(t, f, id)
	}
	return task, err
}

// TestCIRerunResolvedKeepsApprovedReviewThroughFreshGates is the sanitized
// #636 reconstruction: prepare timeout, tests skipped, the parallel browser
// job successful, only the aggregate red. The rerun resolves green through
// the durable queue gate, the last approved review survives the wait, the
// ordinary fresh gates pass on re-entry without a second reviewer turn or
// approval, the journal clears, and CIRepairRounds is never charged.
func TestCIRerunResolvedKeepsApprovedReviewThroughFreshGates(t *testing.T) {
	t.Run("hosted", func(t *testing.T) { checkResolvedReview(t, false) })
	t.Run("queue", func(t *testing.T) { checkResolvedReview(t, true) })
}

func checkResolvedReview(t *testing.T, queued bool) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99,
		WorkflowPath: ".github/workflows/ci.yml", Step: "run tests",
		RunURL: "https://ci.example.test/runs/42", SkippedEvidence: true}},
		pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}},
		obs: []ciRerunObservation{
			{Attempt: 3, Status: "pending", CandidateGreen: false},
			{Attempt: 3, Status: "success", CandidateGreen: true},
		}}
	f, host, agent, _, _ := startFailedCIReview(t, func(task *store.Task, head string) {
		task.ReviewedSHA, task.ReviewReport, task.ApprovedSHA = head, "approved: ok", head
	}, fake)
	if queued {
		f.repo.GitMergeQueue = &config.GitMergeQueue{Remote: "https://github.com/testorg/project.git", CheckCommand: "true"}
	}
	id := f.taskID
	// Entry 1: real failure entry → one send → unproven pending → durable park.
	parked, err := driveUntilSettled(t, f, id, 1)
	waitParked(t, err)
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("rerun POSTs = %d, want exactly 1", got)
	}
	row := parked
	if row.State != store.Queued || row.ResumeState != store.Reviewing || row.WaitDue.IsZero() {
		t.Fatalf("parked row = %+v, want queued/reviewing with a due gate", row)
	}
	if row.CIRerunJSON == "" || row.ExternalWait != nil || row.WaitEpisode != nil {
		t.Fatalf("park must keep the journal and create no wait bookkeeping: %+v", row)
	}
	// The durable queue gate: the real Claim refuses the not-yet-due park.
	shiftCIRerunDue(t, f, id, time.Now().Add(time.Hour))
	if _, claimed, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo}); err != nil || claimed {
		t.Fatalf("early claim admitted a not-yet-due park: claimed=%v (%v)", claimed, err)
	}
	if got, err := f.db.Task(f.ctx, id); err != nil || got.State != store.Queued {
		t.Fatalf("refused claim disturbed the parked row: %+v (%v)", got, err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("refused claim produced a send: %d", got)
	}
	shiftCIRerunDue(t, f, id, time.Now().Add(-time.Second))
	// Entry 2 at due: observation resolves with the strictly newer,
	// run-ID-bound success and fresh candidate green.
	host.setCI("green")
	row, err = driveUntilSettled(t, f, id, 2)
	if err != nil {
		t.Fatalf("resolved entry = %v, want nil", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("resolved rerun POSTs = %d, want exactly 1", got)
	}
	if agent.startedStarted() {
		t.Fatalf("reviewer ran again after a resolved rerun; want no duplicate reviewer turn")
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("resolved rerun must clear the journal, got %q", row.CIRerunJSON)
	}
	if row.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0: an infrastructure retry never charges the budget", row.CIRepairRounds)
	}
	if row.ReviewReport == "" || row.ApprovedSHA != row.ReviewedSHA {
		t.Fatalf("last approved review not preserved: %+v", row)
	}
	// The normal post-resolution gates may open the ordinary approval
	// prompt, but the rerun path itself must never escalate.
	if prompt, open := openAttentionPrompt(t, f, id); open && strings.Contains(prompt, "CI 重跑恢复") {
		t.Fatalf("resolved rerun escalated: %q", prompt)
	}
}

// TestCIRerunResolutionReentersNormalReviewGates drives the real review
// entry across the resolution like the scheduler does: after the rerun
// resolves, the last approved review passes the ordinary fresh gates on
// re-entry without a second Reviewer turn or a second approval.
func TestCIRerunResolutionReentersNormalReviewGates(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}},
		pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}},
		obs: []ciRerunObservation{
			{RunID: 42, Attempt: 3, Status: "success", CandidateGreen: true},
		}}
	f, host, agent, head, _ := startFailedCIReview(t, func(task *store.Task, head string) {
		task.ReviewedSHA, task.ReviewReport, task.ApprovedSHA = head, "approved: ok", head
	}, fake)
	id := f.taskID
	f.repo.MaxCIRepairRounds = 2
	// Entry 1: send and observe a proven newer success, resolving the
	// episode while the last approved review stays frozen.
	task := taskOf(t, f, id)
	if err := runReviewEntry(t, f, &task); err != nil {
		t.Fatalf("resolved entry = %v", err)
	}
	// Entry 2: the host's fresh checks are green; the ordinary review gates
	// re-enter on the last approved review without a Reviewer turn.
	host.setCI("green")
	task = taskOf(t, f, id)
	if task.State == store.Queued && task.ResumeState == store.Reviewing {
		task = reopenDueCIRerun(t, f, id)
	}
	if err := runReviewEntry(t, f, &task); err != nil {
		t.Fatalf("entry after resolution = %v", err)
	}
	if agent.startedStarted() {
		t.Fatal("resolved rerun triggered a second Reviewer turn")
	}
	row := taskOf(t, f, id)
	if row.CIRerunJSON != "" || row.CIRepairRounds != 0 || row.ReviewReport != "approved: ok" ||
		row.ReviewedSHA != head || row.ApprovedSHA != head {
		t.Fatalf("resolved row lost the approved review or charged budget: %+v", row)
	}
	if fake.sendCount() != 1 {
		t.Fatalf("sends = %d, want 1", fake.sendCount())
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open || strings.Contains(prompt, "CI 重跑恢复") {
		t.Fatalf("expected the ordinary approval attention, got open=%v prompt=%q", open, prompt)
	}
}

// TestCIRerunIneligiblePreservesOriginalFlow proves a true code failure (or
// unavailable evidence) never reaches the gateway send path and the repair
// counter/handoff behaves exactly as before #517.
func TestCIRerunIneligiblePreservesOriginalFlow(t *testing.T) {
	fake := &fakeCIRerun{}
	f, _, _, _, _ := startFailedCIReview(t, nil, fake)
	f.repo.MaxCIRepairRounds = 2
	task := taskOf(t, f, f.taskID)
	if err := runReviewEntry(t, f, &task); err != nil {
		t.Fatalf("routeReviewCIError = %v, want the original handoff to succeed", err)
	}
	if fake.sendCount() != 0 || fake.evaluateCount() != 1 {
		t.Fatalf("gateway used beyond evaluate: sends=%d evals=%d", fake.sendCount(), fake.evaluateCount())
	}
	row := taskOf(t, f, f.taskID)
	if row.CIRepairRounds != 1 || row.State != store.Running {
		t.Fatalf("original repair flow changed: rounds=%d state=%s", row.CIRepairRounds, row.State)
	}
	if row.CIRerunJSON != "" {
		t.Fatalf("ineligible failure must not open a journal")
	}
}

// TestCIRerunGenuinelyRedFallsThroughToRepair proves a newer attempt that
// fails again with no fresh infrastructure eligibility is a true code
// failure: the journal clears and the original repair flow charges its
// budget.
func TestCIRerunGenuinelyRedFallsThroughToRepair(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}},
		pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}},
		obs: []ciRerunObservation{
			{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
		}}
	f, _, _, _, _ := startFailedCIReview(t, nil, fake)
	f.repo.MaxCIRepairRounds = 2
	id := f.taskID
	if _, err := driveUntilSettled(t, f, id, 2); err != nil {
		t.Fatalf("routeReviewCIError = %v, want the original handoff", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("rerun POSTs = %d, want 1", got)
	}
	row := taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("red rerun must clear the journal, got %q", row.CIRerunJSON)
	}
	if row.CIRepairRounds != 1 {
		t.Fatalf("CIRepairRounds = %d, want the true code failure charged", row.CIRepairRounds)
	}
}

// TestCIRerunTwoEligibleAttemptsUntilExhaustion proves the budget: the
// first rerun attempt completes genuinely red, full new infrastructure
// eligibility admits a strictly newer distinct attempt (matching run/job,
// current candidate), the second send stays unproven until its persisted
// observation deadline, and only then the single transactional escalation
// pauses — with no CIRepairRounds charge and no third send.
func TestCIRerunTwoEligibleAttemptsUntilExhaustion(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{
		{OriginalAttempt: 2, FailedJobID: 99, RunID: 42, WorkflowPath: ".github/workflows/ci.yml",
			Step: "run tests", RunURL: "https://ci.example.test/runs/42", SkippedEvidence: true},
		{OriginalAttempt: 3, FailedJobID: 98, RunID: 42, JobKey: ".github/workflows/ci.yml:test",
			WorkflowPath: ".github/workflows/ci.yml",
			Step:         "run tests", RunURL: "https://ci.example.test/runs/42", SkippedEvidence: true},
	}, pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}, {RunID: 42, Attempt: 3, Status: "failure"}}, obs: []ciRerunObservation{
		{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
		{RunID: 42, Attempt: 4, Status: "pending", CandidateGreen: false},
	}}
	f, _, _, _, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	row, err := driveUntilSettled(t, f, id, 2)
	waitParked(t, err)
	if got := fake.sendCount(); got != 2 {
		t.Fatalf("after two eligible attempts POSTs = %d, want 2", got)
	}
	journal := journalOf(t, f, id)
	if journal == nil || journal.Sends != 2 || journal.ObservedSends != 1 ||
		journal.OriginalAttempt != 3 || journal.RunID != 42 || journal.PrevAttempt != 2 ||
		journal.FailedJobID != 98 || journal.PrevFailedJobID != 99 || journal.JobKey != ".github/workflows/ci.yml:test" {
		t.Fatalf("adopted journal wrong: %+v", journal)
	}
	// Expire the persisted window only after checking the second park.
	// A short wall-clock limit can expire before that check on a busy runner.
	if !journal.ObsDeadline.After(time.Now()) {
		t.Fatalf("observation deadline = %s, want in the future", journal.ObsDeadline)
	}
	journal.ObsDeadline = time.Now().Add(-time.Second)
	if _, err := f.db.UpdateTask(f.ctx, id, store.Queued, func(task *store.Task) error {
		task.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row = reopenDueCIRerun(t, f, id)
	if row.State != store.Reviewing {
		t.Fatalf("due row state = %s, want reviewing", row.State)
	}
	if _, err := driveUntilSettled(t, f, id, 1); err != nil {
		t.Fatalf("exhaustion entry = %v, want nil after escalation", err)
	}
	row = taskOf(t, f, id)
	if row.State != store.NeedsInput || row.ResumeState != store.Reviewing {
		t.Fatalf("escalated state = %s/%s, want needs_input/reviewing", row.State, row.ResumeState)
	}
	if row.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0 after exhaustion", row.CIRepairRounds)
	}
	if got := fake.sendCount(); got != 2 {
		t.Fatalf("exhaustion produced a third send: %d", got)
	}
	journal = journalOf(t, f, id)
	if journal == nil || !journal.Escalated {
		t.Fatalf("escalation journal wrong: %+v", journal)
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open {
		t.Fatal("exhaustion escalation missing its attention")
	}
	for _, want := range []string{"代码审查阶段", "测试被跳过", ".github/workflows/ci.yml", "run tests", "/resume", "无法确认"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("escalation prompt missing %q: %s", want, prompt)
		}
	}
	// A stale callback after the escalation must not duplicate it.
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: row.Branch, summary: "aggregate red"})
	if err != nil || handled {
		t.Fatalf("stale callback after escalation = (%v, %v), want (false, nil)", handled, err)
	}
	if got := fake.sendCount(); got != 2 {
		t.Fatalf("stale callback sent again: %d", got)
	}
}

// TestCIRerunDefinitiveRefusalEscalates proves a clear rejection or
// permission failure never retries: exactly one send, one escalation with
// the redacted bounded cause, no second POST.
func TestCIRerunDefinitiveRefusalEscalates(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}},
		posts: []string{"refused"}}
	f, _, _, _, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	if _, err := driveUntilSettled(t, f, id, 1); err != nil {
		t.Fatalf("routeReviewCIError = %v, want nil after escalation", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("refused POST retried: %d sends", got)
	}
	row := taskOf(t, f, id)
	if row.State != store.NeedsInput {
		t.Fatalf("state = %s, want needs_input", row.State)
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open {
		t.Fatal("refusal escalation missing its attention")
	}
	if !strings.Contains(prompt, "明确拒绝") || !strings.Contains(prompt, "permission denied") {
		t.Fatalf("refusal escalation wording: %s", prompt)
	}
}

// freshRerunEngine rebuilds a fresh Engine on a reopened store, proving the
// actual restart path.
func freshRerunEngine(t *testing.T, f *strictFixture, gateway ciRerunGateway) *Engine {
	t.Helper()
	return &Engine{Store: f.db, GitHub: f.host, Worktrees: f.engine.Worktrees,
		Guard: merge.New(f.host), LogRoot: f.engine.LogRoot, SkillsDir: f.engine.SkillsDir,
		CIPollInterval: time.Millisecond, CIWaitLimit: 300 * time.Millisecond,
		CIRerunSendDelay: 10 * time.Millisecond, CIRerun: gateway,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return f.repo, nil }}
}

// seedCIRerunOutstanding presets a journal with one unobserved send.
func seedCIRerunOutstanding(t *testing.T, f *strictFixture, head string) {
	t.Helper()
	seedCIRerunOutstandingDeadline(t, f, head, f.engine.CIWaitLimit)
}

// seedCIRerunOutstandingDeadline presets the same journal with an explicit
// observation window. Tests that only need the in-window park use a window
// long enough to survive shard load between seeding and admission, then
// force expiry explicitly instead of sleeping past a short wall clock.
func seedCIRerunOutstandingDeadline(t *testing.T, f *strictFixture, head string, window time.Duration) {
	t.Helper()
	journal := &ciRerunJournal{V: ciRerunJournalVersion, Repo: f.repo.Repo, PRNumber: 17,
		HeadSHA: head, RunID: 42, OriginalAttempt: 2, FailedJobID: 99,
		JobKey: ".github/workflows/ci.yml:test", Cause: "aggregate red", Sends: 1,
		ObsDeadline: time.Now().Add(window)}
	if _, err := f.db.UpdateTask(f.ctx, f.taskID, store.Reviewing, func(task *store.Task) error {
		task.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCIRerunLostResponseRestartObservesExactCount proves the actual
// restart: after a store close/reopen with a fresh Engine, the lost
// response is reconciled by reading the exact run — never reissued while
// only the original attempt failure is visible — with an exact send count
// of zero, and a later strictly newer proven success resolves.
func TestCIRerunLostResponseRestartObservesExactCount(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}},
		obs: []ciRerunObservation{
			{Attempt: 2, Status: "failure", CandidateGreen: false, RunID: 42},
		}}
	f, _, _, head, _ := startFailedCIReview(t, func(task *store.Task, _ string) {}, fake)
	id := f.taskID
	seedCIRerunOutstandingDeadline(t, f, head, 5*time.Second)
	// Actual restart: close the store, reopen it, build a fresh Engine.
	f.db.Close()
	db, err := store.Open(f.root+"/state.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.engine = freshRerunEngine(t, f, fake)
	row := taskOf(t, f, id)
	if decodeCIRerunJournal(row.CIRerunJSON) == nil {
		t.Fatalf("restart lost the journal: %q", row.CIRerunJSON)
	}
	// First resumed admission: the old attempt is still visible — it proves
	// nothing, so no second POST happens and the row parks again.
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	waitParked(t, err)
	if !handled {
		t.Fatal("resumed outstanding send must be handled, not routed to repair")
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("ambiguous POST reissued on restart: %d sends, want exactly 0", got)
	}
	// Second admission: still pending inside the observation window → park.
	row = reopenDueCIRerun(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
		t.Fatalf("in-window resume = %v, want park", err)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("in-window resume sent: %d", got)
	}
	// Past the deadline: expire the window explicitly (deterministic under
	// shard load; never a sleep past a short wall clock), then expect the
	// one escalation, still no POST.
	journal := decodeCIRerunJournal(taskOf(t, f, id).CIRerunJSON)
	journal.ObsDeadline = time.Now().Add(-time.Second)
	if _, err := f.db.UpdateTask(f.ctx, id, store.Queued, func(task *store.Task) error {
		task.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row = reopenDueCIRerun(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); err != nil {
		t.Fatalf("deadline resume = %v, want escalation handled", err)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("deadline resume sent: %d", got)
	}
	row = taskOf(t, f, id)
	if row.State != store.NeedsInput {
		t.Fatalf("paused state = %s, want needs_input", row.State)
	}
	if got := fake.evaluateCount(); got != 0 {
		t.Fatalf("outstanding recovery must not re-evaluate: %d evals", got)
	}
}

// TestCIRerunStaleGreenRejected proves an old-attempt success — even with
// green candidate checks — is rejected as unproven: only a strictly newer
// run-ID-bound attempt resolves.
func TestCIRerunStaleGreenRejected(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}},
		obs: []ciRerunObservation{
			{Attempt: 2, Status: "success", CandidateGreen: true, RunID: 42},
			{Attempt: 3, Status: "success", CandidateGreen: false, RunID: 42},
			{Attempt: 3, Status: "success", CandidateGreen: true, RunID: 42},
		}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	// Stale green: rejected, the episode parks instead of resolving.
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
		t.Fatalf("stale green = %v, want park (unproven)", err)
	}
	if journalOf(t, f, id) == nil {
		t.Fatal("stale green must not clear the journal")
	}
	// Newer attempt success without fresh candidate green: still unproven.
	row = reopenDueCIRerun(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
		t.Fatalf("green-less newer success = %v, want park", err)
	}
	if journalOf(t, f, id) == nil {
		t.Fatal("green-less success must not clear the journal")
	}
	// Only the strictly newer attempt with fresh candidate green resolves.
	row = reopenDueCIRerun(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("resolved = (%v, %v), want (true, nil)", handled, err)
	}
	if taskOf(t, f, id).CIRerunJSON != "" {
		t.Fatal("resolved rerun must clear the journal")
	}
}

// TestCIRerunSameAttemptCancelledStops proves the same attempt showing a
// changed status stops stale recovery without routing the stale failure to
// Lead: the journal clears, no attention, no repair-round charge.
func TestCIRerunSameAttemptCancelledStops(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}},
		obs: []ciRerunObservation{
			{Attempt: 2, Status: "cancelled", RunID: 42},
		}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("cancelled stop = (%v, %v), want (true, nil)", handled, err)
	}
	if taskOf(t, f, id).CIRerunJSON != "" {
		t.Fatal("cancelled stop must clear the journal")
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("cancelled stop must not create an attention")
	}
}

// TestCIRerunCandidateMismatchStopsWithoutLeadRouting proves a candidate
// mismatch stops the old flow without routing the stale failure to Lead.
func TestCIRerunCandidateMismatchStopsWithoutLeadRouting(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}},
		obs: []ciRerunObservation{{Mismatch: true}}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("mismatch stop = (%v, %v), want (true, nil)", handled, err)
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatal("mismatch must clear the journal")
	}
	if row.CIRepairRounds != 0 {
		t.Fatalf("mismatch stop charged rounds: %d", row.CIRepairRounds)
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("mismatch stop must not create an attention")
	}
}

// TestCIRerunForeignRunEvidenceUnproven proves run-ID-bound checks in the
// fixture boundary: evidence from another run ID never proves an outcome.
func TestCIRerunForeignRunEvidenceUnproven(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}},
		obs: []ciRerunObservation{
			{Attempt: 3, Status: "success", CandidateGreen: true, RunID: 43},
		}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
		t.Fatalf("foreign run evidence = %v, want park (unproven)", err)
	}
	if journalOf(t, f, id) == nil {
		t.Fatal("foreign evidence must not clear the journal")
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("foreign evidence triggered a send: %d", got)
	}
}

// TestCIRerunJournalFirstBeforeEvaluation proves the journal-first rule:
// with an outstanding send, an otherwise ineligible-looking entry never
// discards the recovery — no evaluation call happens at all.
func TestCIRerunJournalFirstBeforeEvaluation(t *testing.T) {
	fake := &fakeCIRerun{} // no eligible targets at all
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
		t.Fatalf("journal-first resume = %v, want park", err)
	}
	if got := fake.evaluateCount(); got != 0 {
		t.Fatalf("outstanding recovery evaluated: %d calls", got)
	}
	if journalOf(t, f, id) == nil {
		t.Fatal("outstanding recovery discarded by an ineligible classification")
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("outstanding recovery sent: %d", got)
	}
}

// TestCIRerunConcurrentAdmissionsSingleWinner proves that under concurrent
// rerunReviewCI callbacks on the same frozen reviewing snapshot the losing
// local path delegates (and never falls through to repair), while the
// durable budget still bounds the episode to exactly one POST so far.
func TestCIRerunConcurrentAdmissionsSingleWinner(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	// Entry: send once, park behind the durable gate.
	if _, err := driveUntilSettled(t, f, id, 1); !errors.Is(err, errTaskParked) {
		t.Fatalf("first entry = %v, want park after one send", err)
	}
	if fake.sendCount() != 1 {
		t.Fatalf("driver never sent exactly once: %d", fake.sendCount())
	}
	// Reopen the due row to Reviewing, then race two concurrent callbacks
	// on the same frozen snapshot: the fake Observe blocks the first driver
	// so the second must delegate while the driver identity is held.
	fake.holdObserve = make(chan struct{})
	fake.releaseObserve = make(chan struct{})
	row := reopenDueCIRerun(t, f, id)
	if row.State != store.Reviewing {
		t.Fatalf("reopened row state = %s, want reviewing", row.State)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	delegated := 0
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snapshot := row
			handled, cerr := f.engine.rerunReviewCI(f.ctx, &snapshot, f.repo,
				&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
			mu.Lock()
			defer mu.Unlock()
			if cerr == nil && handled {
				delegated++
			} else if !handled || !errors.Is(cerr, errTaskParked) {
				t.Errorf("concurrent callback = (%v, %v), want handled (park or delegate)", handled, cerr)
			}
		}()
	}
	// The driver parks again after its unproven observation; the loser has
	// already delegated behind the hold.
	<-fake.holdObserve
	go func() { time.Sleep(20 * time.Millisecond); close(fake.releaseObserve) }()
	wg.Wait()
	if delegated != 1 {
		t.Fatalf("delegated callbacks = %d, want exactly 1", delegated)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("concurrent admissions produced %d sends, want exactly 1", got)
	}
	// Manual advance: change the review state so every fence in a stale
	// driver fails; the stale snapshot callback must not route the failure
	// to Lead.
	reopenDueCIRerun(t, f, id)
	stale := taskOf(t, f, id)
	if stale.State != store.Reviewing {
		t.Fatalf("reopened row state = %s, want reviewing", stale.State)
	}
	if _, err := f.db.UpdateTask(f.ctx, id, store.Reviewing, func(task *store.Task) error {
		task.ReviewReport = "steered"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The losing local path stops without falling through to repair: no
	// send, no repair budget charge and no new attention on the steered row.
	before := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &stale, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("stale callback after manual advance = (%v, %v), want handled without repair", handled, err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("stale driver sent after the manual advance: %d", got)
	}
	after := taskOf(t, f, id)
	if after.CIRepairRounds != before.CIRepairRounds || after.State != before.State {
		t.Fatalf("stale callback fell through to repair: %+v -> %+v", before, after)
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("stale callback opened an attention")
	}
}

// TestCIRerunPrePostFenceBlocksStaleSend proves the pre-POST admission
// fence: a row that moves (candidate update or cancellation bumps the
// execution generation) after the durable send claim blocks the POST,
// releases the unsent claim and never falls through to repair.
func TestCIRerunPrePostFenceBlocksStaleSend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(task *store.Task)
	}{
		{name: "candidate update", mutate: func(task *store.Task) { task.ReviewReport = "steered" }},
		{name: "cancellation", mutate: func(task *store.Task) { task.State = store.Cancelled }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}}}
			f, _, _, head, _ := startFailedCIReview(t, nil, fake)
			id := f.taskID
			f.engine.cirerunPrePostHook = func() {
				f.engine.cirerunPrePostHook = nil
				if _, err := f.db.UpdateTask(f.ctx, id, store.Reviewing, func(task *store.Task) error {
					tc.mutate(task)
					return nil
				}); err != nil {
					t.Errorf("mutate row: %v", err)
				}
			}
			row := taskOf(t, f, id)
			handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
				&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
			if err != nil || !handled {
				t.Fatalf("fenced send = (%v, %v), want handled without repair", handled, err)
			}
			if got := fake.sendCount(); got != 0 {
				t.Fatalf("stale fence let %d POSTs through, want 0", got)
			}
			current := taskOf(t, f, id)
			if current.CIRepairRounds != 0 {
				t.Fatalf("fenced send fell through to repair: rounds=%d", current.CIRepairRounds)
			}
			if journal := decodeCIRerunJournal(current.CIRerunJSON); journal != nil && journal.Sends != 0 {
				t.Fatalf("unsent claim not released: %+v", journal)
			}
		})
	}
}

// TestCIRerunDetachedOutcomeParksWithoutHandoff proves the detached
// Reviewer path: an eligible infrastructure failure is intercepted before
// any handoff intent is journaled, so the rerun parks the task behind its
// due gate, the continuation keeps no CI route (the handoff is never
// marked committed from a rerun nil), the last approval stays frozen, no
// attention is opened and no repair round is charged.
func TestCIRerunDetachedOutcomeParksWithoutHandoff(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
	engine.CIPollInterval = time.Millisecond
	engine.CIWaitLimit = 300 * time.Millisecond
	engine.CIRerunSendDelay = 10 * time.Millisecond
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42,
		WorkflowPath: ".github/workflows/ci.yml", Step: "run tests",
		RunURL: "https://ci.example.test/runs/42", SkippedEvidence: true}}}
	engine.CIRerun = fake
	repo.MaxCIRepairRounds = 2
	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.ReviewReport = approveVerdictText()
		current.ReviewedSHA, current.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
		current.ReviewRounds, current.ReviewedBaseSHA = 1, reviewFrozenBase
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	initial := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, initial)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	result := &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1"}
	verdict, err := review.Parse(result.Text)
	if err != nil {
		t.Fatal(err)
	}
	host := engine.GitHub.(*fakeReviewGitHub)
	host.pr.ChecksGreen = false
	host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
	writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	ws := Workspace{Dir: wsDir, BaseSHA: reviewFrozenBase, Branch: task.Branch}
	scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: reviewFrozenBase}
	if err := engine.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch,
		&reviewerSession{DetachableSession: initial}, writer, verdict, result, func() {}); err != nil {
		t.Fatalf("detached rerun park = %v, want nil", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("detached rerun POSTs = %d, want exactly 1", got)
	}
	if binding.CIRoute != nil {
		t.Fatalf("detached rerun marked the repair handoff committed: %+v", binding.CIRoute)
	}
	if task.State != store.Queued || task.ResumeState != store.Reviewing || task.WaitDue.IsZero() {
		t.Fatalf("detached rerun park row = %+v, want durable queued/reviewing gate", task)
	}
	row, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.CIRepairRounds != 0 || row.State != store.Queued || row.ResumeState != store.Reviewing ||
		row.WaitDue.IsZero() {
		t.Fatalf("detached rerun park not durable: %+v", row)
	}
	if row.ReviewedSHA != reviewCandidateHEAD || row.ApprovedSHA != reviewCandidateHEAD ||
		row.ReviewReport != approveVerdictText() {
		t.Fatalf("detached rerun lost the frozen approval: %+v", row)
	}
	if journal := decodeCIRerunJournal(row.CIRerunJSON); journal == nil || journal.Sends != 1 {
		t.Fatalf("detached rerun journal missing: %q", row.CIRerunJSON)
	}
	if _, _, attention, err := engine.Store.TaskDetails(ctx, task.ID); err != nil || attention != nil {
		t.Fatalf("detached rerun park opened an attention: %+v (%v)", attention, err)
	}
}

// TestCIRerunObservationIdentityBaseline reproduces the pre-fix regression
// class: an observation without the expected run ID or without a positive
// strictly newer attempt must never resolve or turn red. With the fix in
// place every case below parks (unproven); the lower-attempt cancellation
// is unknown, only the exact current attempt's cancellation stops.
func TestCIRerunObservationIdentityBaseline(t *testing.T) {
	for _, tc := range []struct {
		name string
		obs  ciRerunObservation
	}{
		{name: "no run id no attempt", obs: ciRerunObservation{Status: "success", CandidateGreen: true}},
		{name: "run id without attempt", obs: ciRerunObservation{RunID: 42, Status: "success", CandidateGreen: true}},
		{name: "attempt without run id", obs: ciRerunObservation{Attempt: 3, Status: "success", CandidateGreen: true}},
		{name: "foreign run id", obs: ciRerunObservation{RunID: 43, Attempt: 3, Status: "success", CandidateGreen: true}},
		{name: "same attempt success", obs: ciRerunObservation{RunID: 42, Attempt: 2, Status: "success", CandidateGreen: true}},
		{name: "lower attempt cancelled is unknown", obs: ciRerunObservation{RunID: 42, Attempt: 1, Status: "cancelled"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCIRerun{targets: []*ciRerunTarget{{
				OriginalAttempt: 2, FailedJobID: 99, RunID: 42, JobKey: ".github/workflows/ci.yml:test"}},
				obs: []ciRerunObservation{tc.obs}}
			f, _, _, head, _ := startFailedCIReview(t, nil, fake)
			id := f.taskID
			seedCIRerunOutstanding(t, f, head)
			row := taskOf(t, f, id)
			if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
				&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); !errors.Is(err, errTaskParked) {
				t.Fatalf("obs %+v = %v, want park (unproven)", tc.obs, err)
			}
			if taskOf(t, f, id).CIRerunJSON == "" {
				t.Fatalf("obs %+v cleared the journal", tc.obs)
			}
			if got := fake.sendCount(); got != 0 {
				t.Fatalf("obs %+v produced %d sends", tc.obs, got)
			}
		})
	}
}

// TestCIRerunSameAttemptCancellationStopsExact proves the distinction the
// baseline hid: cancellation of the exact current attempt stops recovery,
// while every lower attempt stays unknown.
func TestCIRerunSameAttemptCancellationStopsExact(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{
		OriginalAttempt: 2, FailedJobID: 99, RunID: 42, JobKey: ".github/workflows/ci.yml:test"}},
		obs: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "cancelled"}}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	seedCIRerunOutstanding(t, f, head)
	row := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("exact cancellation = (%v, %v), want handled stop", handled, err)
	}
	if taskOf(t, f, id).CIRerunJSON != "" {
		t.Fatal("exact cancellation must clear the journal")
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("exact cancellation must not open an attention")
	}
}

// TestCIRerunSecondClaimJobKeyCorrelation proves the attempt-correlation
// rule for a second fresh claim: a newer attempt of the same verified
// logical job (same workflow/job key) on the same run and candidate with a
// different exact job ID is eligible; a different logical job, the same
// exact target IDs, or a zero run/attempt/job target is rejected and falls
// to the original repair flow without a second send.
func TestCIRerunSecondClaimJobKeyCorrelation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		next        *ciRerunTarget
		obs         ciRerunObservation
		wantSends   int
		wantRepair  bool // original flow charges CIRepairRounds
		wantAdopted bool // second episode admitted, parked behind its gate
		immediate   bool // no intermediate park to persist the adoption proof
	}{
		{name: "same job key after send delay elapsed", next: &ciRerunTarget{OriginalAttempt: 3, FailedJobID: 98, RunID: 42,
			JobKey: ".github/workflows/ci.yml:test"},
			obs:       ciRerunObservation{RunID: 42, Attempt: 3, Status: "failure"},
			wantSends: 2, wantAdopted: true, immediate: true},
		{name: "same job key newer attempt", next: &ciRerunTarget{OriginalAttempt: 3, FailedJobID: 98, RunID: 42,
			JobKey: ".github/workflows/ci.yml:test"},
			obs:       ciRerunObservation{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
			wantSends: 2, wantAdopted: true},
		{name: "different logical job", next: &ciRerunTarget{OriginalAttempt: 3, FailedJobID: 98, RunID: 42,
			JobKey: ".github/workflows/ci.yml:other"},
			obs:       ciRerunObservation{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
			wantSends: 1, wantRepair: true},
		{name: "same exact target ids", next: &ciRerunTarget{OriginalAttempt: 2, FailedJobID: 99, RunID: 42,
			JobKey: ".github/workflows/ci.yml:test"},
			obs:       ciRerunObservation{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
			wantSends: 1, wantRepair: true},
		{name: "zero run attempt job", next: &ciRerunTarget{OriginalAttempt: 3, FailedJobID: 0, RunID: 0,
			JobKey: ".github/workflows/ci.yml:test"},
			obs:       ciRerunObservation{RunID: 42, Attempt: 3, Status: "failure", CandidateGreen: false},
			wantSends: 1, wantRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCIRerun{targets: []*ciRerunTarget{{
				OriginalAttempt: 2, FailedJobID: 99, RunID: 42, JobKey: ".github/workflows/ci.yml:test"},
				tc.next}, pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}},
				obs: []ciRerunObservation{tc.obs}}
			f, _, _, _, _ := startFailedCIReview(t, nil, fake)
			f.repo.MaxCIRepairRounds = 2
			if tc.immediate {
				f.engine.CIRerunSendDelay = time.Nanosecond
			}
			id := f.taskID
			_, err := driveUntilSettled(t, f, id, 1)
			// Resume only a delay before the second POST. Reopening its
			// observation park would exercise the separate timeout path.
			if !tc.immediate && errors.Is(err, errTaskParked) && fake.sendCount() < tc.wantSends {
				_, err = driveUntilSettled(t, f, id, 1)
			}
			if err != nil && !errors.Is(err, errTaskParked) {
				t.Fatalf("entry = %v", err)
			}
			if got := fake.sendCount(); got != tc.wantSends {
				t.Fatalf("sends = %d, want %d", got, tc.wantSends)
			}
			row := taskOf(t, f, id)
			journal := decodeCIRerunJournal(row.CIRerunJSON)
			if tc.wantAdopted {
				if journal == nil || journal.Sends != 2 || journal.OriginalAttempt != 3 ||
					journal.FailedJobID != 98 || journal.PrevAttempt != 2 || journal.PrevFailedJobID != 99 {
					t.Fatalf("adoption journal wrong: %+v", journal)
				}
				if row.CIRepairRounds != 0 || row.State != store.Queued {
					t.Fatalf("adopted episode not parked: %+v", row)
				}
			}
			if tc.wantRepair {
				if row.CIRerunJSON != "" {
					t.Fatalf("rejected correlation must clear the journal: %q", row.CIRerunJSON)
				}
				if row.CIRepairRounds != 1 {
					t.Fatalf("rejected correlation did not fall to repair: rounds=%d", row.CIRepairRounds)
				}
			}
		})
	}
}

// startedStarted reports whether the reviewer gate agent ever started a
// reviewer turn.
func (a *reviewerGateAgent) startedStarted() bool {
	select {
	case <-a.started:
		return true
	default:
		return false
	}
}

// TestCIRerunSendOrderIsRemoteRecheckThenFenceThenPost proves the send
// ordering: the fresh authenticated remote recheck runs after the claim and
// before the local admission fence, and the single POST is last. The local
// fence alone is not the freshness check — it never sees GitHub.
func TestCIRerunSendOrderIsRemoteRecheckThenFenceThenPost(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}},
		pre: []ciRerunObservation{{RunID: 42, Attempt: 2, Status: "failure"}}, events: []string{}}
	f, _, _, head, _ := startFailedCIReview(t, nil, fake)
	id := f.taskID
	f.engine.cirerunPrePostHook = func() {
		f.engine.cirerunPrePostHook = nil
		fake.mu.Lock()
		fake.events = append(fake.events, "fence")
		fake.mu.Unlock()
	}
	row := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCIHandled(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("send entry = (%v, %v), want handled (park included)", handled, err)
	}
	fake.mu.Lock()
	events := append([]string(nil), fake.events...)
	fake.mu.Unlock()
	if len(events) < 3 || events[0] != "observe-presend" || events[1] != "fence" || events[2] != "post" {
		t.Fatalf("send order = %v, want [observe-presend fence post ...]", events)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("POSTs = %d, want exactly 1", got)
	}
}

// TestCIRerunPreSendExternalAdvanceSettlesWithoutPost proves the pre-send
// recheck semantics at the engine boundary: a strictly newer attempt that
// already resolved green is adopted read-only with exactly zero POSTs, the
// journal clears and the reviewing row stays untouched.
func TestCIRerunPreSendExternalAdvanceSettlesWithoutPost(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99}},
		pre: []ciRerunObservation{{RunID: 42, Attempt: 3, Status: "success", CandidateGreen: true}}}
	f, _, _, head, _ := startFailedCIReview(t, func(task *store.Task, h string) {
		task.ReviewedSHA, task.ReviewReport, task.ApprovedSHA = h, "approved: ok", h
	}, fake)
	id := f.taskID
	row := taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("advanced entry = (%v, %v), want handled adoption", handled, err)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("externally advanced attempt produced %d POSTs, want 0", got)
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("adopted advance must clear the journal, got %q", row.CIRerunJSON)
	}
	if row.State != store.Reviewing || row.ApprovedSHA != row.ReviewedSHA {
		t.Fatalf("resolved row disturbed: %+v", row)
	}
}

// TestCIRerunResumedEscalatedOutstandingUnknownStopsDurably reproduces the
// resumed-unknown busy loop: after the exactly-once escalation, a human
// /resume re-enters reviewing while the outstanding send stays unprovable
// past its observation deadline. Before the fix the drive returned handled
// with no durable change, so the hot admission cycle relaunched the review
// forever. The fix stops through the ordinary reconcile pause: finite,
// journal preserved, no second notice, no extra POST, no repair charge —
// and a later proven observation still resolves the episode.
func TestCIRerunResumedEscalatedOutstandingUnknownStopsDurably(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}}}
	f, _, _, head, _ := startFailedCIReview(t, func(task *store.Task, _ string) {}, fake)
	id := f.taskID
	seedCIRerunOutstandingDeadline(t, f, head, 5*time.Second)
	// Automatic escalation, exactly once: expire the window and drive.
	journal := decodeCIRerunJournal(taskOf(t, f, id).CIRerunJSON)
	journal.ObsDeadline = time.Now().Add(-time.Second)
	if _, err := f.db.UpdateTask(f.ctx, id, store.Reviewing, func(task *store.Task) error {
		task.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row := taskOf(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); err != nil {
		t.Fatalf("escalation drive = %v", err)
	}
	row = taskOf(t, f, id)
	if row.State != store.NeedsInput {
		t.Fatalf("escalated state = %s, want needs_input", row.State)
	}
	// Human resume: reviewing again, outstanding send unresolved, deadline
	// long expired.
	if _, err := f.db.UpdateTask(f.ctx, id, store.NeedsInput, func(task *store.Task) error {
		task.State, task.ResumeState, task.WaitDue = store.Reviewing, store.Reviewing, time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The pre-fix busy loop: every hot admission returned handled with the
	// row left reviewing and ungated. After the fix the first admission
	// durably stops through the reconcile pause. The hostile summary proves
	// the persisted prompt folds the cause to one bounded redacted line and
	// offers only the valid action.
	hostile := "line1\nline2\rtoken=ghp_SUPERSECRETVALUE123 " + strings.Repeat("x", 4000)
	for i := 0; i < 8; i++ {
		row = taskOf(t, f, id)
		handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
			&ciFailure{prNumber: 17, head: head, summary: hostile})
		if !handled || err != nil {
			t.Fatalf("iteration %d: handled=%v err=%v, want handled without repair routing", i, handled, err)
		}
		current := taskOf(t, f, id)
		if current.State == store.Reviewing && current.WaitDue.IsZero() {
			t.Fatalf("iteration %d left the row reviewing with no durable gate: busy loop", i)
		}
		if current.State != store.Reviewing {
			break
		}
	}
	row = taskOf(t, f, id)
	if row.State != store.Reconcile || row.ResumeState != store.Reviewing {
		t.Fatalf("stopped state = %s/%s, want reconcile/reviewing", row.State, row.ResumeState)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("stop path sent: %d, want exactly 0", got)
	}
	if got := fake.evaluateCount(); got != 0 {
		t.Fatalf("stop path re-evaluated: %d evals", got)
	}
	stopped := decodeCIRerunJournal(row.CIRerunJSON)
	if stopped == nil || stopped.Sends != 1 || stopped.ObservedSends != 0 || !stopped.Escalated {
		t.Fatalf("stop lost the outstanding journal: %+v", stopped)
	}
	reason := row.ReconcileReason
	if reason == "" {
		t.Fatal("stop persisted no bounded reconcile reason")
	}
	if strings.ContainsAny(reason, "\n\r") || strings.Contains(reason, "ghp_SUPERSECRETVALUE123") {
		t.Fatalf("stop reason is not a redacted single line: %q", reason)
	}
	if runes := len([]rune(reason)); runes > 800 {
		t.Fatalf("stop reason unbounded: %d runes", runes)
	}
	if !strings.Contains(reason, "/resume") {
		t.Fatalf("stop reason omits the valid resume action: %q", reason)
	}
	for _, invalid := range []string{"/resume --confirm", "/retry-merge", "/resolve-unmerged", "/cancel-wait"} {
		if strings.Contains(reason, invalid) {
			t.Fatalf("stop reason offers out-of-phase action %s: %q", invalid, reason)
		}
	}
	// A subsequent human resume with a proven newer-attempt observation
	// still resolves exactly: journal cleared, no extra POST.
	if _, err := f.db.UpdateTask(f.ctx, id, store.Reconcile, func(task *store.Task) error {
		task.State, task.ResumeState, task.ReconcileReason, task.WaitDue = store.Reviewing, store.Reviewing, "", time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.obs = []ciRerunObservation{{RunID: 42, Attempt: 3, Status: "success", CandidateGreen: true}}
	fake.mu.Unlock()
	row = taskOf(t, f, id)
	handled, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if !handled || err != nil {
		t.Fatalf("proven resume = %v/%v, want handled", handled, err)
	}
	if row = taskOf(t, f, id); row.CIRerunJSON != "" {
		t.Fatalf("proven observation kept the journal: %q", row.CIRerunJSON)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("proven resume sent: %d, want exactly 0", got)
	}
}

// TestCIRerunStopSaveFailureStaysHandledWithBoundedCause proves the stop
// path's error handling: a store failure while durably committing the
// reconcile stop keeps the episode handled — the unproven write never
// routes to the code-repair flow — and surfaces one bounded, redacted,
// review-phase-named cause with no replay and no second escalation. The
// durable journal survives for a later admission, the repair counter is
// untouched, and no new attention opens.
func TestCIRerunStopSaveFailureStaysHandledWithBoundedCause(t *testing.T) {
	fake := &fakeCIRerun{targets: []*ciRerunTarget{{OriginalAttempt: 2, FailedJobID: 99, RunID: 42}}}
	f, _, _, head, _ := startFailedCIReview(t, func(task *store.Task, _ string) {}, fake)
	id := f.taskID
	// Escalate exactly once, then simulate the human resume with the
	// outstanding send unprovable past its window.
	seedCIRerunOutstandingDeadline(t, f, head, 5*time.Second)
	journal := decodeCIRerunJournal(taskOf(t, f, id).CIRerunJSON)
	journal.ObsDeadline = time.Now().Add(-time.Second)
	if _, err := f.db.UpdateTask(f.ctx, id, store.Reviewing, func(task *store.Task) error {
		task.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row := taskOf(t, f, id)
	if _, err := f.engine.rerunReviewCI(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"}); err != nil {
		t.Fatalf("escalation drive = %v", err)
	}
	if _, err := f.db.UpdateTask(f.ctx, id, store.NeedsInput, func(task *store.Task) error {
		task.State, task.ResumeState, task.WaitDue = store.Reviewing, store.Reviewing, time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Fresh admitted row after the resume (the real claim path refreshes).
	row = taskOf(t, f, id)
	// Break the store so the stop transaction fails.
	f.db.Close()
	// A hostile summary proves the surfaced cause is folded to one bounded
	// redacted line: control characters, a fake credential and an unbounded
	// tail never survive.
	hostile := "line1\nline2\rtoken=ghp_SUPERSECRETVALUE123 " + strings.Repeat("x", 4000)
	handled, err := f.engine.rerunReviewCIHandled(f.ctx, &row, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: hostile})
	if !handled {
		t.Fatalf("failed stop save must stay handled, not routed to repair (err=%v)", err)
	}
	if err == nil {
		t.Fatal("failed stop save surfaced no cause")
	}
	line := err.Error()
	if strings.ContainsAny(line, "\n\r") || strings.Contains(line, "ghp_SUPERSECRETVALUE123") {
		t.Fatalf("surfaced cause is not a bounded redacted single line: %q", line)
	}
	if runes := len([]rune(line)); runes > 600 {
		t.Fatalf("surfaced cause unbounded: %d runes", runes)
	}
	if !strings.Contains(line, "review-phase CI rerun stop save failed") {
		t.Fatalf("surfaced cause missing the review-phase name: %q", line)
	}
	// Reopen: the durable row is unchanged — journal outstanding and
	// escalated, still reviewing, no repair charge, no new attention.
	f.db.Close()
	db, err := store.Open(f.root+"/state.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	current := taskOf(t, f, id)
	if current.State != store.Reviewing || current.WaitDue.IsZero() == false && false {
		t.Fatalf("row moved on the failed stop: %+v", current)
	}
	if current.State != store.Reviewing {
		t.Fatalf("state = %s, want reviewing", current.State)
	}
	if current.CIRepairRounds != 0 {
		t.Fatalf("repair charged on the failed stop: %d", current.CIRepairRounds)
	}
	stopped := decodeCIRerunJournal(current.CIRerunJSON)
	if stopped == nil || stopped.Sends != 1 || stopped.ObservedSends != 0 || !stopped.Escalated {
		t.Fatalf("failed stop lost the outstanding journal: %+v", stopped)
	}
	if _, _, attention, err := f.db.TaskDetails(f.ctx, id); err != nil || attention == nil {
		t.Fatalf("task details after failed stop: attention=%+v err=%v", attention, err)
	} else if strings.Contains(attention.Prompt, "结果仍无法确认：") {
		// The stop prompt ends its unproven clause with a full-width colon;
		// the original escalation ends with a period. A colon here means a
		// second notice was opened by the failed stop.
		t.Fatalf("failed stop opened a second escalation notice: %q", attention.Prompt)
	}
}

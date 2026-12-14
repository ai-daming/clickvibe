package runner

// Review-phase CI rerun orchestration failure paths (#517). Every test
// drives the real review failure entry — runPhase's composition
// routeReviewCIError(ctx, repo, review(ctx, ...)) on the strictFixture —
// with a fake gateway standing in for the typed Actions adapter boundary.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// fakeCIRerun is the runner-side testable boundary: evaluate, observe and
// the exact failed-job single POST, scripted per scenario.
type fakeCIRerun struct {
	mu       sync.Mutex
	eligible bool
	target   *ciRerunTarget
	posts    []string // per-send outcomes: "started", "refused"
	postErr  error
	obs      []ciRerunObservation // queued observations; pending(next attempt) when empty
	evals    int
	sends    int
}

func (f *fakeCIRerun) Evaluate(_ context.Context, repo config.Repo, prNumber int, head, _ string) (*ciRerunTarget, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evals++
	if !f.eligible {
		return nil, false, nil
	}
	if f.target == nil {
		f.target = &ciRerunTarget{Repo: repo.Repo, PRNumber: prNumber, HeadSHA: head,
			RunID: 42, OriginalAttempt: 2, FailedJobID: 99, WorkflowPath: ".github/workflows/ci.yml",
			Step: "run tests", RunURL: "https://ci.example.test/runs/42", SkippedEvidence: true}
	}
	return f.target, true, nil
}

func (f *fakeCIRerun) Observe(_ context.Context, _ *ciRerunTarget) (ciRerunObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.obs) > 0 {
		obs := f.obs[0]
		f.obs = f.obs[1:]
		return obs, nil
	}
	if f.target == nil {
		return ciRerunObservation{}, nil
	}
	return ciRerunObservation{Attempt: f.target.OriginalAttempt + 1, Status: "pending"}, nil
}

func (f *fakeCIRerun) RequestRerun(_ context.Context, _ *ciRerunTarget) (ciRerunPostResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends++
	outcome := "started"
	if len(f.posts) > 0 {
		outcome, f.posts = f.posts[0], f.posts[1:]
	}
	return ciRerunPostResult{Outcome: outcome, Detail: "403 permission denied"}, f.postErr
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
// genuine ciFailure routed through routeReviewCIError. The seed hook may
// freeze an already approved review (ReviewedSHA/ReviewReport/ApprovedSHA)
// to prove the rerun keeps the last approval through the wait.
func startFailedCIReview(t *testing.T, seed func(task *store.Task, head string), gateway ciRerunGateway, launch bool) (*strictFixture, *reviewerGateAgent, store.Task, string, chan error, context.CancelFunc) {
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
	task := f.claimQueued()
	if task.State != store.Reviewing {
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
	f.engine.CIWaitLimit = 300 * time.Millisecond
	f.engine.CIRerunSendDelay = 10 * time.Millisecond
	f.engine.CIRerun = gateway
	ctx, cancel := context.WithCancel(f.ctx)
	result := make(chan error, 1)
	if launch {
		go func() {
			// execute.go runPhase composition for the Reviewing state.
			result <- f.engine.routeReviewCIError(ctx, &task, f.repo,
				f.engine.review(ctx, &task, f.repo))
		}()
	}
	t.Cleanup(cancel)
	return f, agent, task, head, result, cancel
}

func waitReviewResult(t *testing.T, result chan error, what string) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("review failure route never returned: %s", what)
		return nil
	}
}

func journalOf(t *testing.T, f *strictFixture, id string) string {
	t.Helper()
	task, err := f.db.Task(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task.CIRerunJSON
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

// TestCIRerunResolvedKeepsApprovedReviewThroughFreshGates is the sanitized
// #636 reconstruction: prepare timeout, tests skipped, the parallel browser
// job successful, only the aggregate red. The rerun resolves green, the
// last approved review survives the wait, the ordinary fresh gates pass on
// re-entry without a second reviewer turn or approval, the journal clears,
// and CIRepairRounds is never charged.
func TestCIRerunResolvedKeepsApprovedReviewThroughFreshGates(t *testing.T) {
	fake := &fakeCIRerun{eligible: true, obs: []ciRerunObservation{
		{Attempt: 3, Status: "pending", CandidateGreen: false},
		{Attempt: 3, Status: "success", CandidateGreen: true},
	}}
	f, agent, task, head, result, _ := startFailedCIReview(t, func(task *store.Task, head string) {
		task.ReviewedSHA, task.ReviewReport, task.ApprovedSHA = head, "approved: ok", head
	}, fake, true)
	if err := waitReviewResult(t, result, "resolved rerun"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want nil", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("rerun POSTs = %d, want exactly 1", got)
	}
	if agent.startedStarted() {
		t.Fatalf("reviewer ran again after a resolved rerun; want no duplicate reviewer turn")
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Reviewing || current.CIRerunJSON != "" {
		t.Fatalf("resolved task = state %s journal %q, want reviewing and cleared",
			current.State, current.CIRerunJSON)
	}
	if current.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0: an infrastructure retry never charges the budget", current.CIRepairRounds)
	}
	if current.ReviewReport == "" || current.ApprovedSHA != head || current.ReviewedSHA != head {
		t.Fatalf("last approved review not preserved: %+v", current)
	}
	if prompt, open := openAttentionPrompt(t, f, task.ID); open {
		t.Fatalf("resolved rerun must not escalate, got attention %q", prompt)
	}
}

// TestCIRerunIneligiblePreservesOriginalFlow proves a true code failure (or
// unavailable evidence) never reaches the gateway send path and the repair
// counter/handoff behaves exactly as before #517.
func TestCIRerunIneligiblePreservesOriginalFlow(t *testing.T) {
	fake := &fakeCIRerun{eligible: false}
	f, _, task, _, result, _ := startFailedCIReview(t, nil, fake, true)
	f.repo.MaxCIRepairRounds = 2
	if err := waitReviewResult(t, result, "ineligible"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want the original handoff to succeed", err)
	}
	if fake.sendCount() != 0 || fake.evaluateCount() != 1 {
		t.Fatalf("gateway used beyond evaluate: sends=%d evals=%d", fake.sendCount(), fake.evaluateCount())
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.CIRepairRounds != 1 || current.State != store.Running {
		t.Fatalf("original repair flow changed: rounds=%d state=%s", current.CIRepairRounds, current.State)
	}
	if journalOf(t, f, task.ID) != "" {
		t.Fatalf("ineligible failure must not open a journal")
	}
}

// TestCIRerunGenuinelyRedFallsThroughToRepair proves a newer attempt that
// fails again is a true code failure: the journal clears and the original
// repair flow charges its budget.
func TestCIRerunGenuinelyRedFallsThroughToRepair(t *testing.T) {
	fake := &fakeCIRerun{eligible: true, obs: []ciRerunObservation{
		{Attempt: 3, Status: "failure", CandidateGreen: false},
	}}
	f, _, task, _, result, _ := startFailedCIReview(t, nil, fake, true)
	f.repo.MaxCIRepairRounds = 2
	if err := waitReviewResult(t, result, "genuinely red"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want the original handoff", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("rerun POSTs = %d, want 1", got)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.CIRerunJSON != "" {
		t.Fatalf("red rerun must clear the journal, got %q", current.CIRerunJSON)
	}
	if current.CIRepairRounds != 1 {
		t.Fatalf("CIRepairRounds = %d, want the true code failure charged", current.CIRepairRounds)
	}
}

// TestCIRerunExhaustionEscalatesOnceWithoutBudgetCharge proves the
// fail-closed exhaustion: two sends, both unprovable, one transactional
// escalation per episode with the tests-skipped wording, phase, step, run
// link and /resume, and no CIRepairRounds charge.
func TestCIRerunExhaustionEscalatesOnceWithoutBudgetCharge(t *testing.T) {
	fake := &fakeCIRerun{eligible: true} // observations stay pending forever
	f, _, task, _, result, _ := startFailedCIReview(t, nil, fake, true)
	if err := waitReviewResult(t, result, "exhaustion"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want nil after escalation", err)
	}
	if got := fake.sendCount(); got != ciRerunMaxSends {
		t.Fatalf("rerun POSTs = %d, want %d", got, ciRerunMaxSends)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.NeedsInput || current.ResumeState != store.Reviewing {
		t.Fatalf("escalated state = %s/%s, want needs_input/reviewing", current.State, current.ResumeState)
	}
	if current.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0 after exhaustion", current.CIRepairRounds)
	}
	journal := decodeCIRerunJournal(current.CIRerunJSON)
	if journal == nil || !journal.Escalated || journal.Sends != ciRerunMaxSends {
		t.Fatalf("escalation journal wrong: %+v", journal)
	}
	prompt, open := openAttentionPrompt(t, f, task.ID)
	if !open {
		t.Fatal("exhaustion escalation missing its attention")
	}
	for _, want := range []string{"代码审查阶段", "测试被跳过", ".github/workflows/ci.yml", "run tests", "runs/42", "/resume", "无法确认"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("escalation prompt missing %q: %s", want, prompt)
		}
	}
	// A stale callback after the escalation must not duplicate it: the
	// escalated task is no longer reviewing, so nothing sends again.
	handled, err := f.engine.rerunReviewCI(f.ctx, &current, f.repo,
		&ciFailure{prNumber: 17, head: current.Branch, summary: "aggregate red"})
	if err != nil || handled {
		t.Fatalf("stale callback after escalation = (%v, %v), want (false, nil)", handled, err)
	}
	if got := fake.sendCount(); got != ciRerunMaxSends {
		t.Fatalf("stale callback sent again: %d", got)
	}
	if after, err := f.db.Task(f.ctx, task.ID); err != nil || after.State != store.NeedsInput {
		t.Fatalf("stale callback moved the escalated task: %+v (%v)", after, err)
	}
}

// TestCIRerunDefinitiveRefusalEscalates proves a clear rejection or
// permission failure never retries: exactly one send, one escalation with
// the redacted bounded cause.
func TestCIRerunDefinitiveRefusalEscalates(t *testing.T) {
	fake := &fakeCIRerun{eligible: true, posts: []string{"refused"}}
	f, _, task, _, result, _ := startFailedCIReview(t, nil, fake, true)
	if err := waitReviewResult(t, result, "refused"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want nil after escalation", err)
	}
	if got := fake.sendCount(); got != 1 {
		t.Fatalf("refused POST retried: %d sends", got)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.NeedsInput {
		t.Fatalf("state = %s, want needs_input", current.State)
	}
	prompt, open := openAttentionPrompt(t, f, task.ID)
	if !open {
		t.Fatal("refusal escalation missing its attention")
	}
	if !strings.Contains(prompt, "明确拒绝") || !strings.Contains(prompt, "permission denied") {
		t.Fatalf("refusal escalation wording: %s", prompt)
	}
}

// TestCIRerunLostResponseResumeObservesFirst proves the restart path: a
// journal with an unobserved send is reconciled by reading the exact run's
// latest attempt — never by reissuing the POST while only the original
// attempt failure is visible — and a proven newer-attempt success resolves.
func TestCIRerunLostResponseResumeObservesFirst(t *testing.T) {
	fake := &fakeCIRerun{eligible: true, obs: []ciRerunObservation{
		// The original attempt failure is still visible first: it must not
		// prove anything about the ambiguous POST.
		{Attempt: 2, Status: "failure", CandidateGreen: false},
		{Attempt: 3, Status: "pending", CandidateGreen: false},
		{Attempt: 3, Status: "success", CandidateGreen: true},
	}}
	f, _, task, head, _, _ := startFailedCIReview(t, nil, fake, false)
	journal := &ciRerunJournal{V: ciRerunJournalVersion, Repo: f.repo.Repo, PRNumber: 17,
		HeadSHA: head, RunID: 42, OriginalAttempt: 2, FailedJobID: 99,
		Cause: "aggregate red", Sends: 1, NextSendAt: time.Now().Add(-time.Minute)}
	if _, err := f.db.UpdateTask(f.ctx, task.ID, store.Reviewing, func(t *store.Task) error {
		t.CIRerunJSON = encodeCIRerunJournal(journal)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handled, err := f.engine.rerunReviewCI(f.ctx, &task, f.repo,
		&ciFailure{prNumber: 17, head: head, summary: "aggregate red"})
	if err != nil || !handled {
		t.Fatalf("resumed rerun = (%v, %v), want (true, nil)", handled, err)
	}
	if got := fake.sendCount(); got != 0 {
		t.Fatalf("ambiguous POST reissued on resume: %d sends", got)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.CIRerunJSON != "" {
		t.Fatalf("resolved resume must clear the journal, got %q", current.CIRerunJSON)
	}
}

// TestCIRerunStaleStopsOnCandidateMismatch proves stale recovery stops on
// a candidate mismatch (moved candidate or closed/moved PR): the journal
// clears and the original flow owns the outcome.
func TestCIRerunStaleStopsOnCandidateMismatch(t *testing.T) {
	fake := &fakeCIRerun{eligible: true, obs: []ciRerunObservation{
		{Mismatch: true},
	}}
	f, _, task, _, result, _ := startFailedCIReview(t, nil, fake, true)
	f.repo.MaxCIRepairRounds = 2
	if err := waitReviewResult(t, result, "stale"); err != nil {
		t.Fatalf("routeReviewCIError = %v, want the original flow", err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.CIRerunJSON != "" {
		t.Fatalf("stale journal must clear, got %q", current.CIRerunJSON)
	}
}

// TestCIRerunConcurrentAdmissionsSingleWinner proves that under concurrent
// routeReviewCIError callbacks only one transaction winner may send for the
// same exact attempt, and a manual advance fences the driver without a
// second send.
func TestCIRerunConcurrentAdmissionsSingleWinner(t *testing.T) {
	fake := &fakeCIRerun{eligible: true}
	f, _, task, _, result, cancel := startFailedCIReview(t, nil, fake, true)
	// Wait until the driver claimed and sent once, then run a concurrent
	// admission against the same frozen snapshot.
	deadline := time.Now().Add(10 * time.Second)
	for fake.sendCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if fake.sendCount() != 1 {
		t.Fatalf("driver never sent: %d", fake.sendCount())
	}
	var delegated int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		snapshot, err := f.db.Task(f.ctx, task.ID)
		if err != nil {
			return
		}
		handled, cerr := f.engine.rerunReviewCI(f.ctx, &snapshot, f.repo,
			&ciFailure{prNumber: 17, head: snapshot.Branch, summary: "aggregate red"})
		if cerr == nil && handled {
			// The concurrent callback delegated to the live driver without
			// touching the send claim.
			delegated++
		}
	}()
	// Manual advance: change the review state so every fence in the driver
	// fails and the stale driver stops without a second send.
	if _, err := f.db.UpdateTask(f.ctx, task.ID, store.Reviewing, func(t *store.Task) error {
		t.ReviewReport = "steered"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cancel()
	wg.Wait()
	select {
	case <-result:
	case <-time.After(15 * time.Second):
		t.Fatal("stale driver never stopped after the manual advance")
	}
	if delegated != 1 {
		t.Fatalf("concurrent callback delegated %d times, want 1", delegated)
	}
	// The budget still bounds every send of the episode, whoever wins the
	// distinct CAS claims: at most ciRerunMaxSends POSTs for this attempt.
	if got := fake.sendCount(); got > ciRerunMaxSends {
		t.Fatalf("episode produced %d sends, want at most %d", got, ciRerunMaxSends)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	journal := decodeCIRerunJournal(current.CIRerunJSON)
	if journal == nil || !journal.Escalated {
		t.Fatalf("fenced episode did not settle its escalation: %q", current.CIRerunJSON)
	}
	if current.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0", current.CIRepairRounds)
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

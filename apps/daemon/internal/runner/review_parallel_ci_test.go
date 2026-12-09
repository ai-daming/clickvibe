package runner

// Parallel review regression (#380): while the required CI is still pending,
// the independent reviewer must start on the exact frozen candidate, its
// verdict must stay unwritten until the same execution observes fresh green
// checks, and any failure, drift, or rejection inside the overlap window
// must never persist an approval or reach the merge endpoint.
//
// The suite drives the real reviewing phase through runPhase's composition
// (routeReviewCIError(ctx, repo, review(ctx, ...))) on the strictFixture with
// real local Git. Ordering is proven by channels, never sleeps: the wrapped
// reviewer agent closes `started` at its first reviewer invocation and `done`
// after the reviewer turn returns, while the CI-gated PR host holds required
// checks pending until the test explicitly flips them.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// pendingAfterDonePolls is how many GetPR responses serving pending checks
// must arrive after the reviewer finished: the first is the completion
// snapshot, the second proves the approval gate is genuinely polling for
// fresh green instead of racing ahead of the flip.
const pendingAfterDonePolls = 2

// ciGateHost inherits every strictPRHost behavior and overrides only GetPR
// so the test can hold required checks pending across the reviewer turn and
// flip them once, under a mutex, from the test goroutine.
type ciGateHost struct {
	*strictPRHost
	mu          sync.Mutex
	ci          string          // "pending", "green" or "failed"
	start       string          // CI state observed at reviewer start
	reviewDone  <-chan struct{} // closed when the review goroutine exits
	afterDone   int             // pending GetPR responses after reviewDone
	pollBarrier chan struct{}   // closed at the pendingAfterDonePolls poll
}

func (h *ciGateHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if err != nil {
		return pr, err
	}
	switch h.ci {
	case "pending":
		pr.ChecksGreen, pr.ChecksPending = false, true
		select {
		case <-h.reviewDone:
			h.afterDone++
			if h.afterDone == pendingAfterDonePolls {
				close(h.pollBarrier)
			}
		default:
		}
	case "failed":
		pr.ChecksGreen, pr.ChecksPending = false, false
	default:
		pr.ChecksGreen, pr.ChecksPending = true, false
	}
	return pr, nil
}

func (h *ciGateHost) setCI(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ci = state
}

func (h *ciGateHost) snapshotStart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.start = h.ci
}

func (h *ciGateHost) startCI() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.start
}

// freezeHostedBase pins the hosted PR BaseSHA at the frozen review baseline
// under the host mutex, so the hosted snapshot keeps lying about the base
// and only the authoritative Git fetch can observe an origin advance.
func (h *ciGateHost) freezeHostedBase(base string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frozenBase = base
}

// reviewerGateAgent signals the test exactly when the independent reviewer
// session starts and when its turn returns, optionally rewrites the verdict
// text and runs one last engine-goroutine hook before `done` closes. Every
// non-reviewer role is delegated unchanged.
type reviewerGateAgent struct {
	inner      AgentRunner
	host       *ciGateHost
	started    chan struct{}
	done       chan struct{}
	startOnce  sync.Once
	doneOnce   sync.Once
	verdict    func(Result) string
	beforeDone func()
}

func (a *reviewerGateAgent) Run(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
	if req.Role.Backend != "claude" {
		return a.inner.Run(ctx, req, hooks)
	}
	a.host.snapshotStart()
	a.startOnce.Do(func() { close(a.started) })
	result, err := a.inner.Run(ctx, req, hooks)
	if err == nil && a.verdict != nil {
		result.Text = a.verdict(result)
	}
	if a.beforeDone != nil {
		a.beforeDone()
	}
	a.doneOnce.Do(func() { close(a.done) })
	return result, err
}

type pendingCIReview struct {
	f      *strictFixture
	host   *ciGateHost
	agent  *reviewerGateAgent
	task   store.Task
	head   string
	base   string
	ctx    context.Context
	cancel context.CancelFunc
	joined chan struct{} // closed when the review goroutine exits
	result chan error
}

// startPendingCIReview seeds a fresh reviewing candidate with an open PR
// whose required checks are pending, and launches the real reviewing phase
// in the background. The optional tune hook installs scenario knobs before
// the first reviewer invocation.
func startPendingCIReview(t *testing.T, tune func(*pendingCIReview)) *pendingCIReview {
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
	})
	task := f.claimQueued()
	if task.State != store.Reviewing {
		t.Fatalf("claimed task state = %s, want reviewing", task.State)
	}
	agentDone := make(chan struct{})
	agent := &reviewerGateAgent{inner: f.engine.Agent, host: nil,
		started: make(chan struct{}), done: agentDone}
	host := &ciGateHost{strictPRHost: f.host, ci: "pending", reviewDone: agentDone,
		pollBarrier: make(chan struct{})}
	agent.host = host
	f.engine.GitHub = host
	f.engine.Agent = agent
	f.engine.CIPollInterval = time.Millisecond
	ctx, cancel := context.WithCancel(f.ctx)
	r := &pendingCIReview{f: f, host: host, agent: agent, task: task, head: head, base: base,
		ctx: ctx, cancel: cancel, joined: make(chan struct{}), result: make(chan error, 1)}
	if tune != nil {
		tune(r)
	}
	go func() {
		defer close(r.joined)
		// execute.go runPhase composition for the Reviewing state.
		r.result <- f.engine.routeReviewCIError(ctx, &r.task, f.repo,
			f.engine.review(ctx, &r.task, f.repo))
	}()
	// A failed assertion must not leave the review goroutine writing SQLite
	// in the background: cancel and join it before the test ends.
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.joined:
		case <-time.After(15 * time.Second):
		}
	})
	return r
}

// waitPendingPollBarrier proves the approval gate is actually polling the
// still-pending checks after the reviewer finished (snapshot plus one real
// poll), so a later green flip releases a wait, not a race.
func waitPendingPollBarrier(t *testing.T, r *pendingCIReview) {
	t.Helper()
	select {
	case <-r.host.pollBarrier:
	case <-time.After(10 * time.Second):
		t.Fatal("approval gate never polled pending checks after the reviewer finished")
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, limit time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(limit):
		t.Fatalf("%s never happened within %s", what, limit)
	}
}

// advanceCandidateBranch appends a new commit to the PR branch on the bare
// origin only, so the frozen candidate drifts while every local checkout
// still shows the reviewed commit.
func advanceCandidateBranch(f *strictFixture) {
	f.t.Helper()
	parent := f.git(f.origin, "rev-parse", "refs/heads/"+strictIssueBranch)
	tree := f.git(f.origin, "rev-parse", "refs/heads/"+strictIssueBranch+"^{tree}")
	oid := f.git(f.origin, "commit-tree", tree, "-p", parent, "-m", "candidate drift")
	f.git(f.origin, "update-ref", "refs/heads/"+strictIssueBranch, oid, parent)
}

// changesRequiredVerdict rewrites the fixture approval into a blocking
// review verdict bound to the same frozen baseline.
func changesRequiredVerdict(approved Result) string {
	var verdict map[string]any
	if err := json.Unmarshal([]byte(approved.Text), &verdict); err != nil {
		return approved.Text
	}
	verdict["decision"] = "CHANGES_REQUIRED"
	verdict["summary"] = "blocking finding: the exported helper drops the error"
	data, err := json.Marshal(verdict)
	if err != nil {
		return approved.Text
	}
	return string(data)
}

// TestReviewRunsWhileRequiredCIIsPending is the #380 positive regression:
// the independent reviewer must start on the frozen candidate while the
// required CI is still pending, the approval must stay unwritten while CI
// remains pending, and only fresh green checks release the persisted
// ReadyToMerge verdict. A serialized base never fires the reviewer-start
// barrier and fails here by design.
func TestReviewRunsWhileRequiredCIIsPending(t *testing.T) {
	r := startPendingCIReview(t, nil)
	waitSignal(t, r.agent.started, 10*time.Second, "reviewer start while CI pending")
	waitSignal(t, r.agent.done, 20*time.Second, "reviewer finish")
	if got := r.host.startCI(); got != "pending" {
		t.Errorf("reviewer started under CI state %q, want pending", got)
	}
	// The verdict stays unwritten while the checks are still pending.
	blocked, err := r.f.db.Task(r.ctx, r.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if blocked.State != store.Reviewing || blocked.ReviewedSHA != "" || blocked.ApprovedSHA != "" ||
		blocked.ReviewReport != "" || blocked.ReviewerVerification != nil {
		t.Errorf("approval persisted while CI pending: state=%s reviewed=%q approved=%q report=%q verification=%+v",
			blocked.State, blocked.ReviewedSHA, blocked.ApprovedSHA, blocked.ReviewReport, blocked.ReviewerVerification)
	}
	// Prove the gate is genuinely waiting on fresh green before flipping it.
	waitPendingPollBarrier(t, r)
	// Fresh green releases the gate exactly once.
	r.host.setCI("green")
	select {
	case err := <-r.result:
		if err != nil {
			t.Fatalf("review with pending-then-green CI: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("review did not finish after CI turned green")
	}
	final := r.task
	if final.State != store.ReadyToMerge || final.ReviewedSHA != r.head || final.ApprovedSHA != "" ||
		final.ReviewedBaseSHA != r.base || final.ReviewRounds != 1 {
		t.Errorf("approved task fields drifted: state=%s reviewed=%q approved=%q base=%q rounds=%d",
			final.State, final.ReviewedSHA, final.ApprovedSHA, final.ReviewedBaseSHA, final.ReviewRounds)
	}
	persisted, err := r.f.db.Task(r.ctx, r.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := persisted.ReviewerVerification
	if snapshot == nil || snapshot.CandidateSHA != r.head || snapshot.BaseSHA != r.base ||
		snapshot.PRNumber != persisted.PRNumber || snapshot.IssueDigest != persisted.ReviewedIssueDigest {
		t.Fatalf("green CI did not persist the frozen reviewer verification: %+v", snapshot)
	}
	if !strings.Contains(final.ReviewReport, "APPROVE") ||
		strings.Contains(final.ReviewReport, staleHistoricalReview) {
		t.Errorf("stored report is not the fresh approval: %.200q", final.ReviewReport)
	}
	if r.f.reviews != 1 || len(r.f.obs) != 1 || r.f.obs[0].candidateHead != r.head ||
		r.f.obs[0].leadCalls != 0 {
		t.Errorf("reviewer did not inspect exactly the frozen candidate once without a Lead: reviews=%d obs=%+v",
			r.f.reviews, r.f.obs)
	}
	if r.f.host.merged != 0 {
		t.Errorf("manual policy merged without human approval: %d", r.f.host.merged)
	}
	messages, err := r.f.db.PendingActorMessages(r.ctx, r.task.ID, store.LeadActorID(r.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Kind != store.MailboxReviewOutcome {
		t.Fatalf("Lead mailbox = %+v, want one review_outcome event", messages)
	}
	var event struct{ Decision, Candidate string }
	if err := json.Unmarshal(messages[0].Payload, &event); err != nil {
		t.Fatal(err)
	}
	if event.Decision != review.Approve || event.Candidate != r.head {
		t.Errorf("review outcome event = %s at %s, want APPROVE at %s",
			event.Decision, event.Candidate, r.head)
	}
}

// TestReviewDuringPendingCIRejectsInvalidApprovals injects the issue #380
// failure paths inside the pending-CI overlap window: a CI failure, a
// candidate HEAD drift, and a reviewer changes-required verdict must never
// persist an approval or reach the merge endpoint.
func TestReviewDuringPendingCIRejectsInvalidApprovals(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cancelDuringGate bool
		lateBaseDrift    bool
		tune             func(*pendingCIReview)
		check            func(*testing.T, *pendingCIReview, error)
	}{
		{name: "ci-fails-while-reviewer-runs", check: checkCIFailureRouted},
		{name: "late-base-drift-under-frozen-hosted-snapshot", lateBaseDrift: true,
			check: func(t *testing.T, r *pendingCIReview, err error) {
				if err != nil {
					t.Fatalf("late base drift returned %v, want benign drift handling", err)
				}
				assertUnapproved(t, r, store.Running, 0, "")
				if r.task.BaseDriftRounds != 1 {
					t.Errorf("base drift rounds = %d, want exactly 1", r.task.BaseDriftRounds)
				}
			}},
		{name: "context-cancellation-during-pending-gate", cancelDuringGate: true,
			check: func(t *testing.T, r *pendingCIReview, err error) {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel during the pending gate returned %v, want context.Canceled", err)
				}
				assertUnapproved(t, r, store.Reviewing, 0, "")
			}},
		{name: "candidate-head-drifts-while-pending",
			tune: func(r *pendingCIReview) {
				r.agent.beforeDone = func() { advanceCandidateBranch(r.f) }
			},
			check: func(t *testing.T, r *pendingCIReview, err error) {
				var mismatch candidateIdentityError
				if !errors.As(err, &mismatch) || !strings.Contains(err.Error(), "did not confirm the pushed branch") {
					t.Fatalf("review error = %v, want the frozen candidate guard", err)
				}
				assertUnapproved(t, r, store.Reviewing, 0, "")
			}},
		{name: "reviewer-rejects-while-pending",
			tune: func(r *pendingCIReview) {
				r.agent.verdict = changesRequiredVerdict
			},
			check: func(t *testing.T, r *pendingCIReview, err error) {
				if err != nil {
					t.Fatalf("changes-required review returned %v, want delivered feedback", err)
				}
				// The rejection feedback reaches the Lead without waiting for green CI.
				if !strings.Contains(r.task.ReviewReport, "CHANGES_REQUIRED") {
					t.Errorf("stored report = %.200q, want the rejection verdict", r.task.ReviewReport)
				}
				assertUnapproved(t, r, store.Running, 1, "CHANGES_REQUIRED")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startPendingCIReview(t, tc.tune)
			waitSignal(t, r.agent.started, 10*time.Second, "reviewer start while CI pending")
			waitSignal(t, r.agent.done, 20*time.Second, "reviewer finish")
			if tc.cancelDuringGate || tc.lateBaseDrift {
				// Prove the gate is waiting on the pending checks first.
				waitPendingPollBarrier(t, r)
			}
			switch {
			case tc.cancelDuringGate:
				r.cancel()
			case tc.lateBaseDrift:
				// The hosted PR snapshot keeps claiming the frozen base while
				// the real origin advances underneath it, so only Git is
				// authoritative when the checks turn green.
				r.host.freezeHostedBase(r.base)
				r.f.advanceOrigin("late-base-drift")
				r.host.setCI("green")
			case tc.tune == nil:
				r.host.setCI("failed")
			}
			var err error
			select {
			case err = <-r.result:
			case <-time.After(20 * time.Second):
				t.Fatal("review did not settle after the injected failure")
			}
			tc.check(t, r, err)
			if r.f.host.merged != 0 {
				t.Errorf("merge endpoint was reached for an invalid approval: %d", r.f.host.merged)
			}
		})
	}
}

// assertUnapproved checks the durable task row shows no approval at all.
func assertUnapproved(t *testing.T, r *pendingCIReview, wantState string, wantRounds int, report string) {
	t.Helper()
	current := r.task
	if current.State != wantState || current.ReviewRounds != wantRounds ||
		current.ReviewedSHA != "" || current.ApprovedSHA != "" ||
		(report != "" && !strings.Contains(current.ReviewReport, report)) ||
		(report == "" && current.ReviewReport != "") {
		t.Errorf("unapproved task drifted: state=%s rounds=%d reviewed=%q approved=%q report=%.200q",
			current.State, current.ReviewRounds, current.ReviewedSHA, current.ApprovedSHA, current.ReviewReport)
	}
}

// checkCIFailureRouted asserts the real runPhase CI handoff: the expected
// merge.ErrChecksFailed cause is handled by routeReviewCIError, which pauses
// for a human durably and returns nil (the fixture disables automatic CI
// repair rounds), with no persisted verdict.
func checkCIFailureRouted(t *testing.T, r *pendingCIReview, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("review error = %v, want nil after the durable needs_input handoff", err)
	}
	if r.task.State != store.NeedsInput || r.task.ResumeState != store.Running {
		t.Errorf("CI failure handoff state = %s/%s, want needs_input resuming review",
			r.task.State, r.task.ResumeState)
	}
	assertUnapproved(t, r, store.NeedsInput, 0, "")
	attention, aerr := r.f.db.OpenAttention(r.ctx, r.task.ID)
	if aerr != nil || attention.Kind != store.NeedsInput ||
		!strings.Contains(attention.Prompt, "GitHub CI") {
		t.Errorf("CI failure attention = %+v (%v), want a needs_input pause naming GitHub CI",
			attention, aerr)
	}
	if r.f.reviews != 1 {
		t.Errorf("reviews = %d, want exactly one review before the CI failure", r.f.reviews)
	}
}

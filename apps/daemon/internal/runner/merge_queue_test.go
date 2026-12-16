package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// landingHead is a fixed full 40-hex OID used as the reviewed head and the
// queue's proven landing candidate.
const landingHead = "0123456789abcdef0123456789abcdef01234567"

type fakeQueue struct {
	t        *testing.T
	result   mergequeue.Result
	err      error
	requests []mergequeue.Request
}

func (q *fakeQueue) Submit(_ context.Context, req mergequeue.Request) (mergequeue.Result, error) {
	q.requests = append(q.requests, req)
	return q.result, q.err
}

// queueGitHub is a minimal GitHub fake for the queue delivery path. Any
// hosted-PR lifecycle read fails loudly: the queue landing must never form
// or trust hosted merge evidence.
type queueGitHub struct {
	head       string
	issueState string
	issueReads int
	closeCalls int
	lifecycle  int
}

func (g *queueGitHub) GetIssue(_ context.Context, r config.Repo, _ string) (issue.Issue, error) {
	g.issueReads++
	return issue.Issue{Repo: r.Repo, Number: 1, State: g.issueState}, nil
}

func (g *queueGitHub) CloseIssue(_ context.Context, _ config.Repo, number int) error {
	g.closeCalls++
	if g.issueState == "closed" {
		return errors.New("unexpected repeated source issue closure")
	}
	g.issueState = "closed"
	return nil
}

func (g *queueGitHub) GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error) {
	g.lifecycle++
	return merge.PullRequest{}, errors.New("hosted PR lifecycle read must not serve queue landing proof")
}

func (g *queueGitHub) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return merge.PullRequest{Number: 17, URL: "https://example.test/pull/17", State: "open",
		HeadBranch: "clickvibe/issue-1", BaseBranch: "main", HeadSHA: g.head, ChecksGreen: true}, nil
}
func (g *queueGitHub) GetCommit(context.Context, config.Repo, string) (merge.Commit, error) {
	return merge.Commit{}, errors.New("unexpected GetCommit")
}
func (g *queueGitHub) FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error) {
	return merge.PullRequest{}, false, errors.New("unexpected FindPR")
}
func (g *queueGitHub) CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error) {
	return merge.PullRequest{}, errors.New("unexpected CreatePR")
}
func (g *queueGitHub) UpdatePRBody(context.Context, config.Repo, int, string) error {
	return errors.New("unexpected UpdatePRBody")
}
func (g *queueGitHub) GetBranchSHA(context.Context, config.Repo, string) (string, bool, error) {
	return "", false, errors.New("unexpected GetBranchSHA")
}
func (g *queueGitHub) DeleteBranch(context.Context, config.Repo, string) error {
	return errors.New("unexpected DeleteBranch")
}

// queueWorktrees rejects every operation: the queue delivery path touches no
// worktree.
type queueWorktrees struct{ t *testing.T }

func (w *queueWorktrees) fail(what string) error {
	w.t.Helper()
	w.t.Fatalf("queue delivery must not touch the worktree: %s", what)
	return errors.New(what)
}
func (w *queueWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	return Workspace{}, w.fail("Prepare")
}
func (w *queueWorktrees) PrepareReview(context.Context, Workspace, string) (Workspace, error) {
	return Workspace{}, w.fail("PrepareReview")
}
func (w *queueWorktrees) CleanupReview(context.Context, Workspace, Workspace) error {
	return w.fail("CleanupReview")
}
func (w *queueWorktrees) Head(context.Context, Workspace) (string, error) {
	return "", w.fail("Head")
}
func (w *queueWorktrees) Diff(context.Context, Workspace) (string, error) {
	return "", w.fail("Diff")
}
func (w *queueWorktrees) Commit(context.Context, Workspace) (string, error) {
	return "", w.fail("Commit")
}
func (w *queueWorktrees) LeadChangedFiles(context.Context, Workspace, string, string) ([]string, error) {
	return nil, w.fail("LeadChangedFiles")
}
func (w *queueWorktrees) PushSHA(context.Context, config.Repo, Workspace, string) error {
	return w.fail("PushSHA")
}
func (w *queueWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	return "", w.fail("FetchBase")
}
func (w *queueWorktrees) ContainsBase(context.Context, Workspace, string) (bool, error) {
	return false, w.fail("ContainsBase")
}
func (w *queueWorktrees) LeadWorkspaceClean(context.Context, Workspace) (bool, error) {
	return false, w.fail("LeadWorkspaceClean")
}
func (w *queueWorktrees) Cleanup(context.Context, config.Repo, int) error {
	return w.fail("Cleanup")
}

type queueFixture struct {
	t      *testing.T
	ctx    context.Context
	db     *store.Store
	engine *Engine
	host   *queueGitHub
	queue  *fakeQueue
	repo   config.Repo
	taskID string
}

func newQueueFixture(t *testing.T, policy string) *queueFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	db, err := store.Open(t.TempDir()+"/state.sqlite", 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	host := &queueGitHub{issueState: "open", head: landingHead}
	queue := &fakeQueue{t: t, result: mergequeue.Result{Candidate: landingHead}}
	repo := config.Repo{
		Repo: "testorg/project", BaseBranch: "main", MergePolicy: policy,
		GitMergeQueue: &config.GitMergeQueue{Remote: "/tmp/queue-origin.git",
			CheckCommand: "make ci", BatchSize: 4, ParallelChecks: 2},
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}},
	}
	f := &queueFixture{
		t: t, ctx: ctx, db: db, host: host, queue: queue, repo: repo,
		engine: &Engine{Store: db, GitHub: host, Worktrees: &queueWorktrees{t: t}, MergeQueue: queue},
	}
	return f
}

// seedMergingTask inserts a merging-phase task with a recorded hosted PR and
// an approved review at the exact head. Task IDs are derived from the issue
// key exactly like store.insertTask.
func (f *queueFixture) seedMergingTask(approved bool) store.Task {
	f.t.Helper()
	issueKey := strings.ToLower(f.repo.Repo + "#1")
	hash := sha256.Sum256([]byte(issueKey))
	id := fmt.Sprintf("t-%x", hash[:16])
	task := store.Task{
		ID: id, IssueKey: issueKey, Repo: f.repo.Repo, IssueNumber: 1,
		Title: "Update docs", State: store.Merging, Branch: "clickvibe/issue-1",
		PRNumber: 17, PRURL: "https://example.test/pull/17",
		ReviewedSHA: landingHead, ReviewedBaseSHA: "1111111111111111111111111111111111111111",
	}
	if approved {
		task.ApprovedSHA = landingHead
	}
	now := time.Now().UTC()
	if _, err := f.db.GetOrStartCursor(f.ctx, f.repo.Repo, now); err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.CommitDiscovery(f.ctx, f.repo.Repo, now, []store.Task{{
		IssueKey: task.IssueKey, Repo: task.Repo, IssueNumber: 1,
		Title: task.Title, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.Branch = task.State, task.Branch
		current.PRNumber, current.PRURL = task.PRNumber, task.PRURL
		current.ReviewedSHA, current.ReviewedBaseSHA = task.ReviewedSHA, task.ReviewedBaseSHA
		current.ApprovedSHA = task.ApprovedSHA
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		f.taskID = current.ID
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	return task
}

// seedLeadActor registers the Lead actor so queue repair mailbox events land.
func (f *queueFixture) seedLeadActor(task store.Task) {
	f.t.Helper()
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		actor := newLeadActor(task.ID, f.repo, "sessions/1", Workspace{Dir: "ws"})
		return tx.CreateActor(&actor)
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *queueFixture) load() store.Task {
	f.t.Helper()
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		f.t.Fatal(err)
	}
	return task
}

// Issue #425: the queue reviewer prompt pins the review record to the frozen
// merge-base from the review gate, never the platform-reported PR base, and
// both queue and legacy prompts render the same explicit frozen endpoints.
func TestQueueAwareReviewerPromptPinsFrozenGateRange(t *testing.T) {
	const head = "cccccccccccccccccccccccccccccccccccccccc"
	const frozen = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := issue.Issue{Repo: repo.Repo, Number: 7}
	pr := merge.PullRequest{Number: 21, BaseSHA: "moved-platform-base", HeadSHA: "stale-platform-head"}
	task := store.Task{ReplyText: ""}

	queue := repo
	queue.GitMergeQueue = &config.GitMergeQueue{}
	prompt := queueAwareReviewerPrompt(queue, "skill", issue, pr, nil, task, head, frozen)
	for _, want := range []string{
		"Frozen base SHA: " + frozen,
		"Frozen head SHA: " + head,
		"pinned this review at merge-base " + shortSHA(frozen),
		"native Git merge queue",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("queue reviewer prompt is missing %q", want)
		}
	}
	for _, stale := range []string{"moved-platform-base", "stale-platform-head"} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("queue reviewer prompt leaked the platform PR SHA %q", stale)
		}
	}

	legacy := queueAwareReviewerPrompt(repo, "skill", issue, pr, nil, task, head, frozen)
	if strings.Contains(legacy, "native Git merge queue") {
		t.Fatal("non-queue reviewer prompt adopted the queue premise")
	}
	if !strings.Contains(legacy, "Frozen base SHA: "+frozen) || !strings.Contains(legacy, "Frozen head SHA: "+head) {
		t.Fatalf("legacy reviewer prompt lost the frozen gate range: base=%q head=%q", frozen, head)
	}
}

func TestQueueRequestBranchVsRefAndFields(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	req := queueRequest(f.repo, &task)
	if !req.Managed {
		t.Fatal("queue request must be daemon-managed")
	}
	if req.Branch != f.repo.BaseBranch {
		t.Fatalf("request Branch %q must be the target branch %q", req.Branch, f.repo.BaseBranch)
	}
	if req.Ref != "refs/heads/clickvibe/issue-1" {
		t.Fatalf("request Ref %q must be the full refs/heads form of the task branch", req.Ref)
	}
	if req.Head != landingHead || req.TaskID != task.ID || req.Remote != f.repo.GitMergeQueue.Remote {
		t.Fatalf("request identity mismatch: %+v", req)
	}
	if req.CheckCommand != "make ci" || req.BatchSize != 4 || req.ParallelChecks != 2 {
		t.Fatalf("queue configuration did not reach the request: %+v", req)
	}
	wantLane := mergequeue.Lane(f.repo.Repo, f.repo.BaseBranch, f.repo.GitMergeQueue.Remote)
	if req.Lane != wantLane {
		t.Fatalf("lane %q does not match mergequeue.Lane %q", req.Lane, wantLane)
	}
}

func TestQueueMergeMissingQueueFailsBeforeSubmit(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	e := &Engine{Store: f.db, GitHub: f.host, Worktrees: &queueWorktrees{t: t}}
	err := e.merge(f.ctx, &task, f.repo)
	if err == nil || !strings.Contains(err.Error(), "no MergeQueue") {
		t.Fatalf("missing queue must fail clearly before Submit, got %v", err)
	}
	if len(f.queue.requests) != 0 || f.host.closeCalls != 0 {
		t.Fatalf("no submit or issue write may happen without a queue: submits=%d closes=%d",
			len(f.queue.requests), f.host.closeCalls)
	}
}

func TestQueueMergeLandsAndClosesIssue(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	if err := f.engine.merge(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("queue merge: %v", err)
	}
	if len(f.queue.requests) != 1 {
		t.Fatalf("exactly one Submit expected, got %d", len(f.queue.requests))
	}
	if f.host.lifecycle != 0 {
		t.Fatalf("hosted PR lifecycle evidence must not serve queue proof: %d reads", f.host.lifecycle)
	}
	if f.host.issueState != "closed" || f.host.closeCalls != 1 {
		t.Fatalf("source issue closure: state=%s closes=%d", f.host.issueState, f.host.closeCalls)
	}
	final := f.load()
	if final.State != store.Merged || final.PendingEffect != "" {
		t.Fatalf("landing did not converge terminally: state=%s effect=%q", final.State, final.PendingEffect)
	}
	if final.PRURL != task.PRURL || final.PRNumber != task.PRNumber {
		t.Fatalf("terminal write lost the hosted PR identity: %+v", final)
	}
}

// A partial delivery lands without touching the source Issue: the human
// agreed that the merge leaves it open, so the landing neither reads nor
// writes it and never journals a closure.
func TestQueueMergeLandsPartialDeliveryWithoutIssueIO(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	record := &store.TaskPartialDelivery{TurnID: 4, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收"}
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.PartialDelivery = record
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		task.Revision = current.Revision
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task.PartialDelivery = record
	before := f.host.issueState
	if err := f.engine.merge(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("queue merge: %v", err)
	}
	if len(f.queue.requests) != 1 {
		t.Fatalf("exactly one Submit expected, got %d", len(f.queue.requests))
	}
	if f.host.issueReads != 0 || f.host.closeCalls != 0 || f.host.issueState != before {
		t.Fatalf("a partial delivery touched the source issue: reads=%d closes=%d state=%q",
			f.host.issueReads, f.host.closeCalls, f.host.issueState)
	}
	final := f.load()
	if final.State != store.Merged || final.PendingEffect != "" || final.PRNumber != task.PRNumber {
		t.Fatalf("landing did not converge terminally: %+v", final)
	}
	if fmt.Sprint(final.PartialDelivery) != fmt.Sprint(record) {
		t.Fatalf("landing lost the partial-delivery record: %+v", final.PartialDelivery)
	}
}

func TestQueueMergeRejectsApprovalOffReviewedHead(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	// Simulate a stale approval recorded before the baseline changed: the
	// approved head differs from the current reviewed head.
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ApprovedSHA = "2222222222222222222222222222222222222222"
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	task = f.load()
	err := f.engine.merge(f.ctx, &task, f.repo)
	if err == nil || !strings.Contains(err.Error(), "approval does not match") {
		t.Fatalf("stale approval must be refused, got %v", err)
	}
	if len(f.queue.requests) != 0 {
		t.Fatalf("no Submit may run on a mismatched approval: %d", len(f.queue.requests))
	}
}

func TestQueueMergeManualPolicyWaitsForApproval(t *testing.T) {
	f := newQueueFixture(t, "manual")
	task := f.seedMergingTask(false)
	if err := f.engine.merge(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("manual merge gate: %v", err)
	}
	if len(f.queue.requests) != 0 {
		t.Fatalf("manual policy must not submit before approval: %d", len(f.queue.requests))
	}
	if final := f.load(); final.State != store.ReadyToMerge {
		t.Fatalf("manual policy must park at ready_to_merge, got %s", final.State)
	}
}

func TestQueueUnknownOutcomePausesWithoutWrite(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	f.queue.err = mergequeue.ErrPublishUnknown
	if err := f.engine.merge(f.ctx, &task, f.repo); err == nil {
		t.Fatal("unknown outcome must surface for the reconcile pause")
	}
	if len(f.queue.requests) != 1 || f.host.closeCalls != 0 {
		t.Fatalf("unknown outcome: submits=%d closes=%d — no blind retry or issue write",
			len(f.queue.requests), f.host.closeCalls)
	}
	if final := f.load(); final.State == store.Merged || final.PendingEffect != "" {
		t.Fatalf("unknown outcome must not write terminal state: %+v", final)
	}
}

func TestQueueNeedsRepairRoutesToLead(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	f.repo.MaxCIRepairRounds = 2
	task := f.seedMergingTask(true)
	f.queue.err = mergequeue.ErrNeedsRepair
	// Without a Lead actor the mailbox route fails closed and recoverably.
	if err := f.engine.merge(f.ctx, &task, f.repo); err == nil ||
		!strings.Contains(err.Error(), "route merge queue repair") {
		t.Fatalf("missing lead actor must surface recoverably, got %v", err)
	}
	// Register the actor and route directly: the bounded repair route requeues.
	f.seedLeadActor(task)
	if err := f.engine.routeQueueRepair(f.ctx, &task, f.repo, queueRequest(f.repo, &task),
		mergequeue.ErrNeedsRepair, queueRepairReason); err != nil {
		t.Fatalf("route repair: %v", err)
	}
	final := f.load()
	if final.State != store.Queued || final.ResumeState != store.Running {
		t.Fatalf("repair must requeue the Lead: %+v", final)
	}
	if final.ReviewedSHA != "" || final.ApprovedSHA != "" || final.ReviewedBaseSHA != "" {
		t.Fatalf("repair must clear all three review identity fields: %+v", final)
	}
	if final.CIRepairRounds != 1 {
		t.Fatalf("repair count must persist until landing: %d", final.CIRepairRounds)
	}
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		lead, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		msgs, err := tx.PendingActorMessages(task.ID, lead.ID)
		if err != nil {
			return err
		}
		if len(msgs) == 0 || msgs[len(msgs)-1].Kind != mailboxGitQueueRepair {
			t.Fatalf("lead mailbox lacks the git_merge_queue_repair event: %+v", msgs)
		}
		if strings.Contains(string(msgs[len(msgs)-1].Payload), "make ci") {
			t.Fatalf("repair event exposed the configured check command: %s", msgs[len(msgs)-1].Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestQueueChangeMovedClearsApprovalAndRequeues(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(true)
	f.seedLeadActor(task)
	f.queue.err = mergequeue.ErrChangeMoved
	if err := f.engine.routeQueueRepair(f.ctx, &task, f.repo, queueRequest(f.repo, &task),
		mergequeue.ErrChangeMoved, queueMovedReason); err != nil {
		t.Fatalf("route moved: %v", err)
	}
	final := f.load()
	if final.State != store.Queued || final.ResumeState != store.Running {
		t.Fatalf("moved head must requeue the Lead rerun: %+v", final)
	}
	if final.ReviewedSHA != "" || final.ApprovedSHA != "" || final.ReviewedBaseSHA != "" {
		t.Fatalf("moved head must clear the stale approval: %+v", final)
	}
	if final.CIRepairRounds != 0 {
		t.Fatalf("an external move must not consume the repair budget: %d", final.CIRepairRounds)
	}
}

func TestQueueCloseRecovery(t *testing.T) {
	t.Run("confirmed-closed-completes", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		task := f.seedMergingTask(true)
		f.host.issueState = "closed"
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.PendingEffect = "close_issue:" + landingHead
			current.ReconcileAction = "resume"
			return tx.SaveTask(&current)
		}); err != nil {
			t.Fatal(err)
		}
		task = f.load()
		if err := f.engine.recoverEffect(f.ctx, &task, f.repo); err != nil {
			t.Fatalf("close recovery: %v", err)
		}
		if len(f.queue.requests) != 0 || f.host.closeCalls != 0 {
			t.Fatalf("confirmed closure must not re-Submit or re-Close: submits=%d closes=%d",
				len(f.queue.requests), f.host.closeCalls)
		}
		if final := f.load(); final.State != store.Merged || final.PendingEffect != "" {
			t.Fatalf("recovery did not converge: state=%s effect=%q", final.State, final.PendingEffect)
		}
	})
	t.Run("open-issue-with-marker-demands-confirmation", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		task := f.seedMergingTask(true)
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.PendingEffect = "close_issue:" + landingHead
			current.ReconcileAction = "resume"
			return tx.SaveTask(&current)
		}); err != nil {
			t.Fatal(err)
		}
		task = f.load()
		err := f.engine.recoverEffect(f.ctx, &task, f.repo)
		if err == nil || !strings.Contains(err.Error(), "confirm the issue state") {
			t.Fatalf("open issue under a close marker must demand confirmation, got %v", err)
		}
		if f.host.closeCalls != 0 || len(f.queue.requests) != 0 {
			t.Fatalf("no repeat CloseIssue and no Submit under the marker: closes=%d submits=%d",
				f.host.closeCalls, len(f.queue.requests))
		}
		if final := f.load(); final.State != store.Merging {
			t.Fatalf("task must stay merging until the human confirms: %+v", final)
		}
	})
	t.Run("legacy-merge-intent-untouched", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		task := f.seedMergingTask(true)
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.PendingEffect = "merge:" + landingHead
			current.ReconcileAction = ""
			return tx.SaveTask(&current)
		}); err != nil {
			t.Fatal(err)
		}
		task = f.load()
		if err := f.engine.recoverEffect(f.ctx, &task, f.repo); err == nil {
			t.Fatal("a queue repo must not silently finalize a legacy merge intent")
		}
		if len(f.queue.requests) != 0 {
			t.Fatalf("legacy merge recovery must not Submit: %d", len(f.queue.requests))
		}
		_ = reconcile.Parse("merge:" + landingHead) // keep the reconcile import contract visible
	})
}

type gitQueueIssueAdapter struct{ *strictPRHost }

func (h gitQueueIssueAdapter) CloseIssue(_ context.Context, repo config.Repo, number int) error {
	h.issueCloseCalls++
	if number != 1 || h.issueClosed {
		return fmt.Errorf("unexpected issue closure")
	}
	h.git(h.origin, "merge-base", "--is-ancestor", h.branchHead(h.pr.HeadBranch), h.branchHead(repo.BaseBranch))
	h.issueClosed = true
	return nil
}

func TestQueueEngineDeliversWithRealGit(t *testing.T) {
	t.Run("latest-target-after-development-and-review", func(t *testing.T) {
		f := newQueueEndToEndFixture(t, "test -f base-drift-lead-1.txt && test -f base-drift-review-1.txt")
		f.repo.ProtectedPaths = []string{"docs/**"}
		f.driftOnLead = func(call int) bool { return call == 1 }
		f.driftOnReview = func(call int) bool { return call == 1 }
		final := f.dispatch()
		if final.State != store.Merged || f.host.mergeCalls != 0 || f.host.issueCloseCalls != 1 ||
			f.leadCalls != 1 || f.reviews != 1 || final.BaseDriftRounds != 0 {
			t.Fatalf("native landing failed after baseline moved: task=%+v Lead=%d reviews=%d merge calls=%d issue closures=%d",
				final, f.leadCalls, f.reviews, f.host.mergeCalls, f.host.issueCloseCalls)
		}
		f.git(f.origin, "merge-base", "--is-ancestor", final.ReviewedSHA, f.originBase())
	})
	t.Run("automatic-repair-and-new-independent-review", func(t *testing.T) {
		f := newQueueEndToEndFixture(t, "grep -qx fixed readme.txt")
		final := f.dispatch()
		if final.State != store.Merged || f.host.mergeCalls != 0 || f.host.issueCloseCalls != 1 ||
			f.leadCalls != 2 || f.reviews != 2 {
			t.Fatalf("native landing did not recover from a failed integration check: task=%+v Lead=%d reviews=%d",
				final, f.leadCalls, f.reviews)
		}
		if text := f.git(f.origin, "show", "refs/heads/main:readme.txt"); text != "fixed" {
			t.Fatalf("a different candidate landed: %q", text)
		}
	})
}

func newQueueEndToEndFixture(t *testing.T, command string) *strictFixture {
	t.Helper()
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxCIRepairRounds = 2
	f.repo.GitMergeQueue = &config.GitMergeQueue{
		Remote: f.origin, CheckCommand: command, BatchSize: 2, ParallelChecks: 2,
	}
	f.engine.GitHub = gitQueueIssueAdapter{f.host}
	f.engine.MergeQueue = mergequeue.New(f.db, mergequeue.Git{Root: filepath.Join(f.root, "integrations")}, 2)
	return f
}

func TestQueueProtectedPathRequiresApprovalBeforeLanding(t *testing.T) {
	f := newQueueEndToEndFixture(t, "test -f readme.txt")
	f.repo.ProtectedPaths = []string{"readme.txt"}
	base := f.originBase()
	final := f.dispatch()
	if final.State != store.ReadyToMerge || f.originBase() != base || f.host.issueCloseCalls != 0 {
		t.Fatalf("protected change must wait before publishing: %+v", final)
	}
	f.hitl("approve_merge", "")
	final = f.dispatch()
	if final.State != store.Merged || f.originBase() == base || f.host.issueCloseCalls != 1 {
		t.Fatalf("exact protected change should land after approval: %+v", final)
	}
}

func TestQueueProtectedBranchRequiresExactApproval(t *testing.T) {
	for _, moveHead := range []bool{false, true} {
		name := "exact approval"
		if moveHead {
			name = "moved head"
		}
		t.Run(name, func(t *testing.T) {
			f := newQueueEndToEndFixture(t, "test -f readme.txt")
			f.repo.ProtectedBranches = []string{"main"}
			base := f.originBase()
			task := f.dispatch()
			req := queueRequest(f.repo, &task)
			attention, err := f.db.OpenAttention(f.ctx, task.ID)
			if err != nil || task.State != store.ReadyToMerge || attention.ExternalRefs["protected_branch"] != "main" ||
				task.ApprovedSHA != "" || f.originBase() != base {
				t.Fatalf("protected queue admission did not pause: %+v, %+v, %v", task, attention, err)
			}
			if _, err := f.db.MergeQueueEntry(f.ctx, req.Lane, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("unapproved task entered the queue: %v", err)
			}
			f.hitl("approve_merge", "")
			admitted := f.claimMerging()
			if admitted.ApprovedSHA != task.ReviewedSHA {
				t.Fatalf("queue approval was not bound to exact reviewed head: %+v", admitted)
			}
			if moveHead {
				moved := f.commitCandidate("changed after queue approval")
				f.git(f.leadDir, "push", "origin", moved+":refs/heads/"+admitted.Branch)
			}
			if err := f.engine.Run(f.ctx, admitted); err != nil {
				t.Fatal(err)
			}
			final, err := f.db.Task(f.ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if moveHead {
				if final.State != store.Queued || final.ResumeState != store.Running || final.ApprovedSHA != "" ||
					final.ReviewedSHA != "" || f.originBase() != base || f.host.issueCloseCalls != 0 {
					t.Fatalf("queue published against a stale approval: %+v", final)
				}
			} else if final.State != store.Merged || f.originBase() == base || f.host.issueCloseCalls != 1 {
				t.Fatalf("exact approval did not authorize queue landing: %+v", final)
			}
		})
	}
}

func TestQueueCheckProxyPauseAndResumeReviewedDelivery(t *testing.T) {
	t.Run("CONNECT authentication", func(t *testing.T) {
		testQueueCheckProxyPauseAndResume(t, "fatal: unable to access 'https://dependency.invalid/repo.git/': CONNECT tunnel failed, response 407",
			"CONNECT tunnel failed, response 407", "128")
	})
	t.Run("curl connect tunnel gateway timeout", func(t *testing.T) {
		// The CONNECT tunnel failure names the proxy hop, so a recoverable
		// proxy-side gateway timeout keeps the pause for /resume.
		const diagnostic = "curl: (7) CONNECT tunnel failed, response 504"
		testQueueCheckProxyPauseAndResume(t, diagnostic, "CONNECT tunnel failed, response 504", "7")
	})
	t.Run("ambiguous curl connect timeout takes ordinary repair", func(t *testing.T) {
		// A generic curl (28) timeout carries no route evidence: a bypassed
		// direct stall and a hung proxy CONNECT emit the identical record,
		// so it takes the ordinary, budget-bounded repair route.
		const diagnostic = "curl: (28) Connection timed out after 500 milliseconds"
		testQueueCheckAmbiguousTimeoutOrdinaryRepair(t, diagnostic, "28")
	})
	t.Run("resumed ordinary repair", func(t *testing.T) {
		// After /resume with the proxy recovered, an ordinary check failure
		// takes the ordinary repair route with its budget, never another
		// proxy pause and never a remote write.
		t.Setenv("QUEUE_ORDINARY_REPAIR", filepath.Join(t.TempDir(), "ordinary"))
		testQueueCheckProxyPauseAndResume(t, "curl: (7) CONNECT tunnel failed, response 504",
			"CONNECT tunnel failed, response 504", "7")
	})
	t.Run("curl via connection refused", func(t *testing.T) {
		const cause = "Failed to connect to dependency.invalid port 443 via 127.0.0.1 after 0 ms: Could not connect to server"
		testQueueCheckProxyPauseAndResume(t, "curl: (7) "+cause, cause, "7")
	})
	t.Run("git via connection refused", func(t *testing.T) {
		const cause = "Failed to connect to dependency.invalid port 443 via 127.0.0.1 after 0 ms: Could not connect to server"
		testQueueCheckProxyPauseAndResume(t,
			"fatal: unable to access 'https://dependency.invalid/repo.git/': "+cause, cause, "128")
	})
}

func testQueueCheckProxyPauseAndResume(t *testing.T, diagnostic, cause, status string) {
	t.Helper()
	// The check failure's typed network evidence (407 needs-human, 504 and
	// connection-refused waitable) parks the delivery for the automatic
	// admission since issue #454, so the wait schedule is the test's, not the
	// one-minute default.
	t.Setenv("QUEUE_PROXY_DIAGNOSTIC", diagnostic)
	t.Setenv("QUEUE_PROXY_EXIT_STATUS", status)
	t.Setenv("QUEUE_PROXY_READY", filepath.Join(t.TempDir(), "ready"))
	f := newQueueEndToEndFixture(t, `if test ! -f "$QUEUE_PROXY_READY"; then
		printf '%s\n' "$QUEUE_PROXY_DIAGNOSTIC" "$https_proxy" >&2
		exit "$QUEUE_PROXY_EXIT_STATUS"
	fi
	if test -f "$QUEUE_ORDINARY_REPAIR"; then
		printf '%s\n' 'integration test expected 200, got 500' >&2
		exit 1
	fi`)
	f.repo.ProtectedBranches = []string{f.repo.BaseBranch}
	f.engine.ExternalBackoff = func(int) time.Duration { return time.Millisecond }
	f.engine.MergeQueue = mergequeue.New(f.db, mergequeue.Git{
		Root:  filepath.Join(f.root, "integrations"),
		Proxy: config.Proxy{URL: "http://queue-fixture-user:queue-fixture-password@127.0.0.1:1"},
	}, 2)
	head := f.commitCandidate("already reviewed")
	base := f.originBase()
	f.seedPR17()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.ResumeState = strictIssueBranch, 17, store.Merging
		task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, base
		task.CIRepairRounds = 1
	})
	admitted := f.claimMerging()
	if err := f.engine.Run(f.ctx, admitted); err != nil {
		t.Fatal(err)
	}
	parked, err := f.db.Task(f.ctx, admitted.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The typed network failure parks the delivery for the automatic
	// admission instead of raising a reconcile todo: the queued merge shape
	// keeps the reviewed identity and the budget counters untouched, and the
	// ordinary resume action carries no explicit consent.
	if parked.State != store.Queued || parked.ResumeState != store.Merging ||
		parked.ReviewedSHA != head || parked.ApprovedSHA != head || parked.ReviewedBaseSHA != base ||
		parked.Branch != admitted.Branch || parked.PRNumber != admitted.PRNumber ||
		parked.CIRepairRounds != admitted.CIRepairRounds || parked.PendingEffect != admitted.PendingEffect ||
		parked.PendingEffect != "" || parked.ReconcileAction != "resume" {
		t.Fatalf("proxy failure disturbed reviewed delivery: %+v", parked)
	}
	wait := parked.ExternalWait
	if wait == nil || wait.Phase != store.Merging || wait.Attempts != 1 ||
		parked.WaitEpisode == nil || parked.WaitDue != wait.NextAttemptAt {
		t.Fatalf("proxy failure wait bookkeeping: %+v episode=%+v", wait, parked.WaitEpisode)
	}
	if !strings.Contains(wait.Reason, "check blocked by network failure") ||
		!strings.Contains(wait.Reason, cause) || !strings.Contains(wait.Reason, "exit status "+status) ||
		strings.Contains(wait.Reason, "queue-fixture-") || strings.ContainsAny(wait.Reason, "\r\n") {
		t.Fatalf("unexpected parked cause: %q", wait.Reason)
	}
	if _, err := f.db.OpenAttention(f.ctx, admitted.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("proxy wait produced an attention (%v)", err)
	}
	req := queueRequest(f.repo, &admitted)
	entry, err := f.db.MergeQueueEntry(f.ctx, req.Lane, admitted.ID)
	if err != nil || entry.State != store.MergeQueued || entry.Head != head || entry.Ref != req.Ref ||
		entry.Candidate != "" || f.originBase() != base || f.host.issueCloseCalls != 0 ||
		f.leadCalls != 0 || f.reviews != 0 {
		t.Fatalf("delivery changed before recovery: entry=%+v err=%v Lead=%d reviews=%d closes=%d",
			entry, err, f.leadCalls, f.reviews, f.host.issueCloseCalls)
	}

	if err := os.WriteFile(os.Getenv("QUEUE_PROXY_READY"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// The automatic due admission re-enters the merge phase with the proxy
	// recovered; no /resume and no human attention were ever involved.
	time.Sleep(2 * time.Millisecond)
	resumed := f.claimMerging()
	if ordinary := os.Getenv("QUEUE_ORDINARY_REPAIR"); ordinary != "" {
		// With the proxy recovered but the check failing ordinarily, the
		// automatic attempt must take the ordinary repair route with its
		// budget: no second wait park, no remote write, and the reviewed
		// identity is cleared by the ordinary repair contract for candidate
		// rework.
		if err := os.WriteFile(ordinary, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := seedLeadActor(f.db, admitted.ID); err != nil {
			t.Fatal(err)
		}
		if resumed.ReviewedSHA != head || resumed.ApprovedSHA != head || resumed.ReviewedBaseSHA != base ||
			resumed.CIRepairRounds != admitted.CIRepairRounds || resumed.PendingEffect != "" {
			t.Fatalf("automatic admission re-admitted a different delivery: %+v", resumed)
		}
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatal(err)
		}
		repaired, err := f.db.Task(f.ctx, admitted.ID)
		if err != nil || repaired.State != store.Queued || repaired.ResumeState != store.Running ||
			repaired.CIRepairRounds != admitted.CIRepairRounds+1 ||
			repaired.ReviewedSHA != "" || repaired.ApprovedSHA != "" || repaired.ReviewedBaseSHA != "" ||
			repaired.PendingEffect != "" || repaired.ReconcileReason != "" {
			t.Fatalf("ordinary repair disturbed the route: %+v, %v", repaired, err)
		}
		entry, err := f.db.MergeQueueEntry(f.ctx, req.Lane, admitted.ID)
		if err != nil || entry.State != store.MergeRepair ||
			!strings.Contains(entry.Reason, "expected 200, got 500") {
			t.Fatalf("ordinary repair lost the queue entry cause: %+v, %v", entry, err)
		}
		if f.host.issueCloseCalls != 0 || f.leadCalls != 0 || f.reviews != 0 || f.originBase() != base {
			t.Fatalf("ordinary repair performed remote or target work: closes=%d lead=%d reviews=%d",
				f.host.issueCloseCalls, f.leadCalls, f.reviews)
		}
		return
	}
	if resumed.ReviewedSHA != head || resumed.ApprovedSHA != head || resumed.ReviewedBaseSHA != base ||
		resumed.CIRepairRounds != admitted.CIRepairRounds || resumed.PendingEffect != "" {
		t.Fatalf("automatic admission re-admitted a different delivery: %+v", resumed)
	}
	if err := f.engine.Run(f.ctx, resumed); err != nil {
		t.Fatal(err)
	}
	final, err := f.db.Task(f.ctx, admitted.ID)
	if err != nil || final.State != store.Merged || final.ReviewedSHA != head || final.PendingEffect != "" ||
		f.leadCalls != 0 || f.reviews != 0 || f.host.issueCloseCalls != 1 || f.host.mergeCalls != 0 {
		t.Fatalf("original delivery did not land: task=%+v err=%v Lead=%d reviews=%d closes=%d",
			final, err, f.leadCalls, f.reviews, f.host.issueCloseCalls)
	}
	f.git(f.origin, "merge-base", "--is-ancestor", head, f.originBase())
}

// testQueueCheckAmbiguousTimeoutOrdinaryRepair pins the Runner route for a
// generic curl connect timeout under a configured proxy: without route
// evidence it takes the ordinary, budget-bounded repair route instead of
// the proxy pause — no reconcile attention, no pending write, no remote
// work. The queue entry stays repair-terminal for the exact reviewed head,
// so an explicit resubmission replays the stored repair without rerunning
// the check (no probe, no retry).
func testQueueCheckAmbiguousTimeoutOrdinaryRepair(t *testing.T, diagnostic, status string) {
	t.Helper()
	t.Setenv("QUEUE_PROXY_DIAGNOSTIC", diagnostic)
	t.Setenv("QUEUE_PROXY_EXIT_STATUS", status)
	t.Setenv("QUEUE_PROXY_READY", filepath.Join(t.TempDir(), "ready"))
	t.Setenv("QUEUE_CHECK_RUNS", filepath.Join(t.TempDir(), "runs"))
	f := newQueueEndToEndFixture(t, `printf 'run\n' >> "$QUEUE_CHECK_RUNS"
	printf '%s\n' "$QUEUE_PROXY_DIAGNOSTIC" >&2
	exit "$QUEUE_PROXY_EXIT_STATUS"`)
	f.repo.ProtectedBranches = []string{f.repo.BaseBranch}
	f.engine.MergeQueue = mergequeue.New(f.db, mergequeue.Git{
		Root:  filepath.Join(f.root, "integrations"),
		Proxy: config.Proxy{URL: "http://queue-fixture-user:queue-fixture-password@127.0.0.1:1"},
	}, 2)
	head := f.commitCandidate("already reviewed")
	base := f.originBase()
	f.seedPR17()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.ResumeState = strictIssueBranch, 17, store.Merging
		task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, base
		task.CIRepairRounds = 1
	})
	if err := seedLeadActor(f.db, f.taskID); err != nil {
		t.Fatal(err)
	}
	admitted := f.claimMerging()
	if err := f.engine.Run(f.ctx, admitted); err != nil {
		t.Fatal(err)
	}
	repaired, err := f.db.Task(f.ctx, admitted.ID)
	if err != nil || repaired.State != store.Queued || repaired.ResumeState != store.Running ||
		repaired.CIRepairRounds != admitted.CIRepairRounds+1 ||
		repaired.ReviewedSHA != "" || repaired.ApprovedSHA != "" || repaired.ReviewedBaseSHA != "" ||
		repaired.PendingEffect != "" || repaired.ReconcileReason != "" {
		t.Fatalf("ambiguous timeout did not take the ordinary repair route: %+v, %v", repaired, err)
	}
	if _, attnErr := f.db.OpenAttention(f.ctx, admitted.ID); !errors.Is(attnErr, store.ErrNotFound) {
		t.Fatalf("ambiguous timeout must not raise a reconcile attention: %v", attnErr)
	}
	req := queueRequest(f.repo, &admitted)
	entry, err := f.db.MergeQueueEntry(f.ctx, req.Lane, admitted.ID)
	if err != nil || entry.State != store.MergeRepair || entry.Head != head || entry.Candidate != "" ||
		!strings.Contains(entry.Reason, diagnostic) {
		t.Fatalf("ambiguous timeout lost the preserved delivery: %+v, %v", entry, err)
	}
	if f.host.issueCloseCalls != 0 || f.leadCalls != 0 || f.reviews != 0 || f.originBase() != base {
		t.Fatalf("ambiguous timeout performed remote or target work: closes=%d lead=%d reviews=%d",
			f.host.issueCloseCalls, f.leadCalls, f.reviews)
	}
	// Repair is terminal for the exact reviewed head: resubmission replays
	// the stored repair and must not rerun the check. The replay request
	// skips the managed approval gate because the ordinary repair contract
	// already cleared the task's review identity.
	replay := req
	replay.RequireApproval = false
	if _, err := f.engine.MergeQueue.Submit(f.ctx, replay); !errors.Is(err, mergequeue.ErrNeedsRepair) ||
		!strings.Contains(err.Error(), diagnostic) {
		t.Fatalf("resubmission did not replay the stored repair: %v", err)
	}
	runs, err := os.ReadFile(os.Getenv("QUEUE_CHECK_RUNS"))
	if err != nil || string(runs) != "run\n" {
		t.Fatalf("repair replay reran the check: %q, %v", runs, err)
	}
}

// Replay #520 with a real Git target. The host can change its result after
// the Reviewer starts or only once the local integration command has passed.
func TestQueueHostedCIGates(t *testing.T) {
	for _, stage := range []string{"review", "publish"} {
		for _, state := range []string{"failed", "pending"} {
			t.Run(stage+"/"+state, func(t *testing.T) {
				f := newQueueEndToEndFixture(t, "test -f readme.txt")
				base := f.originBase()
				f.repo.MaxCIRepairRounds = 0
				f.engine.CIWaitLimit = 100 * time.Millisecond
				f.engine.CIPollInterval = time.Millisecond
				f.engine.CIWaitRecheck = func(int) time.Duration { return time.Nanosecond }
				checks := &pendingHost{checks: "green"}
				f.engine.GitHub = &flipHost{strictPRHost: f.host, host: checks}
				queue := f.engine.MergeQueue.(*mergequeue.Queue)
				publishes := 0
				queue.BeforeManagedPublish = func(ctx context.Context, entry store.MergeQueueEntry) error {
					publishes++
					if stage == "publish" && publishes == 1 {
						checks.set(state)
					}
					return f.engine.CheckQueuedReviewIssue(ctx, entry)
				}
				if stage == "review" {
					checks.set("pending")
					f.driftOnReview = func(int) bool { checks.set(state); return false }
				}
				var blocked store.Task
				for i := 0; i < 4; i++ {
					task := f.claimQueued()
					f.taskID = task.ID
					if err := f.engine.Run(f.ctx, task); err != nil {
						t.Fatal(err)
					}
					var err error
					blocked, err = f.db.Task(f.ctx, task.ID)
					if err != nil {
						t.Fatal(err)
					}
					if blocked.State != store.Queued || blocked.CIWait != nil {
						break
					}
				}
				if f.originBase() != base || f.host.issueCloseCalls != 0 || f.reviews != 1 || (stage == "review" && publishes != 0) || (stage == "publish" && publishes != 1) {
					t.Fatalf("CI did not stop delivery: state=%s reviews=%d admissions=%d closed=%d", blocked.State, f.reviews, publishes, f.host.issueCloseCalls)
				}
				if state == "failed" {
					if blocked.State != store.NeedsInput || blocked.ReviewedSHA != "" || blocked.CIWait != nil {
						t.Fatalf("no CI failure handoff: %s %s", blocked.State, blocked.ReconcileReason)
					}
					return
				}
				if blocked.CIWait == nil || blocked.ResumeState != store.Reviewing {
					t.Fatalf("missing CI wait: %s %s", blocked.State, blocked.ReconcileReason)
				}
				checks.set("green")
				f.engine.GitHub = gitQueueIssueAdapter{f.host}
				final := f.dispatch()
				if final.State != store.Merged || f.reviews != 1 || f.host.issueCloseCalls != 1 || f.originBase() == base {
					t.Fatalf("green resume: %s %s reviews=%d", final.State, final.ReconcileReason, f.reviews)
				}
			})
		}
	}
}

func TestQueueHostedCIFailureRepairsBeforePush(t *testing.T) {
	f := newQueueEndToEndFixture(t, "test -f readme.txt")
	base := f.originBase()
	var first string
	queue := f.engine.MergeQueue.(*mergequeue.Queue)
	queue.BeforeManagedPublish = func(ctx context.Context, entry store.MergeQueueEntry) error {
		if first == "" {
			first = entry.Head
			f.host.pr.ChecksGreen = false
			f.host.pr.Checks = []merge.CheckEvidence{{Name: "apps-daemon", Status: "COMPLETED", Conclusion: "FAILURE"}}
		}
		return f.engine.CheckQueuedReviewIssue(ctx, entry)
	}
	f.onLeadEntry = func(call int, task store.Task) {
		if call == 2 {
			if task.CIRepairRounds != 1 || task.ReviewedSHA != "" || f.originBase() != base || f.host.issueCloseCalls != 0 {
				t.Fatalf("bad failure handoff: rounds=%d reviewed=%s", task.CIRepairRounds, task.ReviewedSHA)
			}
			f.host.pr.ChecksGreen = true
			f.host.pr.Checks = nil
		}
	}
	final := f.dispatch()
	if final.State != store.Merged || first == "" || final.ReviewedSHA == first || f.leadCalls != 2 || f.reviews != 2 || f.host.issueCloseCalls != 1 {
		t.Fatalf("delivery state=%s reason=%s leads=%d reviews=%d", final.State, final.ReconcileReason, f.leadCalls, f.reviews)
	}
	if got := f.git(f.origin, "show", "refs/heads/main:readme.txt"); got != "fixed" {
		t.Fatalf("landed content %q", got)
	}
}

type queueGateHost struct {
	*queueGitHub
	pr  merge.PullRequest
	err error
}

func (h queueGateHost) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return h.pr, h.err
}

func TestQueueHostedCIFinalSnapshot(t *testing.T) {
	f := newQueueFixture(t, "manual")
	f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
	task := f.seedMergingTask(true)
	entry := queueLaneEntry(f, task, store.MergeQueued)
	pr, err := f.host.GetPR(f.ctx, f.repo, task.PRNumber)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*queueGateHost)
	}{
		{"moved head", func(h *queueGateHost) { h.pr.HeadSHA = strings.Repeat("f", 40) }},
		{"different target", func(h *queueGateHost) { h.pr.BaseBranch = "other" }},
		{"closed", func(h *queueGateHost) { h.pr.State = "closed" }},
		{"draft", func(h *queueGateHost) { h.pr.IsDraft = true }},
		{"failed read", func(h *queueGateHost) { h.err = errors.New("connection refused\nAuthorization: Bearer fixture-secret") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := queueGateHost{queueGitHub: f.host, pr: pr}
			tc.mutate(&host)
			f.engine.GitHub = host
			err := f.engine.CheckQueuedReviewIssue(f.ctx, entry)
			if err == nil || errors.Is(err, mergequeue.ErrHostedChecksNotGreen) || strings.ContainsAny(err.Error(), "\n\r") || strings.Contains(err.Error(), "fixture-secret") || f.load().State != store.Merging {
				t.Fatalf("invalid snapshot accepted or misrouted: %v", err)
			}
		})
	}
}

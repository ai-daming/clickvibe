package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// The joined #516 regression drives the native Claude terminal JSON (the
// incident: HTTP 429, provider code 1302, no verdict) through the REAL
// Claude driver protocol and the real detached review entry — the mock
// agent is this test binary speaking native stream-json
// (runMockClaudeAgent in driver_detached_test.go) — and on through the
// durable wait and the due admission, so no synthetic typed error stands
// in for the driver anywhere in the joined lifecycle.

// driverIdentityRecorder keeps the shim metadata of every fixture driver
// the review entry launches, so a test can prove the parked-away turn's
// child and shim were actually closed.
type driverIdentityRecorder struct {
	mu      sync.Mutex
	drivers []*stdioDriver
}

func (r *driverIdentityRecorder) record(d *stdioDriver) {
	r.mu.Lock()
	r.drivers = append(r.drivers, d)
	r.mu.Unlock()
}

// allExited reports each recorded driver's shim and child liveness after
// the fact, in launch order. Liveness is polled briefly: a verified close
// acks the exit before the process table is reaped, so the assertion is
// on the settled state, never on one scheduling instant.
func (r *driverIdentityRecorder) allExited(t *testing.T) []string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	states := make([]string, 0, len(r.drivers))
	for _, d := range r.drivers {
		meta, ok := d.detachedMeta()
		if !ok {
			states = append(states, "no-meta")
			continue
		}
		states = append(states, "child="+settledExit(t, meta.ChildPID, meta.ChildStartTime)+
			"/shim="+settledExit(t, meta.ShimPID, meta.ShimStartTime))
	}
	return states
}

// settledExit polls one recorded process until it is gone or the bounded
// window expires; the window is only reachable on a leaked process.
func settledExit(t *testing.T, pid int, marker string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		live, err := sysproc.ProcessMatches(t.Context(), pid, marker)
		if err != nil {
			t.Fatalf("check fixture process %d: %v", pid, err)
		}
		if !live {
			return "exited"
		}
		if time.Now().After(deadline) {
			return "live"
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newClaudeReviewFixture rewires the standard reviewer fixture to the
// native Claude backend and a real detached shim whose child is this test
// binary running the Claude mock. script is the CV_MOCK_CLAUDE_SCRIPT
// consumed one step per reviewer prompt across the fresh child processes,
// so the first turn can fail with the native rate-limit envelope and the
// admitted turn deliver the structured verdict. The journal-backed mock
// makes every prompt observable to the test.
func newClaudeReviewFixture(t *testing.T, script string) (*Engine, store.Task, config.Repo,
	*fakeReviewWorktrees, string, *driverIdentityRecorder, func() int) {
	t.Helper()
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	repo.Roles.Reviewer = config.Role{Backend: config.BackendClaude, Model: "claude-join-fixture"}
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	t.Setenv("CV_MOCK_AGENT", "claude")
	t.Setenv("CV_MOCK_CLAUDE_SCRIPT", script)
	journal := filepath.Join(t.TempDir(), "claude-mock", "prompts.log")
	t.Setenv("CV_MOCK_CLAUDE_JOURNAL", journal)
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	recorder := &driverIdentityRecorder{}
	base := NewDetachedSessions(CLI{}, runtimeDir, testBin)
	inner := base.New
	engine.Detached = &DetachedSessions{
		New: func(id ShimIdentity) DetachableSession {
			drv := inner(id).(*stdioDriver)
			drv.transport.childPath = testBin
			drv.transport.childArgs = []string{} // the mock agent needs no CLI args
			recorder.record(drv)
			return drv
		},
		Attach: base.Attach,
	}
	prompts := func() int {
		data, err := os.ReadFile(journal)
		if err != nil {
			if os.IsNotExist(err) {
				return 0
			}
			t.Fatalf("read mock journal: %v", err)
		}
		n := 0
		for _, l := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(l) != "" {
				n++
			}
		}
		return n
	}
	return engine, task, repo, worktrees, wsDir, recorder, prompts
}

// claudeJoinHost mirrors the shared takeover host so the review entry's
// Issue and PR gates resolve against fixture snapshots.
func claudeJoinHost(engine *Engine, repo config.Repo, task store.Task) *takeoverGitHub {
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue:            issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"},
	}
	host.pr.SameRepositoryHead = true
	return host
}

// queuedAuditEvents reads the durable audit outbox. With no Publisher
// attached these are queued review events, not published milestones: the
// test proves the park queued none and the applied verdict queued exactly
// one.
func queuedAuditEvents(t *testing.T, engine *Engine) []store.AuditEvent {
	t.Helper()
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil {
		t.Fatalf("read audit outbox: %v", err)
	}
	return events
}

// reopenReviewStore closes the fixture's on-disk store while the task is
// parked and opens the same database file again, discarding every
// in-memory Store handle the daemon held. What survives is only the
// durable row: the restart assertions therefore read the reopened store.
func reopenReviewStore(t *testing.T, engine *Engine, wsDir string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(filepath.Dir(wsDir)), "state.sqlite")
	if err := engine.Store.Close(); err != nil {
		t.Fatalf("close parked store: %v", err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatalf("reopen parked store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	engine.Store = reopened
}

// fixtureWaitDue is the isolated fixture's controlled due instant: far in
// the past so the product's own due gate in Claim admits the reopened
// wait without sleeping on the wall clock. Writing it is fixture control of
// the persisted row, never a product retry-now action.
var fixtureWaitDue = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

// setFixtureWaitDue pins the parked wait's persisted due instant so the
// product due gate, not the wall clock and not retry-now, decides admission.
func setFixtureWaitDue(t *testing.T, engine *Engine, taskID string) store.Task {
	t.Helper()
	var updated store.Task
	err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		if current.ExternalWait == nil || current.WaitDue.IsZero() {
			return errors.New("fixture wait is not parked")
		}
		current.ExternalWait.NextAttemptAt = fixtureWaitDue
		current.WaitDue = fixtureWaitDue
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		t.Fatalf("pin fixture due instant: %v", err)
	}
	return updated
}

// scratchGone proves the parked-away turn's scratch checkout was removed.
func scratchGone(t *testing.T, wsDir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(filepath.Dir(wsDir), ".reviews", filepath.Base(wsDir)+"-review1"))
	if err == nil {
		return false
	}
	if os.IsNotExist(err) {
		return true
	}
	t.Fatalf("stat review scratch: %v", err)
	return false
}

// TestJoinedClaudeRateLimitWaitsThenReviews replays the #516 incident end
// to end through the real Claude driver: the first turn's native
// 429/1302 terminal result with no verdict parks the task on the durable
// external-wait substrate — no takeover, no slot, no round, no queued
// audit event — the old driver, scratch and continuation are cleaned up,
// the parked store is actually closed and reopened, the fixture's
// controlled due instant admits the wait through the product due gate into
// the ordinary review entry, and the fresh structured verdict is applied
// exactly once with one queued review audit event.
func TestJoinedClaudeRateLimitWaitsThenReviews(t *testing.T) {
	engine, task, repo, worktrees, wsDir, drivers, prompts := newClaudeReviewFixture(t, "limit1302,verdict")
	ctx := t.Context()
	engine.GitHub = claudeJoinHost(engine, repo, task)
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.ResumeState != store.Reviewing {
		t.Fatalf("native 429/1302 did not park for a durable wait: %+v (%v)", parked, err)
	}
	if parked.ExternalWait == nil || parked.ExternalWait.Class != store.WaitClassWaitable ||
		parked.WaitEpisode == nil || parked.WaitEpisode.CauseKey != reviewerRateLimitCauseKey ||
		parked.WaitEpisode.Attempts != 1 || parked.WaitEpisode.ModelRetryAttempts != 1 ||
		parked.WaitDue.IsZero() {
		t.Fatalf("parked wait lost the durable model bookkeeping: %+v", parked)
	}
	if parked.ReviewRounds != 0 || parked.CIRepairRounds != 0 || parked.BaseDriftRounds != 0 {
		t.Fatalf("the wait consumed a round budget: %+v", parked)
	}
	if parked.ReviewedSHA != "" || parked.ApprovedSHA != "" || parked.ReviewReport != "" {
		t.Fatalf("the wait signed evidence for the rejected turn: %+v", parked)
	}
	if attention, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the temporary wait created an attention: %+v (%v)", attention, err)
	}
	if active, err := engine.Store.ActiveCount(ctx); err != nil || active != 0 {
		t.Fatalf("the parked wait holds an execution slot: %d (%v)", active, err)
	}
	if runs, err := engine.Store.Runs(ctx, task.ID, false); err != nil || len(runs) != 1 ||
		runs[0].Status != "failed" || !strings.Contains(runs[0].Summary, "429") {
		t.Fatalf("the old run is not durably finished: %+v (%v)", runs, err)
	}
	if got := queuedAuditEvents(t, engine); len(got) != 0 {
		t.Fatalf("the wait queued review audit events: %+v", got)
	}
	if states := drivers.allExited(t); len(states) != 1 || states[0] != "child=exited/shim=exited" {
		t.Fatalf("the parked-away driver was not closed: %v", states)
	}
	if !scratchGone(t, wsDir) || worktrees.cleanups == 0 {
		t.Fatalf("the parked-away scratch survived: cleanups=%d", worktrees.cleanups)
	}
	if got := prompts(); got != 1 {
		t.Fatalf("rejected turn prompts = %d, want exactly 1", got)
	}
	// Claim ownership: before the due instant the wait is not claimable.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("the not-yet-due wait was claimed: ok=%t (%v)", ok, err)
	}
	// A real restart while parked: close the on-disk store and reopen the
	// same database file, so only the durable row survives. The parked due
	// instant and the model retry budget must come back unchanged.
	reopenReviewStore(t, engine, wsDir)
	reopened, err := engine.Store.Task(ctx, task.ID)
	if err != nil || reopened.State != store.Queued || reopened.ResumeState != store.Reviewing ||
		reopened.ExternalWait == nil || reopened.WaitEpisode == nil ||
		reopened.WaitEpisode.CauseKey != reviewerRateLimitCauseKey ||
		reopened.WaitEpisode.Attempts != 1 || reopened.WaitEpisode.ModelRetryAttempts != 1 ||
		!reopened.WaitDue.Equal(parked.WaitDue) || !reopened.WaitDue.After(time.Now().UTC()) {
		t.Fatalf("reopened store lost the parked due instant or budget: %+v (was due %s, attempts %d) (%v)",
			reopened, parked.WaitDue, parked.WaitEpisode.ModelRetryAttempts, err)
	}
	if reopened.WaitEpisode.ModelFirstFailedAt.IsZero() ||
		!reopened.WaitEpisode.ModelFirstFailedAt.Equal(parked.WaitEpisode.ModelFirstFailedAt) {
		t.Fatalf("reopened store lost the model episode first failure: %+v", reopened.WaitEpisode)
	}
	// The reopened store still refuses admission before the persisted due
	// instant.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("the reopened not-yet-due wait was claimed: ok=%t (%v)", ok, err)
	}
	// Pin the isolated fixture's due instant and let the product's own due
	// gate admit it: no sleep, no retry-now advance.
	if pinned := setFixtureWaitDue(t, engine, task.ID); !pinned.WaitDue.Equal(fixtureWaitDue) ||
		pinned.WaitEpisode == nil || pinned.WaitEpisode.ModelRetryAttempts != 1 {
		t.Fatalf("fixture due instant was not pinned: %+v", pinned)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing || claimed.ExternalWait != nil ||
		claimed.WaitEpisode == nil || claimed.WaitEpisode.ModelRetryAttempts != 1 ||
		!claimed.WaitDue.IsZero() {
		t.Fatalf("the due wait was not admitted back into reviewing: %+v/%t (%v)", claimed, ok, err)
	}
	// Duplicate admission is refused: the claimed row is no longer queued.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("a due wait was admitted twice: ok=%t (%v)", ok, err)
	}
	// The second attempt succeeds through the same real driver and entry.
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	done, err := engine.Store.Task(ctx, task.ID)
	if err != nil || done.State != store.ReadyToMerge ||
		done.ReviewedSHA != reviewCandidateHEAD || done.ReviewRounds != 1 {
		t.Fatalf("the admitted verdict was not applied exactly once: %+v (%v)", done, err)
	}
	// The structured-output path stores the canonical verdict object; the
	// applied decision must equal the fixture verdict semantically.
	var stored, want map[string]any
	if err := json.Unmarshal([]byte(done.ReviewReport), &stored); err != nil {
		t.Fatalf("stored verdict: %v", err)
	}
	if err := json.Unmarshal([]byte(approveVerdictText()), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, want) {
		t.Fatalf("stored verdict = %v, want %v", stored, want)
	}
	if done.WaitEpisode != nil || done.ExternalWait != nil || !done.WaitDue.IsZero() {
		t.Fatalf("success did not clear the wait episode: %+v", done)
	}
	runs, err := engine.Store.Runs(ctx, task.ID, false)
	if err != nil || len(runs) != 2 || runs[0].Status != "failed" || runs[1].Status != "done" {
		t.Fatalf("runs after the retry: %+v (%v)", runs, err)
	}
	// Publication is just one queued review audit event here (the
	// publisher is not running), carrying the accepted verdict's run marker,
	// approved decision and the candidate/round evidence.
	events := queuedAuditEvents(t, engine)
	wantKey := "review/run=" + fmt.Sprint(runs[1].ID)
	if len(events) != 1 || events[0].Kind != "review" || events[0].Key != wantKey ||
		events[0].Decision != store.AuditApprove ||
		!strings.Contains(events[0].Evidence, reviewCandidateHEAD) ||
		!strings.Contains(events[0].Evidence, `"round":1`) {
		t.Fatalf("the verdict queued the wrong review audit events: %+v (want %s)", events, wantKey)
	}
	if got := prompts(); got != 2 {
		t.Fatalf("review prompts across the episode = %d, want 2", got)
	}
	if states := drivers.allExited(t); len(states) != 2 || states[0] != "child=exited/shim=exited" ||
		states[1] != "child=exited/shim=exited" {
		t.Fatalf("drivers were not closed after the episode: %v", states)
	}
}

// TestJoinedClaude1308KeepsHumanTakeover pins the companion classification
// on the same native driver: the 1308 five-hour quota envelope is a 429
// that must never park for a short retry — the ordinary review_takeover
// human path stays, and no wait episode or extra publication appears.
func TestJoinedClaude1308KeepsHumanTakeover(t *testing.T) {
	engine, task, repo, worktrees, wsDir, drivers, prompts := newClaudeReviewFixture(t, "limit1308")
	ctx := t.Context()
	engine.GitHub = claudeJoinHost(engine, repo, task)
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, _, attention, err := engine.Store.TaskDetails(ctx, task.ID)
	if err != nil || current.State != store.NeedsInput || attention == nil ||
		attention.ReviewTakeover() == nil {
		t.Fatalf("native 1308 did not keep the human takeover: %+v, %+v (%v)", current, attention, err)
	}
	if current.WaitEpisode != nil || current.ExternalWait != nil || !current.WaitDue.IsZero() ||
		current.ResumeState != store.Reviewing {
		t.Fatalf("the long-window quota took the temporary-wait path: %+v", current)
	}
	if current.ReviewRounds != 0 || current.CIRepairRounds != 0 || current.BaseDriftRounds != 0 {
		t.Fatalf("the takeover consumed a round budget: %+v", current)
	}
	if got := queuedAuditEvents(t, engine); len(got) != 0 {
		t.Fatalf("the takeover queued review audit events: %+v", got)
	}
	if states := drivers.allExited(t); len(states) != 1 || states[0] != "child=exited/shim=exited" {
		t.Fatalf("the takeover driver was not closed: %v", states)
	}
	if got := prompts(); got != 1 {
		t.Fatalf("takeover turn prompts = %d, want exactly 1", got)
	}
}

// TestJoinedClaudeWaitCancelClosesEpisode cancels a parked native-wait
// task: the wait episode closes durably, admission stays refused, and no
// further reviewer prompt or publication is produced.
func TestJoinedClaudeWaitCancelClosesEpisode(t *testing.T) {
	engine, task, repo, worktrees, wsDir, _, prompts := newClaudeReviewFixture(t, "limit1302")
	ctx := t.Context()
	engine.GitHub = claudeJoinHost(engine, repo, task)
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Store.Task(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, "cancel", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, err := engine.Store.Task(ctx, task.ID)
	if err != nil || cancelled.State != store.Cancelled || cancelled.WaitEpisode != nil ||
		cancelled.ExternalWait != nil || !cancelled.WaitDue.IsZero() {
		t.Fatalf("the parked native wait was not cancellable: %+v (%v)", cancelled, err)
	}
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err == nil {
		t.Fatalf("a cancelled task advanced its wait")
	}
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("a cancelled task was admitted: ok=%t (%v)", ok, err)
	}
	if got := queuedAuditEvents(t, engine); len(got) != 0 {
		t.Fatalf("cancellation queued review audit events: %+v", got)
	}
	if got := prompts(); got != 1 {
		t.Fatalf("prompts after cancellation = %d, want the single rejected turn", got)
	}
}

// TestJoinedClaudeVerdictQuotingLimitApplies covers the #491 shape on the
// same native driver: a successful review whose report merely quotes the
// 429/1302 envelope is a valid verdict — it is applied once and never
// re-queued as a rate-limit retry.
func TestJoinedClaudeVerdictQuotingLimitApplies(t *testing.T) {
	engine, task, repo, worktrees, wsDir, drivers, prompts := newClaudeReviewFixture(t, "verdict1302text")
	ctx := t.Context()
	engine.GitHub = claudeJoinHost(engine, repo, task)
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	done, err := engine.Store.Task(ctx, task.ID)
	if err != nil || done.State != store.ReadyToMerge || done.ReviewedSHA != reviewCandidateHEAD ||
		done.ReviewRounds != 1 {
		t.Fatalf("the verdict quoting the envelope was not applied: %+v (%v)", done, err)
	}
	if done.WaitEpisode != nil || done.ExternalWait != nil || !done.WaitDue.IsZero() {
		t.Fatalf("a quoted envelope started a rate-limit wait: %+v", done)
	}
	runs, err := engine.Store.Runs(ctx, task.ID, false)
	if err != nil || len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("quoted-envelope runs: %+v (%v)", runs, err)
	}
	wantKey := "review/run=" + fmt.Sprint(runs[0].ID)
	if events := queuedAuditEvents(t, engine); len(events) != 1 || events[0].Kind != "review" ||
		events[0].Key != wantKey || events[0].Decision != store.AuditApprove ||
		!strings.Contains(events[0].Evidence, reviewCandidateHEAD) {
		t.Fatalf("queued review audit events after the quoted-envelope verdict: %+v (want %s)", events, wantKey)
	}
	if got := prompts(); got != 1 {
		t.Fatalf("prompts = %d, want exactly 1", got)
	}
	if states := drivers.allExited(t); len(states) != 1 || states[0] != "child=exited/shim=exited" {
		t.Fatalf("driver was not closed: %v", states)
	}
}

// TestJoinedClaudeWaitBaseDriftRoutesNormally advances the target baseline
// while the native wait is parked: the old baseline is never signed, and
// the due admission re-enters the ordinary review entry, which takes the
// normal base-drift ROUTING — one drift round back to the Lead with one
// queued base-branch-stale Lead event. No review runs on the refreshed
// candidate here and no verdict exists for it.
func TestJoinedClaudeWaitBaseDriftRoutesNormally(t *testing.T) {
	engine, task, repo, worktrees, wsDir, _, prompts := newClaudeReviewFixture(t, "limit1302,verdict")
	ctx := t.Context()
	engine.GitHub = claudeJoinHost(engine, repo, task)
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.WaitEpisode == nil {
		t.Fatalf("native 429/1302 did not park: %+v (%v)", parked, err)
	}
	// The target baseline advances past the frozen base while parked.
	worktrees.fetchSHA = reviewMovedBase
	// Pin the isolated fixture due instant and let the product due gate
	// admit the reopened wait without a wall-clock sleep or retry-now.
	setFixtureWaitDue(t, engine, task.ID)
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing {
		t.Fatalf("the due wait was not admitted: %+v/%t (%v)", claimed, ok, err)
	}
	// The ordinary review entry — the same one the admission re-enters —
	// routes the drifted base back to the Lead before any reviewer work.
	if err := engine.review(ctx, &claimed, repo); err != nil {
		t.Fatalf("drifted review entry: %v", err)
	}
	drifted, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if drifted.State != store.Running || drifted.ResumeState != "" || drifted.BaseDriftRounds != 1 ||
		drifted.ReviewRounds != 0 || drifted.ReviewedSHA != "" || drifted.ApprovedSHA != "" ||
		drifted.ReviewedBaseSHA != "" || drifted.ReviewReport != "" {
		t.Fatalf("the advanced baseline did not take the normal drift routing: %+v", drifted)
	}
	// The drift routing queued exactly one base-branch-stale Lead event
	// naming the frozen and moved bases.
	messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 || messages[0].Kind != store.MailboxBaseBranchStale {
		t.Fatalf("drift routing did not queue one Lead event: %+v (%v)", messages, err)
	}
	var event baseDriftEvent
	if err := json.Unmarshal(messages[0].Payload, &event); err != nil ||
		event.FrozenSHA != reviewFrozenBase || event.LatestSHA != reviewMovedBase {
		t.Fatalf("drift routing event = %+v (%v)", event, err)
	}
	if runs, err := engine.Store.Runs(ctx, task.ID, false); err != nil || len(runs) != 1 {
		t.Fatalf("the drift routing started reviewer work: %+v (%v)", runs, err)
	}
	if got := prompts(); got != 1 {
		t.Fatalf("stale evidence was re-reviewed after drift: prompts=%d", got)
	}
	if got := queuedAuditEvents(t, engine); len(got) != 0 {
		t.Fatalf("the drift routing queued review audit events: %+v", got)
	}
}

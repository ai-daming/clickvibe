package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// Issue #490 regression. On 2026-12-14 three tasks paused for a human
// /resume because their first base fetch failed with
//
//	fatal: unable to access 'https://github.com/…/…': Send failure: Broken pipe
//
// (attempt=1 exit=128, stderr complete) and the shared classifier read the
// transport interruption as deterministic, so the waitable ladder never
// opened. These tests replay that exact record through the existing
// strictFixture host/worktrees harness (a real local origin, real Worktrees
// Git, the pre-existing fake reviewer/Lead) with one hermetic git shim that
// fails fetch attempts — no network, no production changes. Against the
// original classifier the tests are expected red; the gitexec prerequisite
// turns them green without changing this file.

// brokenPipeStderr is the historical first-fetch record verbatim: a URL the
// redaction paths must fold and the trailing transport reason the evidence
// must keep.
const brokenPipeStderr = "fatal: unable to access 'https://github.com/octo/demo.git/': Send failure: Broken pipe"

// brokenPipeShimTemplate fronts the real git with a shim that fails its
// first broken_until fetch attempts with the historical record and counts
// every fetch and push invocation. Non-fetch verbs and later fetches exec
// the real git, so a recovered fetch is a real local fetch against the
// fixture origin and a push is a real write.
const brokenPipeShimTemplate = `#!/bin/sh
REAL_GIT="__REAL_GIT__"
STATE="__STATE__"
sub=""
skip=0
for a in "$@"; do
	if [ "$skip" = "1" ]; then skip=0; continue; fi
	case "$a" in
	-c) skip=1 ;;
	-*) ;;
	*) sub="$a"; break ;;
	esac
done
if [ "$sub" = "fetch" ] || [ "$sub" = "push" ]; then
	n=0
	if [ -f "$STATE/count-$sub" ]; then n=$(cat "$STATE/count-$sub"); fi
	n=$((n+1))
	printf '%s' "$n" > "$STATE/count-$sub"
	if [ "$sub" = "fetch" ]; then
		broken=0
		if [ -f "$STATE/broken_until" ]; then broken=$(cat "$STATE/broken_until"); fi
		if [ "$n" -le "$broken" ]; then
			f=0
			if [ -f "$STATE/failed-fetch" ]; then f=$(cat "$STATE/failed-fetch"); fi
			f=$((f+1))
			printf '%s' "$f" > "$STATE/failed-fetch"
			printf '%s\n' "__STDERR__" 1>&2
			exit 128
		fi
	fi
fi
exec "$REAL_GIT" "$@"
`

// brokenPipeShim is the on-disk state of one installed shim.
type brokenPipeShim struct{ state string }

// installBrokenPipeShim prepends the faulting git shim to PATH. brokenUntil
// fetch attempts fail with the historical record; push is never faulted.
func installBrokenPipeShim(t *testing.T, brokenUntil int) *brokenPipeShim {
	t.Helper()
	realGit, err := execLookPath(t)
	if err != nil {
		t.Fatalf("resolve real git before PATH override: %v", err)
	}
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "broken_until"), []byte(strconv.Itoa(brokenUntil)), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("__REAL_GIT__", realGit, "__STATE__", state,
		"__STDERR__", brokenPipeStderr).Replace(brokenPipeShimTemplate)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &brokenPipeShim{state: state}
}

// count reads one shim counter; a missing counter is zero.
func (s *brokenPipeShim) count(t *testing.T, name string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.state, name))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("read shim counter %s: %v", name, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse shim counter %s: %v", name, err)
	}
	return n
}

func (s *brokenPipeShim) fetches(t *testing.T) int { return s.count(t, "count-fetch") }
func (s *brokenPipeShim) pushes(t *testing.T) int  { return s.count(t, "count-push") }
func (s *brokenPipeShim) failedFetches(t *testing.T) int {
	return s.count(t, "failed-fetch")
}

// recover clears the injected fetch fault so later fetches exec the real git.
// It updates the already-installed shim instead of nesting a second shim,
// which would resolve the first shim as its "real" git binary.
func (s *brokenPipeShim) recover(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.state, "broken_until"), []byte("0"), 0o600); err != nil {
		t.Fatalf("clear shim fault: %v", err)
	}
}

// shortFetchLadder keeps the base fetch's retry shape (two backoffs) while
// running in milliseconds.
func shortFetchLadder() *[2]time.Duration {
	delays := [2]time.Duration{time.Millisecond, time.Millisecond}
	return &delays
}

// TestBrokenPipeTransportEvidenceClassifiesWaitable pins the shared class
// agreement: the historical Broken pipe record is a transport interruption,
// so ClassifyEvidence and IsTransientReadFailure — the two public callers
// the runner and merge-queue paths read — must both read it as
// waitable/transient, in its direct and curl-RPC framings. Cancellation keeps
// its existing concrete coverage in gitexec; this case only pins the cause.
func TestBrokenPipeTransportEvidenceClassifiesWaitable(t *testing.T) {
	for _, record := range []string{
		brokenPipeStderr,
		"error: RPC failed; curl 55 Send failure: Broken pipe",
	} {
		if got := gitexec.ClassifyEvidence(record); got != gitexec.FailureWaitable {
			t.Fatalf("ClassifyEvidence(%q) = %q, want waitable", record, got)
		}
		if !gitexec.IsTransientReadFailure(record) {
			t.Fatalf("IsTransientReadFailure(%q) = false, want true", record)
		}
	}
}

// TestBrokenPipeDevelopmentPreparationRecoversFreshBase covers the
// development preparation fetch step: Worktrees.Prepare is the exact call
// the development phase (leadRun) makes, and its base fetch is the one the
// 2026-12-14 incident lost. The existing strictFixture development dispatch
// covers the phase around it; this case pins the fetch boundary. With the
// origin already advanced past any cached tip, the recovered fetch must land
// the exact new base SHA, not a stale ref.
func TestBrokenPipeDevelopmentPreparationRecoversFreshBase(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.advanceOrigin("issue-490-base")
	expected := f.originBase()
	shim := installBrokenPipeShim(t, 1) // first fetch fails, the retry is a real local fetch
	worktrees := f.engine.Worktrees.(*Worktrees)
	worktrees.fetchRetryDelays = shortFetchLadder()

	ws, err := worktrees.Prepare(f.ctx, f.repo, 1, 1)
	if err != nil {
		t.Fatalf("development preparation fetch with one Broken pipe: %v", err)
	}
	if ws.BaseSHA != expected {
		t.Fatalf("prepared base = %s, want the exact origin tip %s", ws.BaseSHA, expected)
	}
	if got := shim.failedFetches(t); got != 1 {
		t.Fatalf("failed fetch attempts = %d, want exactly the injected first failure", got)
	}
	if got := shim.fetches(t); got < 2 {
		t.Fatalf("fetch attempts = %d, want the failed attempt plus a real retry", got)
	}
	if got := shim.pushes(t); got != 0 {
		t.Fatalf("preparation pushed %d times, want none", got)
	}
}

// TestBrokenPipeReviewEntryDispatchesFreshBase drives the real review entry
// (Engine.review — the call Engine.runPhase makes for a Reviewing task,
// including the worktree preparation, baseline gate, PR read and reviewer
// dispatch) on a task admitted by the real Claim, with the historical first
// base fetch interrupted. The pre-existing fake reviewer records the
// dispatched candidate and observed base, so the case pins the actual
// dispatch, the exact frozen base and the absence of a human todo.
func TestBrokenPipeReviewEntryDispatchesFreshBase(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("issue-490 candidate")
	f.seedPR17()
	frozen := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState = frozen, store.Reviewing
	})
	task := f.claimQueued()
	if task.State != store.Reviewing {
		t.Fatalf("claimed state = %s, want the reviewing phase", task.State)
	}
	shim := installBrokenPipeShim(t, 1)
	f.engine.Worktrees.(*Worktrees).fetchRetryDelays = shortFetchLadder()

	if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("review entry with one Broken pipe fetch: %v", err)
	}
	if f.reviews != 1 {
		t.Fatalf("reviewer dispatches = %d, want exactly one", f.reviews)
	}
	if len(f.obs) != 1 {
		t.Fatalf("reviewer observations = %d, want one", len(f.obs))
	}
	obs := f.obs[0]
	if obs.candidateHead != head || !obs.candidateContainsBase {
		t.Fatalf("dispatched candidate = %s containsBase=%t, want %s containing the base",
			obs.candidateHead, obs.candidateContainsBase, head)
	}
	if obs.originBase != frozen {
		t.Fatalf("reviewer observed base = %s, want the exact expected base %s", obs.originBase, frozen)
	}
	if got := shim.failedFetches(t); got != 1 {
		t.Fatalf("failed fetch attempts = %d, want exactly the injected first failure", got)
	}
	if got := shim.fetches(t); got < 2 {
		t.Fatalf("fetch attempts = %d, want the failed attempt plus a real retry", got)
	}
	if got := shim.pushes(t); got != 0 {
		t.Fatalf("review entry pushed %d times, want none", got)
	}
	if _, err := f.db.OpenAttention(f.ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recovered review entry left a human attention: %v", err)
	}
}

// TestBrokenPipeReviewEntryParksDurablyAndDispatchesAfterRestart keeps the
// transport fault up: the review entry must spend the bounded ladder and
// hand the production failure gate (Engine.fail, the same call Engine.Run
// makes) a waitable, single-line, redacted cause, which must park the task as
// an external wait pinned to the reviewing phase — no human attention and no
// reviewer dispatch. The durable store is then reopened (simulated restart),
// the due claim is admitted exactly once, and the claimed task re-enters the
// production dispatch loop (Engine.Run) after the outage: it must dispatch
// the reviewer exactly once at the original phase, observing the fresh base,
// with no duplicate claim and no write replay.
func TestBrokenPipeReviewEntryParksDurablyAndDispatchesAfterRestart(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("issue-490 candidate")
	f.seedPR17()
	frozen := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState = frozen, store.Reviewing
	})
	task := f.claimQueued()
	if task.State != store.Reviewing {
		t.Fatalf("claimed state = %s, want the reviewing phase", task.State)
	}
	f.engine.ExternalBackoff = func(int) time.Duration { return 300 * time.Millisecond }
	fault := installBrokenPipeShim(t, 1<<20)
	f.engine.Worktrees.(*Worktrees).fetchRetryDelays = shortFetchLadder()

	entryErr := f.engine.review(f.ctx, &task, f.repo)
	if entryErr == nil {
		t.Fatal("review entry succeeded through a persistent Broken pipe, want the bounded ladder exhausted")
	}
	if got := fault.fetches(t); got != 3 {
		t.Fatalf("fetch attempts = %d, want the bounded ladder (1 + 2 retries)", got)
	}
	if class, ok := gitexec.FailureClassOf(entryErr); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("review entry failure class = (%q, %v), want (waitable, true)", class, ok)
	}
	if err := f.engine.fail(f.ctx, task, entryErr); err != nil {
		t.Fatalf("production failure gate: %v", err)
	}

	parked, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Reviewing {
		t.Fatalf("parked state = %s resume = %s, want queued pinned to reviewing", parked.State, parked.ResumeState)
	}
	if parked.ExternalWait == nil || parked.WaitEpisode == nil {
		t.Fatalf("parked task has no external wait overlay: %+v", parked)
	}
	if parked.ExternalWait.Class != store.WaitClassWaitable || parked.WaitEpisode.Attempts != 1 {
		t.Fatalf("wait = %+v episode = %+v, want one waitable attempt episode", parked.ExternalWait, parked.WaitEpisode)
	}
	if parked.ReconcileAction != reconcile.Resume {
		t.Fatalf("recovery action = %q, want only the ordinary resume", parked.ReconcileAction)
	}
	reason := parked.ExternalWait.Reason
	if strings.ContainsAny(reason, "\n\r") || strings.TrimSpace(reason) == "" || len([]rune(reason)) > 240 {
		t.Fatalf("parked reason is not a bounded single-line cause: %q", reason)
	}
	if !strings.Contains(reason, "fetch base branch") || !strings.Contains(reason, "Broken pipe") {
		t.Fatalf("parked reason lost the phase and transport cause: %q", reason)
	}
	if strings.Contains(reason, "testorg/project") || strings.Contains(reason, "credential") {
		t.Fatalf("parked reason leaked a URL path or credential: %q", reason)
	}
	if _, err := f.db.OpenAttention(f.ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("external wait created a human attention: %v", err)
	}
	if f.reviews != 0 {
		t.Fatalf("reviewer dispatched %d times before the due retry", f.reviews)
	}
	if got := fault.pushes(t); got != 0 {
		t.Fatalf("faulted entry pushed %d times, want none", got)
	}

	// Simulated restart: reopen the durable store from disk and let the
	// engine dispatch from exactly the reopened state.
	path := filepath.Join(f.root, "state.sqlite")
	if err := f.db.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	f.db, f.engine.Store = reopened, reopened
	restored, err := reopened.Task(f.ctx, task.ID)
	if err != nil || restored.ExternalWait == nil || restored.ResumeState != store.Reviewing {
		t.Fatalf("reopened store lost the park: %+v (%v)", restored, err)
	}

	// The due gate, not wall-clock luck, opens the claim.
	if time.Now().Before(restored.WaitDue) {
		if _, ok, err := reopened.Claim(f.ctx, 1, []string{f.repo.Repo}); err != nil || ok {
			t.Fatalf("pre-due claim = (%t, %v), want not claimable", ok, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(restored.WaitDue) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	claimed, ok, err := reopened.Claim(f.ctx, 1, []string{f.repo.Repo})
	if err != nil || !ok {
		t.Fatalf("due claim after restart = (%t, %v), want the scheduled retry", ok, err)
	}
	if claimed.State != store.Reviewing {
		t.Fatalf("claimed dispatch phase = %s, want the original reviewing phase", claimed.State)
	}
	if _, ok, err := reopened.Claim(f.ctx, 1, []string{f.repo.Repo}); err != nil || ok {
		t.Fatalf("second claim = (%t, %v), want no duplicate dispatch", ok, err)
	}

	// The outage ends; the claimed task re-enters the production dispatch loop.
	fault.recover(t)
	if err := f.engine.Run(f.ctx, claimed); err != nil {
		t.Fatalf("dispatch after restart: %v", err)
	}
	if f.reviews != 1 {
		t.Fatalf("reviewer dispatches after restart = %d, want exactly one", f.reviews)
	}
	if len(f.obs) != 1 {
		t.Fatalf("reviewer observations after restart = %d, want one", len(f.obs))
	}
	if obs := f.obs[0]; obs.candidateHead != head || !obs.candidateContainsBase || obs.originBase != frozen {
		t.Fatalf("dispatched candidate = %s containsBase=%t base=%s, want %s containing %s",
			obs.candidateHead, obs.candidateContainsBase, obs.originBase, head, frozen)
	}
	if got := fault.failedFetches(t); got != 3 {
		t.Fatalf("failed fetch attempts across the episode = %d, want the exhausted ladder only", got)
	}
	if got := fault.fetches(t); got <= 3 {
		t.Fatalf("recovery dispatch fetched %d times total, want at least one healthy fetch after the faulted ladder", got)
	}
	if got := fault.pushes(t); got != 0 {
		t.Fatalf("the whole episode pushed %d times, want none", got)
	}
	final, err := reopened.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.ExternalWait != nil || final.WaitEpisode != nil {
		t.Fatalf("recovered task kept wait bookkeeping: overlay=%+v episode=%+v", final.ExternalWait, final.WaitEpisode)
	}
	if _, err := reopened.OpenAttention(f.ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recovery produced a human attention: %v", err)
	}
}

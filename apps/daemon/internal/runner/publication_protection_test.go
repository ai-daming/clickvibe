package runner

// Issue #430: the effective path and branch protection is reevaluated under
// the current repo resolution at final admission, immediately before either
// remote write. The ordinary PR gate runs inside the merge guard's begin
// callback under the service hot-config read guard (taken before the
// resolution, released after the journal); the queue gate runs in
// CheckQueuedReviewIssue for every managed entry, including a task parked in
// the lane while another submitter drives it, and reports the existing
// ErrApprovalRequired lane advancement conflict after routing the affected
// task to ready_to_merge. Already publishing or merged queue rows settle
// idempotently through Submit; stale config/manual/branch gates never
// intercept that settlement, and no protection guard applies while the
// original write receipt is pending.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// admissionProbeHost wraps the strict PR host to simulate a hot config
// change between merging-phase start and final admission, to count
// changed-files reads, and to record the ordered admission events
// (tighten, lock, files, unlock, write) for the guard-order contract.
type admissionProbeHost struct {
	*strictPRHost
	files     func() ([]string, error)
	fileReads int
	tighten   func()
	tightened bool
	events    []string
}

func (h *admissionProbeHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	if h.tighten != nil && !h.tightened {
		h.tightened = true
		h.tighten()
		h.events = append(h.events, "tighten")
	}
	return h.strictPRHost.GetPR(ctx, repo, number)
}

func (h *admissionProbeHost) MergePR(ctx context.Context, repo config.Repo, n int, sha string) error {
	h.events = append(h.events, "write")
	return h.strictPRHost.MergePR(ctx, repo, n, sha)
}

func (h *admissionProbeHost) GetPRChangedPaths(_ context.Context, _ config.Repo, _ int) ([]string, error) {
	h.fileReads++
	h.events = append(h.events, "files")
	return h.files()
}

func eventSequence(events []string, want ...string) bool {
	if len(events) != len(want) {
		return false
	}
	for i := range want {
		if events[i] != want[i] {
			return false
		}
	}
	return true
}

func lockHotEvents(f *strictFixture, events *[]string) {
	f.engine.LockHotSettings = func() func() {
		*events = append(*events, "lock")
		return func() { *events = append(*events, "unlock") }
	}
}

// seedApprovedProofAdmission seeds the merging admission with an exact
// approval of the reviewed HEAD.
func seedApprovedProofAdmission(f *strictFixture, head, frozen string) {
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedSHA, task.ReviewedBaseSHA, task.ApprovedSHA = head, frozen, head
		task.ResumeState = store.Merging
	})
}

func TestPublicationProtectionTightensAtFinalAdmission(t *testing.T) {
	t.Run("protected branch tightened mid-phase pauses", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)

		host := &admissionProbeHost{strictPRHost: f.host, tighten: func() {
			f.repo.ProtectedBranches = []string{"main", "release/*"}
		}}
		seedProofAdmission(f, head, frozen, "", "")
		f.engine.GitHub = host
		// The merge guard captured the strict host at fixture creation; route
		// its reads and PUT through the probing wrapper too.
		f.engine.Guard = merge.New(host)
		lockHotEvents(f, &host.events)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.ReadyToMerge || task.ApprovedSHA != "" ||
			task.ReviewedSHA != head || task.ReviewedBaseSHA != frozen ||
			task.PendingEffect != "" || host.mergeCalls != 0 {
			t.Fatalf("tightened branch did not pause before any write: %+v, writes=%d, %v", task, host.mergeCalls, err)
		}
		attention, err := f.db.OpenAttention(f.ctx, task.ID)
		if err != nil || attention.ExternalRefs["protected_branch"] != "main" ||
			!strings.Contains(attention.Prompt, "审查已通过") {
			t.Fatalf("branch approval evidence missing: %+v, %v", attention, err)
		}
		if !eventSequence(host.events, "tighten", "lock", "unlock") {
			t.Fatalf("admission must tighten, lock and unlock without a write or files read: %v", host.events)
		}
		if err := applyProtectedApproval(t, f, attention, attention.Revision); err != nil {
			t.Fatal(err)
		}
		admitted := f.claimMerging()
		if admitted.ApprovedSHA != head {
			t.Fatalf("approval not pinned to reviewed HEAD: %+v", admitted)
		}
		if err := f.engine.Run(f.ctx, admitted); err != nil {
			t.Fatal(err)
		}
		task, err = f.db.Task(f.ctx, task.ID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 1 {
			t.Fatalf("exact approval did not merge once: %+v, writes=%d, %v", task, host.mergeCalls, err)
		}
		if !eventSequence(host.events[3:], "lock", "unlock", "write") {
			t.Fatalf("the journal must release the hot guard before the merge PUT: %v", host.events)
		}
	})

	t.Run("protected paths tightened mid-phase pause with evidence", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)

		host := &admissionProbeHost{strictPRHost: f.host,
			tighten: func() { f.repo.ProtectedPaths = []string{"protected/**", "**/OWNERS"} },
			files:   func() ([]string, error) { return []string{"docs/renamed.go", "protected/nested/old.go"}, nil }}
		seedProofAdmission(f, head, frozen, "", "")
		f.engine.GitHub = host
		f.engine.Guard = merge.New(host)
		lockHotEvents(f, &host.events)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.ReadyToMerge || task.ApprovedSHA != "" ||
			task.PendingEffect != "" || host.mergeCalls != 0 || host.fileReads != 1 {
			t.Fatalf("tightened paths did not pause once before any write: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
		attention, err := f.db.OpenAttention(f.ctx, task.ID)
		if err != nil || !strings.HasPrefix(attention.Prompt, hitl.ProtectedPathsApprovalPrefix) ||
			!strings.Contains(attention.Prompt, "命中受保护路径") ||
			!strings.Contains(attention.Prompt, "审查已通过") ||
			!slicesContains(attention.ProtectedPaths(), "protected/nested/old.go") {
			t.Fatalf("paths approval evidence missing: %+v, %v", attention, err)
		}
		if !eventSequence(host.events, "tighten", "lock", "files", "unlock") {
			t.Fatalf("paths evidence must be read under the hot guard and released before any write: %v", host.events)
		}
		if err := applyProtectedApproval(t, f, attention, attention.Revision); err != nil {
			t.Fatal(err)
		}
		admitted := f.claimMerging()
		if admitted.ApprovedSHA != head {
			t.Fatalf("approval not pinned to reviewed HEAD: %+v", admitted)
		}
		if err := f.engine.Run(f.ctx, admitted); err != nil {
			t.Fatal(err)
		}
		task, err = f.db.Task(f.ctx, task.ID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 1 || host.fileReads != 1 {
			t.Fatalf("exact approval must merge once without re-reading files: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
	})

	t.Run("unaffected candidate proceeds under tightened paths", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)

		host := &admissionProbeHost{strictPRHost: f.host,
			tighten: func() { f.repo.ProtectedPaths = []string{"other/**"} },
			files:   func() ([]string, error) { return []string{"docs/readme.md"}, nil }}
		seedProofAdmission(f, head, frozen, "", "")
		f.engine.GitHub = host
		f.engine.Guard = merge.New(host)
		lockHotEvents(f, &host.events)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 1 || host.fileReads != 1 {
			t.Fatalf("unaffected candidate did not land under the new rules: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
		if _, attnErr := f.db.OpenAttention(f.ctx, task.ID); !errors.Is(attnErr, store.ErrNotFound) {
			t.Fatalf("unaffected candidate must not raise an attention: %v", attnErr)
		}
		if !eventSequence(host.events, "tighten", "lock", "files", "unlock", "write") {
			t.Fatalf("admission order broken for the unaffected candidate: %v", host.events)
		}
	})

	t.Run("exact approval survives mid-phase tightening", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		host := &admissionProbeHost{strictPRHost: f.host,
			files: func() ([]string, error) {
				t.Fatal("an exact approval must not re-read changed files")
				return nil, nil
			},
			tighten: func() {
				f.repo.ProtectedBranches = []string{"main"}
				f.repo.ProtectedPaths = []string{"**"}
			}}
		seedApprovedProofAdmission(f, head, frozen)
		f.engine.GitHub = host
		f.engine.Guard = merge.New(host)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 1 || host.fileReads != 0 {
			t.Fatalf("exact approval did not land past the tightened rules: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
	})
}

func TestPublicationProtectionReplayUnknownOutcome(t *testing.T) {
	t.Run("unlanded write is gated by tightened paths and retires the intent", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)

		host := &admissionProbeHost{strictPRHost: f.host,
			tighten: func() { f.repo.ProtectedPaths = []string{"protected/**"} },
			files:   func() ([]string, error) { return []string{"protected/change.go"}, nil }}
		seedProofAdmission(f, head, frozen, "merge:"+head, reconcile.ResolveUnmerged)
		f.engine.GitHub = host
		f.engine.Guard = merge.New(host)
		lockHotEvents(f, &host.events)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.ReadyToMerge || task.PendingEffect != "" ||
			task.ReconcileAction != "" || task.ReviewedSHA != head || task.ApprovedSHA != "" ||
			host.mergeCalls != 0 || host.fileReads != 1 {
			t.Fatalf("resolve_unmerged alone must not authorize a tightened candidate: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
		attention, err := f.db.OpenAttention(f.ctx, task.ID)
		if err != nil || !slicesContains(attention.ProtectedPaths(), "protected/change.go") {
			t.Fatalf("replay pause lost the paths evidence: %+v, %v", attention, err)
		}
		if !eventSequence(host.events, "tighten", "lock", "files", "unlock") || containsString(host.events, "write") {
			t.Fatalf("replay gate must run under the guard after the guard proved non-landing: %v", host.events)
		}
		if err := applyProtectedApproval(t, f, attention, attention.Revision); err != nil {
			t.Fatal(err)
		}
		admitted := f.claimMerging()
		if admitted.ApprovedSHA != head || admitted.PendingEffect != "" {
			t.Fatalf("approval must authorize a fresh replay of the exact head: %+v", admitted)
		}
		if err := f.engine.Run(f.ctx, admitted); err != nil {
			t.Fatal(err)
		}
		task, err = f.db.Task(f.ctx, task.ID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 1 || host.fileReads != 1 {
			t.Fatalf("exact approval did not replay the merge once: %+v, writes=%d reads=%d, %v",
				task, host.mergeCalls, host.fileReads, err)
		}
	})

	t.Run("landed write finalizes without a guard", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		host := &admissionProbeHost{strictPRHost: f.host,
			files: func() ([]string, error) {
				t.Fatal("a landed unknown-outcome write must settle without a protection guard")
				return nil, nil
			},
			tighten: func() { f.repo.ProtectedPaths = []string{"**"} }}
		materializeMerge(t, f, head)
		seedProofAdmission(f, head, frozen, "merge:"+head, reconcile.ResolveUnmerged)
		f.engine.GitHub = host
		f.engine.Guard = merge.New(host)
		if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.Task(f.ctx, f.taskID)
		if err != nil || task.State != store.Merged || host.mergeCalls != 0 || host.fileReads != 0 ||
			host.issueCloseCalls != 1 {
			t.Fatalf("landed write did not finalize under its recorded admission: %+v, writes=%d reads=%d closes=%d, %v",
				task, host.mergeCalls, host.fileReads, host.issueCloseCalls, err)
		}
	})
}

func slicesContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	return slicesContains(list, want)
}

// reviewedPathsWorktrees extends the failing queue worktree stub with the
// reviewed Git paths reader CheckQueuedReviewIssue consumes.
type reviewedPathsWorktrees struct {
	queueWorktrees
	paths []string
	err   error
	calls int
}

func (w *reviewedPathsWorktrees) ReviewedPaths(context.Context, config.Repo, int, int, string, string) ([]string, error) {
	w.calls++
	return w.paths, w.err
}

func queueLaneEntry(f *queueFixture, task store.Task, state string) store.MergeQueueEntry {
	req := queueRequest(f.repo, &task)
	return store.MergeQueueEntry{Seq: 1, Lane: req.Lane, TaskID: task.ID, Ref: req.Ref,
		Head: task.ReviewedSHA, State: state, Managed: true}
}

func approveQueuedTask(t *testing.T, f *queueFixture) {
	t.Helper()
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	answer := fmt.Appendf(nil, `{"text":"/approve","attention_id":%d,"revision":%d}`, attention.ID, attention.Revision)
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "approve_merge", hitl.ChannelGitHubComment, answer)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestQueueCheckRoutesTightenedProtectionToApproval(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
	task := f.seedMergingTask(false)
	f.repo.ProtectedBranches = []string{"main"}
	entry := queueLaneEntry(f, task, store.MergeQueued)

	// A queued entry under tightened rules routes the affected task and
	// reports the existing lane advancement conflict.
	if err := f.engine.CheckQueuedReviewIssue(f.ctx, entry); !errors.Is(err, mergequeue.ErrApprovalRequired) {
		t.Fatalf("tightened branch must report the approval-required lane conflict, got %v", err)
	}
	routed := f.load()
	if routed.State != store.ReadyToMerge || routed.ApprovedSHA != "" || routed.ReviewedSHA != landingHead {
		t.Fatalf("affected task was not routed to ready_to_merge: %+v", routed)
	}
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil || attention.ExternalRefs["protected_branch"] != "main" ||
		!strings.Contains(attention.Prompt, "审查已通过") {
		t.Fatalf("queue approval prompt missing: %+v, %v", attention, err)
	}
	// The routed row is no longer a queue admission: any later view of the
	// same entry is a lane advancement conflict.
	if err := f.engine.CheckQueuedReviewIssue(f.ctx, entry); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("routed task must conflict on re-check, got %v", err)
	}
	// The exact approval clears the live gate.
	approveQueuedTask(t, f)
	admitted := f.load()
	if admitted.State != store.Queued || admitted.ResumeState != store.Merging || admitted.ApprovedSHA != landingHead {
		t.Fatalf("approval did not bind the exact reviewed head: %+v", admitted)
	}
	if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, admitted, store.MergeQueued)); err != nil {
		t.Fatalf("exact approval must clear the tightened gate: %v", err)
	}
}

func TestQueueCheckRoutesParkedNeighborAndPathsEvidence(t *testing.T) {
	t.Run("parked task driven by another submitter", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
		task := f.seedMergingTask(false)
		f.repo.ProtectedBranches = []string{"main"}
		// Parked for a stage drain while another submitter drives the lane.
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			row, err := tx.Task(f.taskID)
			if err != nil {
				return err
			}
			row.State, row.ResumeState = store.Queued, store.Merging
			return tx.SaveTask(&row)
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, task, store.MergeQueued)); !errors.Is(err, mergequeue.ErrApprovalRequired) {
			t.Fatalf("parked affected task must route from another submitter's publish, got %v", err)
		}
		if final := f.load(); final.State != store.ReadyToMerge {
			t.Fatalf("parked affected task was not routed: %+v", final)
		}
	})

	t.Run("paths evidence rides the routing", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
		worktrees := &reviewedPathsWorktrees{queueWorktrees: queueWorktrees{t: t},
			paths: []string{"protected/nested/old.go", "docs/readme.md"}}
		f.engine.Worktrees = worktrees
		task := f.seedMergingTask(false)
		f.repo.ProtectedPaths = []string{"protected/**"}
		if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, task, store.MergeQueued)); !errors.Is(err, mergequeue.ErrApprovalRequired) {
			t.Fatalf("tightened paths must route the queued entry, got %v", err)
		}
		attention, err := f.db.OpenAttention(f.ctx, f.taskID)
		if err != nil || !slicesContains(attention.ProtectedPaths(), "protected/nested/old.go") ||
			slicesContains(attention.ProtectedPaths(), "docs/readme.md") ||
			!strings.Contains(attention.Prompt, "审查已通过") {
			t.Fatalf("paths routing lost the matched evidence: %+v, %v", attention, err)
		}
		if worktrees.calls != 1 {
			t.Fatalf("reviewed paths read %d times, want exactly 1", worktrees.calls)
		}
	})

	t.Run("exact approval and publishing rows bypass the gate", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
		worktrees := &reviewedPathsWorktrees{queueWorktrees: queueWorktrees{t: t},
			paths: []string{"protected/never.go"}}
		f.engine.Worktrees = worktrees
		task := f.seedMergingTask(true)
		f.repo.ProtectedBranches = []string{"main"}
		f.repo.ProtectedPaths = []string{"**"}
		if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, task, store.MergeQueued)); err != nil {
			t.Fatalf("exact approval must bypass the tightened gate: %v", err)
		}
		// The original publish receipt is still pending: no new guard may
		// intercept the settlement of a publishing row.
		if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, task, store.MergePublishing)); err != nil {
			t.Fatalf("publishing row must settle under its recorded admission: %v", err)
		}
		if worktrees.calls != 0 || f.load().State != store.Merging {
			t.Fatalf("bypassed views must not evaluate paths or move the task: calls=%d task=%+v",
				worktrees.calls, f.load())
		}
	})
}

func TestQueueCheckPublishingRetryAppliesCurrentRules(t *testing.T) {
	// A publishing row reaches this hook only after the queue's readback on
	// the original target proved the journaled candidate absent, and only
	// for the new attempted write; the observed-landed settlement never
	// calls the hook (pinned by TestQueueLandedAttemptSettlesWithoutHook).
	// Current protection rules must therefore gate this retry too.
	f := newQueueFixture(t, "auto-if-green")
	f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
	task := f.seedMergingTask(false)
	f.repo.ProtectedBranches = []string{"main"}
	if err := f.engine.CheckQueuedReviewIssue(f.ctx, queueLaneEntry(f, task, store.MergePublishing)); !errors.Is(err, mergequeue.ErrApprovalRequired) {
		t.Fatalf("proven-absent publishing retry must apply current rules, got %v", err)
	}
	final := f.load()
	if final.State != store.ReadyToMerge || final.ApprovedSHA != "" || final.ReviewedSHA != landingHead {
		t.Fatalf("publishing retry did not route the affected task: %+v", final)
	}
}

func TestQueueCheckRejectsStaleApprovalAtExactBoundary(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	f.engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return f.repo, nil }
	f.seedMergingTask(true)
	// The reviewed head moved to a re-reviewed candidate while the old
	// approval remained recorded: a stale nonempty ApprovedSHA differs from
	// the exact current ReviewedSHA and must not bypass the tightened gate.
	const moved = "9999999999999999999999999999999999999999"
	f.host.head = moved
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		row, err := tx.Task(f.taskID)
		if err != nil {
			return err
		}
		row.ReviewedSHA = moved
		return tx.SaveTask(&row)
	}); err != nil {
		t.Fatal(err)
	}
	f.repo.ProtectedBranches = []string{"main"}
	current := f.load()
	entry := queueLaneEntry(f, current, store.MergeQueued)
	if entry.Head != moved {
		t.Fatalf("entry must carry the exact current reviewed head: %+v", entry)
	}
	if err := f.engine.CheckQueuedReviewIssue(f.ctx, entry); !errors.Is(err, mergequeue.ErrApprovalRequired) {
		t.Fatalf("stale nonempty approval must not bypass the tightened gate, got %v", err)
	}
	if final := f.load(); final.State != store.ReadyToMerge {
		t.Fatalf("stale approval did not route the task to the approval flow: %+v", final)
	}
}

func TestQueueLandedAttemptSettlesWithoutHook(t *testing.T) {
	// Control: the queue settles an attempt whose candidate is already
	// contained in the target by itself; the hook must never run for that
	// outcome, whatever the current rules say.
	f := newQueueEndToEndFixture(t, "test -f readme.txt")
	hookCalls := 0
	queue := f.engine.MergeQueue.(*mergequeue.Queue)
	queue.BeforeManagedPublish = func(ctx context.Context, entry store.MergeQueueEntry) error {
		hookCalls++
		return f.engine.CheckQueuedReviewIssue(ctx, entry)
	}
	f.repo.ProtectedBranches = []string{f.repo.BaseBranch}
	base := f.originBase()
	head := f.commitCandidate("landed attempt control")
	f.seedPR17()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.ResumeState = strictIssueBranch, 17, store.Merging
		task.ReviewedSHA, task.ReviewedBaseSHA = head, base
	})
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	req := queueRequest(f.repo, &task)
	entry, err := f.db.EnqueueMerge(f.ctx, store.MergeQueueEntry{
		Lane: req.Lane, TaskID: task.ID, Ref: req.Ref, Head: req.Head, Managed: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMergeQueueState(f.ctx, []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
		t.Fatal(err)
	}
	// The unknown-outcome write did land: the target contains the candidate.
	f.git(f.origin, "update-ref", "refs/heads/"+f.repo.BaseBranch, head)
	result, err := f.engine.MergeQueue.Submit(f.ctx, req)
	if err != nil || result.Candidate != head {
		t.Fatalf("contained attempt must settle by itself: %+v, %v", result, err)
	}
	if hookCalls != 0 {
		t.Fatalf("observed-landed settlement must never call the hook: %d", hookCalls)
	}
	row, err := f.db.MergeQueueEntry(f.ctx, req.Lane, task.ID)
	if err != nil || row.State != store.MergeMerged || row.Candidate != head {
		t.Fatalf("landed attempt did not settle: %+v, %v", row, err)
	}
}

func TestQueueManagedRequestDropsStaticRequireApproval(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(false)
	f.repo.ProtectedBranches = []string{"main"}
	if req := queueRequest(f.repo, &task); req.RequireApproval {
		t.Fatal("managed runner submissions must not carry a static RequireApproval")
	}
}

func TestQueueMergeSettlesDurableRowsPastStaleGates(t *testing.T) {
	frozen := "1111111111111111111111111111111111111111"
	seedRow := func(t *testing.T, f *queueFixture, task store.Task, state string) {
		t.Helper()
		req := queueRequest(f.repo, &task)
		entry, err := f.db.EnqueueMerge(f.ctx, store.MergeQueueEntry{
			Lane: req.Lane, TaskID: task.ID, Ref: req.Ref, Head: req.Head, Managed: true})
		if err != nil {
			t.Fatal(err)
		}
		switch state {
		case store.MergeQueued:
			return
		case store.MergePublishing, store.MergeMerged:
		default:
			t.Fatalf("unsupported seeding state %q", state)
		}
		if err := f.db.SetMergeQueueState(f.ctx, []store.MergeQueueEntry{entry},
			store.MergeQueued, store.MergePublishing, frozen, landingHead, ""); err != nil {
			t.Fatal(err)
		}
		if state == store.MergeMerged {
			if err := f.db.SetMergeQueueState(f.ctx, []store.MergeQueueEntry{entry},
				store.MergePublishing, store.MergeMerged, frozen, landingHead, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		name, state string
	}{
		{"publishing row", store.MergePublishing},
		{"merged row", store.MergeMerged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newQueueFixture(t, "auto-if-green")
			task := f.seedMergingTask(true)
			seedRow(t, f, task, tt.state)
			// Stale, tightened config must never intercept the settlement.
			f.repo.MergePolicy = "manual"
			f.repo.ProtectedBranches = []string{"main"}
			f.repo.ProtectedPaths = []string{"**"}
			if err := f.engine.queueMerge(f.ctx, &task, f.repo); err != nil {
				t.Fatalf("settling row intercepted by stale gates: %v", err)
			}
			if len(f.queue.requests) != 1 {
				t.Fatalf("Submit must settle the durable row: %d", len(f.queue.requests))
			}
			if final := f.load(); final.State != store.Merged {
				t.Fatalf("durable row did not settle: %+v", final)
			}
		})
	}
	t.Run("queued row still honors current gates before submit", func(t *testing.T) {
		f := newQueueFixture(t, "auto-if-green")
		task := f.seedMergingTask(false)
		seedRow(t, f, task, store.MergeQueued)
		f.repo.ProtectedBranches = []string{"main"}
		if err := f.engine.queueMerge(f.ctx, &task, f.repo); err != nil {
			t.Fatal(err)
		}
		if len(f.queue.requests) != 0 {
			t.Fatalf("current gates must run before any submit: %d", len(f.queue.requests))
		}
		if final := f.load(); final.State != store.ReadyToMerge {
			t.Fatalf("queued row did not pause under the current rules: %+v", final)
		}
	})
}

func TestQueueApprovalRequiredRouteConsumesLaneConflict(t *testing.T) {
	f := newQueueFixture(t, "auto-if-green")
	task := f.seedMergingTask(false)
	req := queueRequest(f.repo, &task)
	// Not routed: fail closed for a recoverable pause instead of silently
	// dropping the lane conflict.
	err := f.engine.routeQueueOutcome(f.ctx, &task, f.repo, req, mergequeue.ErrApprovalRequired)
	if err == nil || !errors.Is(err, mergequeue.ErrApprovalRequired) {
		t.Fatalf("unrouted approval requirement must fail closed, got %v", err)
	}
	// Routed: adopt the ready_to_merge row and stop without a pause.
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		row, err := tx.Task(f.taskID)
		if err != nil {
			return err
		}
		row.State = store.ReadyToMerge
		return tx.SaveTask(&row)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.routeQueueOutcome(f.ctx, &task, f.repo, req, mergequeue.ErrApprovalRequired); err != nil {
		t.Fatalf("routed approval requirement must be consumed: %v", err)
	}
	if task.State != store.ReadyToMerge {
		t.Fatalf("route did not adopt the routed row: %+v", task)
	}
}

func TestQueuePublishReevaluatesTightenedBranchAndSettlesAfterApproval(t *testing.T) {
	f := newQueueEndToEndFixture(t, "test -f readme.txt")
	queue := f.engine.MergeQueue.(*mergequeue.Queue)
	var tighten sync.Once
	queue.BeforeManagedPublish = func(ctx context.Context, entry store.MergeQueueEntry) error {
		tighten.Do(func() { f.repo.ProtectedBranches = []string{f.repo.BaseBranch} })
		return f.engine.CheckQueuedReviewIssue(ctx, entry)
	}
	base := f.originBase()
	head := f.commitCandidate("publish-time tightening")
	f.seedPR17()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.ResumeState = strictIssueBranch, 17, store.Merging
		task.ReviewedSHA, task.ReviewedBaseSHA = head, base
	})
	final := f.dispatch()
	if final.State != store.ReadyToMerge || final.ApprovedSHA != "" || final.ReviewedSHA != head ||
		f.originBase() != base || f.host.issueCloseCalls != 0 || f.host.mergeCalls != 0 {
		t.Fatalf("publish-time tightening did not route the affected task: %+v (origin %s)", final, f.originBase())
	}
	attention, err := f.db.OpenAttention(f.ctx, final.ID)
	if err != nil || attention.ExternalRefs["protected_branch"] != f.repo.BaseBranch {
		t.Fatalf("missing branch approval evidence: %+v, %v", attention, err)
	}
	req := queueRequest(f.repo, &final)
	entry, err := f.db.MergeQueueEntry(f.ctx, req.Lane, final.ID)
	if err != nil || entry.State != store.MergeQueued || entry.Head != head {
		// BeforeManagedPublish runs before the queued→publishing claim, so a
		// routed row stays queued for the next advancement after approval.
		t.Fatalf("routed publish row must remain queued: %+v, %v", entry, err)
	}
	f.hitl("approve_merge", "")
	final = f.dispatch()
	if final.State != store.Merged || final.ReviewedSHA != head || f.originBase() == base ||
		f.host.issueCloseCalls != 1 || f.host.mergeCalls != 0 {
		t.Fatalf("approval did not settle the pending publish: %+v", final)
	}
	landed, err := f.db.MergeQueueEntry(f.ctx, req.Lane, final.ID)
	if err != nil || landed.State != store.MergeMerged || landed.Seq != entry.Seq ||
		landed.Head != head || landed.Candidate == "" {
		t.Fatalf("approval must settle the same parked row in place: %+v vs %+v, %v", landed, entry, err)
	}
}

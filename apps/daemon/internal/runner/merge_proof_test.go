package runner

// F4 merge proof at finalization (docs/issue-contract.md §5 CLOSE 门禁):
// before any source-issue I/O, close_issue intent or merged transition, the
// engine must prove that GitHub's reported merged commit — read back through
// the phase-local repo-scoped exact commit GET — carries the frozen
// ReviewedBaseSHA and ReviewedSHA as its first and second parent, in that
// order. An unprovable merge fails into an actionable redacted reconcile
// that preserves (or journals) the merge:<sha> intent, so resume stays
// verification-only: no new merge PUT, no fallback evidence, no Issue I/O.
//
// This suite drives the real Engine over a real local Git origin and a real
// SQLite store. strictPRHost.MergePR materializes GitHub's merge result as a
// genuine two-parent commit (git commit-tree) with the pre-merge origin base
// first and the PR head second, so every ordered-parent assertion below is
// checked against Git's own parent order.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// newProofFixture seeds a merged-candidate admission over a real candidate
// commit and returns the fixture, the reviewed head and the frozen base.
func newProofFixture(t *testing.T) (*strictFixture, string, string) {
	t.Helper()
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("candidate")
	frozen := f.originBase()
	f.seedPR17()
	return f, head, frozen
}

// materializeMerge merges PR 17 exactly like GitHub would: strictPRHost
// appends a real two-parent merge commit to the origin base. The engine-side
// PUT counter is reset afterwards so assertions observe only what one engine
// run does with an already-merged PR (merged stays 1: the materialized merge
// is a real precondition, not engine I/O).
func materializeMerge(t *testing.T, f *strictFixture, head string) {
	t.Helper()
	if err := f.host.MergePR(context.Background(), f.repo, 17, head); err != nil {
		t.Fatalf("materialize merge: %v", err)
	}
	f.host.mergeCalls, f.host.commitReads = 0, 0
}

// seedProofAdmission turns the queued discovery row into the durable state a
// merge (or close_issue) recovery leaves behind.
func seedProofAdmission(f *strictFixture, head, frozen, effect, action string) {
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedSHA, task.ReviewedBaseSHA = head, frozen
		task.ResumeState = store.Merging
		task.PendingEffect, task.ReconcileAction = effect, action
	})
}

// resumeProofTask drives the exact human /resume path: the reconciliation
// attention is answered over the GitHub comment channel and the parked task
// is claimed back into the merging phase.
func resumeProofTask(t *testing.T, f *strictFixture) store.Task {
	t.Helper()
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired {
		t.Fatalf("reconciliation lacks a durable attention: %+v (%v)", attention, err)
	}
	response := fmt.Appendf(nil, `{"text":"/resume","attention_id":%d,"revision":%d}`, attention.ID, attention.Revision)
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "resume", hitl.ChannelGitHubComment, response)
		return err
	}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	return f.claimMerging()
}

func requireProofReconcile(t *testing.T, f *strictFixture, stored store.Task, wantEffect, cause string) {
	t.Helper()
	if stored.State != store.Reconcile || stored.ResumeState != store.Merging {
		t.Fatalf("unproven merge did not park for reconciliation: state=%s resume=%s", stored.State, stored.ResumeState)
	}
	if stored.PendingEffect != wantEffect || stored.ReconcileAction != "" {
		t.Fatalf("wrong preserved intent: effect=%q action=%q want %q", stored.PendingEffect, stored.ReconcileAction, wantEffect)
	}
	// The reviewed head must survive; the frozen base may legitimately stay
	// empty on the legacy unfrozen-row route, which the gate refuses itself.
	if stored.ReviewedSHA == "" {
		t.Fatalf("the frozen candidate was disturbed by an unproven merge: %+v", stored)
	}
	attention, err := f.db.OpenAttention(f.ctx, stored.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired {
		t.Fatalf("reconciliation lacks a durable attention: %+v (%v)", attention, err)
	}
	if !strings.Contains(attention.Prompt, cause) {
		t.Fatalf("reconcile prompt lacks the actionable cause %q: %s", cause, attention.Prompt)
	}
	if f.host.issueReads != 0 || f.host.issueCloseCalls != 0 {
		t.Fatalf("issue I/O ran before the merge was proven: reads=%d closes=%d", f.host.issueReads, f.host.issueCloseCalls)
	}
	if f.agentRuns != 0 || f.host.bodyEdits != 0 {
		t.Fatalf("an agent or PR edit ran on the unproven merge path: agents=%d edits=%d", f.agentRuns, f.host.bodyEdits)
	}
}

// TestMergeProofGateGuardedSuccess covers the matching-parents controls: a
// guarded merge whose real merge commit carries [frozen base, reviewed head]
// finalizes the delivery, closes the source issue exactly once and fetches
// the merged commit exactly once; and a merge whose origin base moves right
// after the valid merge still finalizes, because the proof is pinned to the
// frozen parent pair, never to the live origin head.
func TestMergeProofGateGuardedSuccess(t *testing.T) {
	t.Run("matching-parents-control", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != store.Merged || stored.PendingEffect != "" || stored.ReconcileAction != "" {
			t.Fatalf("matching parents did not finalize: %+v", stored)
		}
		base, mergedHead := f.mergedParents()
		if base != frozen || mergedHead != head {
			t.Fatalf("fixture merge commit parents [%s, %s] do not match the frozen pair [%s, %s]", base, mergedHead, frozen, head)
		}
		if f.host.mergeCalls != 1 || f.host.merged != 1 {
			t.Fatalf("guarded merge endpoint calls=%d confirmed=%d, want exactly one PUT", f.host.mergeCalls, f.host.merged)
		}
		if f.host.commitReads != 1 {
			t.Fatalf("finalization fetched the merged commit %d times, want exactly 1", f.host.commitReads)
		}
		if f.host.issueReads != 2 || f.host.issueCloseCalls != 1 || !f.host.issueClosed {
			t.Fatalf("source issue closure did not inspect, close and read back: reads=%d closes=%d", f.host.issueReads, f.host.issueCloseCalls)
		}
	})
	t.Run("origin-move-after-valid-merge-still-finalizes", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The base moves only after the real two-parent merge commit was
		// materialized: the recorded parents stay the frozen pair.
		f.host.onMerge = func() { f.advanceOrigin("after-valid-merge") }
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != store.Merged || f.host.issueCloseCalls != 1 || f.host.commitReads != 1 {
			t.Fatalf("a moved origin invalidated an otherwise proven merge: state=%s closes=%d commit reads=%d",
				stored.State, f.host.issueCloseCalls, f.host.commitReads)
		}
		base, _ := f.mergedParents()
		if base != frozen {
			t.Fatalf("the proven merge commit does not carry the frozen base as first parent: %s", base)
		}
	})
}

// TestMergeProofGateRejectsUnprovenMerge covers the failure paths: a drifted
// base parent on the acknowledged PUT path, an already-merged admission
// whose stored parents drift, and the invalid evidence controls (unavailable
// read, missing merged commit OID, wrong commit identity, swapped parent
// order, moved head parent, unsupported squash and octopus shapes). Every
// failure must park as reconcile with the merge intent preserved or journaled
// and must resume verification-only: no new merge PUT, no Issue I/O.
func TestMergeProofGateRejectsUnprovenMerge(t *testing.T) {
	outage := errors.New("fixture commit read outage: token [REDACTED]")
	t.Run("drifted-base-parent-on-acknowledged-put", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The origin advances exactly between the guard's frozen-base check
		// and the merge PUT's own PR re-read: the merge really lands, but on
		// the drifted base. The current pre-F4 implementation accepted this
		// and closed the issue; the proof gate must refuse it.
		f.host.driftBeforeMaterialize = true
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 1 || f.host.merged != 1 {
			t.Fatalf("the drifted merge was not acknowledged exactly once: calls=%d confirmed=%d", f.host.mergeCalls, f.host.merged)
		}
		base, _ := f.mergedParents()
		if base == frozen {
			t.Fatalf("fixture did not really drift the merge base: %s", base)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base and head in order")
		// Verification-only resume: the proof fails again without any new
		// merge PUT or Issue I/O.
		f.host.mergeCalls, f.host.commitReads = 0, 0
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 0 {
			t.Fatalf("resume issued %d new merge PUTs, want 0", f.host.mergeCalls)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base")
	})
	t.Run("already-merged-admission-with-drifted-base", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The PR merged on a base that drifted before the daemon ever
		// observed the merge: an admission without journaled intent.
		f.advanceOrigin("pre-merge-drift")
		materializeMerge(t, f, head)
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 0 {
			t.Fatalf("an already-merged admission re-issued the merge PUT %d times", f.host.mergeCalls)
		}
		// The missing intent is journaled so resume stays verification-only.
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base and head in order")
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 0 || f.host.issueReads != 0 {
			t.Fatalf("resume of an already-merged PR was not verification-only: PUTs=%d issue reads=%d", f.host.mergeCalls, f.host.issueReads)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base")
	})
	t.Run("merge-resume-proves-acknowledged-merge", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The merge PUT is acknowledged and really lands, but the daemon
		// loses the response: reconciliation with the journaled merge intent.
		f.host.loseMergePutResponse = errors.New("fixture lost the acknowledged merge response")
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "indeterminate merge outcome")
		if f.host.issueReads != 0 {
			t.Fatalf("issue I/O ran before the merge was proven: %d", f.host.issueReads)
		}
		// /resume re-enters verification only: the proof now passes against
		// the real merge commit and the delivery completes.
		f.host.mergeCalls, f.host.commitReads, f.host.issueReads = 0, 0, 0
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != store.Merged || stored.PendingEffect != "" || f.host.issueCloseCalls != 1 || f.host.mergeCalls != 0 {
			t.Fatalf("verification-only resume did not finalize the proven merge: %+v PUTs=%d closes=%d",
				stored, f.host.mergeCalls, f.host.issueCloseCalls)
		}
	})
	t.Run("merge-resume-with-drifted-acknowledged-merge", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The acknowledged merge PUT really lands, but on a drifted base, and
		// the daemon loses the response: one indeterminate PUT whose real
		// two-parent commit carries the drifted base plus the reviewed head.
		f.host.driftBeforeMaterialize = true
		f.host.loseMergePutResponse = errors.New("fixture lost the acknowledged merge response")
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		if f.host.mergeCalls != 1 || f.host.merged != 1 {
			t.Fatalf("the drifted merge was not acknowledged exactly once: calls=%d confirmed=%d", f.host.mergeCalls, f.host.merged)
		}
		// Real ordered parents from git rev-list on the exact OID: drifted
		// base first, exact reviewed head second.
		base, mergedHead := f.mergedParents()
		if base == frozen || mergedHead != head {
			t.Fatalf("the real merge commit parents [%s, %s] do not pair a drifted base with the reviewed head", base, mergedHead)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		// The original failure persists the merge intent with the lost
		// response cause, and reads no proof evidence before the resume.
		requireProofReconcile(t, f, stored, "merge:"+head, "fixture lost the acknowledged merge response")
		if f.host.commitReads != 0 {
			t.Fatalf("the lost-PUT reconcile fetched commit evidence %d times before resume", f.host.commitReads)
		}
		// The persisted failed merge run carries the lost response cause and
		// never the observed-merged readback summary.
		runs, err := f.db.Runs(f.ctx, f.taskID, false)
		if err != nil {
			t.Fatal(err)
		}
		mergeRuns := 0
		for _, run := range runs {
			if run.Role != "merge" {
				continue
			}
			mergeRuns++
			if run.Status != "failed" || !strings.Contains(run.Summary, "fixture lost the acknowledged merge response") ||
				strings.Contains(run.Summary, "readback observed merged") {
				t.Fatalf("failed merge run = %q (%s), want the lost response cause without observed-merged text", run.Summary, run.Status)
			}
		}
		if mergeRuns != 1 {
			t.Fatalf("merge run count = %d, want 1", mergeRuns)
		}
		// The real /resume re-runs only the proof: one commit read against the
		// drifted real parents, zero additional PUTs, zero Issue calls, same
		// pending intent parked with the parent-mismatch cause.
		f.host.mergeCalls, f.host.commitReads, f.host.issueReads = 0, 0, 0
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.commitReads != 1 || f.host.mergeCalls != 0 || f.host.issueReads != 0 || f.host.issueCloseCalls != 0 {
			t.Fatalf("the drifted merge resume was not proof-only: GETs=%d PUTs=%d reads=%d closes=%d",
				f.host.commitReads, f.host.mergeCalls, f.host.issueReads, f.host.issueCloseCalls)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base and head in order")
	})
	t.Run("close-issue-resume-stays-verification-only", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		// The daemon crashed after a drifted merge was journaled all the way
		// to the close_issue intent; recovery must never close the issue on
		// unprovable parents and must keep re-entering verification only.
		f.advanceOrigin("pre-merge-drift")
		materializeMerge(t, f, head)
		seedProofAdmission(f, head, frozen, "close_issue:"+head, "resume")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		requireProofReconcile(t, f, stored, "close_issue:"+head, "do not match the frozen reviewed base and head in order")
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 0 || f.host.issueReads != 0 || f.host.issueCloseCalls != 0 {
			t.Fatalf("close_issue resume was not verification-only: PUTs=%d reads=%d closes=%d",
				f.host.mergeCalls, f.host.issueReads, f.host.issueCloseCalls)
		}
		requireProofReconcile(t, f, stored, "close_issue:"+head, "do not match the frozen reviewed base")
	})
	t.Run("operation-changed-during-proof", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		materializeMerge(t, f, head)
		// A concurrent admission re-bases the task while the proof's commit
		// GET is in flight: the post-proof staleness gate must refuse before
		// any Issue call, the stale engine must not create a reconcile
		// attention over the operation it no longer owns, and the journaled
		// intent must survive.
		f.host.commitOverride = func(*merge.Commit) {
			if _, err := f.db.UpdateTask(f.ctx, f.taskID, store.Merging, func(task *store.Task) error {
				task.ReviewedBaseSHA = "1111111111111111111111111111111111111111"
				return nil
			}); err != nil {
				t.Errorf("mutate reviewed base during commit GET: %v", err)
			}
		}
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		runErr := f.engine.Run(f.ctx, task)
		if runErr == nil || !strings.Contains(runErr.Error(), "operation changed") {
			t.Fatalf("a re-based operation was verified against stale identity: %v", runErr)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		// The proof passed, so nothing was journaled here: the empty intent
		// of the already-merged admission stays untouched for the new owner.
		if stored.State != store.Merging || stored.PendingEffect != "" || stored.ReconcileAction != "" {
			t.Fatalf("stale finalization disturbed the operation: %+v", stored)
		}
		if stored.ReviewedSHA != head || stored.ReviewedBaseSHA != "1111111111111111111111111111111111111111" {
			t.Fatalf("the re-based row was not preserved: %+v", stored)
		}
		if f.host.issueReads != 0 || f.host.issueCloseCalls != 0 || f.host.mergeCalls != 0 || f.host.commitReads != 1 {
			t.Fatalf("stale verification touched remote state: reads=%d closes=%d PUTs=%d commit GETs=%d",
				f.host.issueReads, f.host.issueCloseCalls, f.host.mergeCalls, f.host.commitReads)
		}
		if _, attErr := f.db.OpenAttention(f.ctx, f.taskID); attErr == nil {
			t.Fatal("a stale engine created a reconcile attention over a changed operation")
		}
	})
	t.Run("resume-with-open-snapshot-no-replay", func(t *testing.T) {
		f, head, frozen := newProofFixture(t)
		f.advanceOrigin("pre-merge-drift")
		materializeMerge(t, f, head)
		seedProofAdmission(f, head, frozen, "", "")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "do not match the frozen reviewed base and head in order")
		// GitHub "reopens" the PR: the journaled already-merged failure is
		// resumed against an open snapshot. The recovery must refuse without
		// replaying the merge and keep the intent for a fresh reconcile.
		f.host.pr.State, f.host.pr.MergeCommitOID = "open", ""
		f.host.mergeCalls, f.host.commitReads, f.host.issueReads = 0, 0, 0
		resumed := resumeProofTask(t, f)
		if err := f.engine.Run(f.ctx, resumed); err != nil {
			t.Fatalf("resume run: %v", err)
		}
		stored, err = f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.mergeCalls != 0 || f.host.issueReads != 0 || f.host.commitReads != 0 {
			t.Fatalf("an open-snapshot resume replayed remote work: PUTs=%d reads=%d commit GETs=%d",
				f.host.mergeCalls, f.host.issueReads, f.host.commitReads)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "recorded merge completed")
	})
	t.Run("missing-frozen-baseline-fails-closed", func(t *testing.T) {
		f, head, _ := newProofFixture(t)
		materializeMerge(t, f, head)
		// A journaled merge resume without a frozen base can never name its
		// proof pair: refuse explicitly before any commit GET and keep the
		// intent (a plain unfrozen admission re-queues for re-review instead
		// and never reaches this gate).
		seedProofAdmission(f, head, "", "merge:"+head, "resume")
		task := f.claimMerging()
		if err := f.engine.Run(f.ctx, task); err != nil {
			t.Fatalf("engine run: %v", err)
		}
		stored, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if f.host.commitReads != 0 || f.host.issueReads != 0 || f.host.mergeCalls != 0 {
			t.Fatalf("an unfrozen row reached remote evidence: GETs=%d reads=%d PUTs=%d",
				f.host.commitReads, f.host.issueReads, f.host.mergeCalls)
		}
		requireProofReconcile(t, f, stored, "merge:"+head, "requires the frozen reviewed base and head")
	})
	for _, tc := range []struct {
		name            string
		sabot           func(f *strictFixture)
		wantCommitReads int
		cause           string
	}{
		{name: "merged-commit-read-unavailable", sabot: func(f *strictFixture) { f.host.commitErr = outage },
			wantCommitReads: 1, cause: "read the reported merged commit"},
		{name: "merged-commit-oid-missing", sabot: func(f *strictFixture) { f.host.dropMergeOID = true },
			// Without a reported OID there is nothing exact to fetch: the gate
			// must refuse before issuing any commit GET.
			wantCommitReads: 0, cause: "did not report a valid merged commit"},
		{name: "malformed-merged-commit-oid", sabot: func(f *strictFixture) { f.host.pr.MergeCommitOID = "not-a-git-oid" },
			// A non-40-hex identifier never reaches the transport.
			wantCommitReads: 0, cause: "did not report a valid merged commit"},
		{name: "different-commit-identity", sabot: func(f *strictFixture) {
			f.host.commitOverride = func(commit *merge.Commit) { commit.SHA = "0000000000000000000000000000000000000000" }
		}, wantCommitReads: 1, cause: "does not match the PR's reported merged commit"},
		{name: "parent-order-swapped", sabot: func(f *strictFixture) {
			f.host.commitOverride = func(commit *merge.Commit) {
				commit.Parents[0], commit.Parents[1] = commit.Parents[1], commit.Parents[0]
			}
		}, wantCommitReads: 1, cause: "do not match the frozen reviewed base"},
		{name: "head-parent-moved", sabot: func(f *strictFixture) {
			f.host.commitOverride = func(commit *merge.Commit) { commit.Parents[1] = "1111111111111111111111111111111111111111" }
		}, wantCommitReads: 1, cause: "do not match the frozen reviewed base"},
		{name: "squash-post-merge-shape", sabot: func(f *strictFixture) {
			f.host.commitOverride = func(commit *merge.Commit) { commit.Parents = commit.Parents[:1] }
		}, wantCommitReads: 1, cause: "unsupported post-merge shape: the merged commit has"},
		{name: "octopus-post-merge-shape", sabot: func(f *strictFixture) {
			f.host.commitOverride = func(commit *merge.Commit) {
				commit.Parents = append(commit.Parents, "2222222222222222222222222222222222222222")
			}
		}, wantCommitReads: 1, cause: "unsupported post-merge shape: the merged commit has"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			materializeMerge(t, f, head)
			tc.sabot(f)
			seedProofAdmission(f, head, frozen, "", "")
			task := f.claimMerging()
			if err := f.engine.Run(f.ctx, task); err != nil {
				t.Fatalf("engine run: %v", err)
			}
			stored, err := f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if f.host.commitReads != tc.wantCommitReads {
				t.Fatalf("the proof gate fetched the merged commit %d times, want exactly %d", f.host.commitReads, tc.wantCommitReads)
			}
			requireProofReconcile(t, f, stored, "merge:"+head, tc.cause)
			if tc.name == "merged-commit-read-unavailable" && strings.Contains(stored.ReconcileReason, "[REDACTED]") {
				t.Logf("unavailable evidence kept its redacted diagnostic: %.160s", stored.ReconcileReason)
			}
		})
	}
}

// TestMergeProofGateMovingTargetAfterMerge covers a PR branch that moves
// after the PR merged elsewhere: the guard must refuse to finalize a merged
// PR whose head no longer matches the reviewed SHA, and the failed admission
// must not touch the source issue or journal a fallback intent.
func TestMergeProofGateMovingTargetAfterMerge(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	materializeMerge(t, f, head)
	moved := f.commitCandidate("moved-after-merge")
	if moved == head {
		t.Fatal("fixture did not move the candidate branch")
	}
	seedProofAdmission(f, head, frozen, "", "")
	task := f.claimMerging()
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	stored, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Reconcile || stored.ResumeState != store.Merging {
		t.Fatalf("a merged PR with a moved head did not park for reconciliation: %+v", stored)
	}
	// The guard refused before finalization: no proof fetch, no Issue I/O,
	// no journaled merge intent and no new merge PUT.
	if f.host.commitReads != 0 || f.host.issueReads != 0 || f.host.issueCloseCalls != 0 ||
		f.host.mergeCalls != 0 || stored.PendingEffect != "" {
		t.Fatalf("the moving-target refusal was not clean: commit reads=%d reads=%d closes=%d PUTs=%d effect=%q",
			f.host.commitReads, f.host.issueReads, f.host.issueCloseCalls, f.host.mergeCalls, stored.PendingEffect)
	}
	attention, err := f.db.OpenAttention(f.ctx, stored.ID)
	if err != nil || !strings.Contains(attention.Prompt, "already merged with head") {
		t.Fatalf("reconcile prompt lacks the moving-target cause: %+v (%v)", attention, err)
	}
}

package runner

// F4+F5 merge proof at finalization (docs/issue-contract.md §5 CLOSE 门禁):
// before any source-issue I/O, close_issue intent or merged transition, the
// engine must prove that GitHub's reported merged commit — read back through
// the phase-local repo-scoped exact commit GET — carries the frozen
// ReviewedBaseSHA and ReviewedSHA as its first and second parent, in that
// order. An unprovable merge fails into an actionable redacted reconcile.
// F5 additionally distinguishes the outcome-unknown merge:<sha> intent from
// the known-merged verify_merge:<sha> marker: finalizeMerge persists the
// marker transactionally (inside beginEffect, before the proof GET) the
// moment the exact task PR identity was observed merged, so every later
// admission is inspection-only — the proof gate alone on resume, no merge
// replay, no Issue I/O — while a genuinely unresolved merge:<sha> keeps the
// existing resolve_unmerged handling.
//
// This suite drives the real Engine over a real local Git origin and a real
// SQLite store. strictPRHost.MergePR materializes GitHub's merge result as a
// genuine two-parent commit (git commit-tree) with the pre-merge origin base
// first and the PR head second, so every ordered-parent assertion below is
// checked against Git's own parent order.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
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

func requireProofReconcile(t *testing.T, f *strictFixture, stored store.Task, wantEffect, cause string, contractReads ...int) {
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
	wantReads := 0
	if len(contractReads) != 0 {
		wantReads = contractReads[0]
	}
	if f.host.issueReads != wantReads || f.host.issueCloseCalls != 0 || len(f.host.deletedBranches) != 0 {
		t.Fatalf("unexpected Issue read or cleanup before merge proof: reads=%d closes=%d deletes=%v",
			f.host.issueReads, f.host.issueCloseCalls, f.host.deletedBranches)
	}
	if f.agentRuns != 0 || f.host.bodyEdits != 0 {
		t.Fatalf("an agent or PR edit ran on the unproven merge path: agents=%d edits=%d", f.agentRuns, f.host.bodyEdits)
	}
}

// proofCommentHost captures the GitHub comment notification the HITL poller
// posts for a reconcile attention.
type proofCommentHost struct {
	body string
}

func (*proofCommentHost) Actor(context.Context, config.Repo) (string, error) {
	return "fixture-bot", nil
}

func (*proofCommentHost) Comments(context.Context, config.Repo, int) ([]github.Comment, error) {
	return nil, nil
}

func (h *proofCommentHost) PostComment(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	h.body = body
	return github.Comment{ID: 42}, nil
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
		if f.host.issueReads != 3 || f.host.issueCloseCalls != 1 || !f.host.issueClosed {
			t.Fatalf("source issue closure did not inspect, close and read back: reads=%d closes=%d", f.host.issueReads, f.host.issueCloseCalls)
		}
		if !slices.Equal(f.host.deletedBranches, []string{strictIssueBranch}) {
			t.Fatalf("guarded merge cleanup = %v, want %s once", f.host.deletedBranches, strictIssueBranch)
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

func TestPostMergeBranchCleanupAfterRecovery(t *testing.T) {
	for _, kind := range []string{"merge", "verify_merge", "close_issue"} {
		t.Run(kind, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			materializeMerge(t, f, head)
			seedProofAdmission(f, head, frozen, kind+":"+head, "resume")
			task := f.claimMerging()
			var logs bytes.Buffer
			oldLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(oldLogger) })
			const secret = "ghp_fixture_delete_secret"
			f.host.onDeleteBranch = func(ctx context.Context, repo config.Repo, branch string) error {
				if repo.Repo != f.repo.Repo || branch != strictIssueBranch || !f.host.issueClosed {
					t.Fatalf("incorrect cleanup target or premature issue closure: %s, %s, closed=%t", repo.Repo, branch, f.host.issueClosed)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("cleanup request has no deadline")
				}
				stored, err := f.db.Task(ctx, task.ID)
				if err != nil || stored.State != store.Merged || stored.PendingEffect != "" ||
					stored.ReconcileAction != "" || stored.ReconcileReason != "" {
					t.Fatalf("cleanup ran before durable merge completion: %+v (%v)", stored, err)
				}
				return errors.New("HTTP 503 connection reset\nAuthorization: Bearer " + secret + "\n" + strings.Repeat("x", 500))
			}
			if err := f.engine.Run(f.ctx, task); err != nil {
				t.Fatalf("best-effort cleanup caused the task to fail: %v", err)
			}
			if f.host.mergeCalls != 0 || f.host.commitReads != 1 || !slices.Equal(f.host.deletedBranches, []string{strictIssueBranch}) {
				t.Fatalf("recovery attempted merges=%d, proof reads=%d, branch deletes=%v", f.host.mergeCalls, f.host.commitReads, f.host.deletedBranches)
			}
			stored, err := f.db.Task(f.ctx, task.ID)
			if err != nil || stored.State != store.Merged || stored.PendingEffect != "" ||
				stored.ReconcileAction != "" || stored.ReconcileReason != "" {
				t.Fatalf("cleanup failure disturbed completion: %+v (%v)", stored, err)
			}
			if _, err := f.db.OpenAttention(f.ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("cleanup failure created a recovery attention: %v", err)
			}
			warning := logs.String()
			for _, part := range []string{"level=WARN", "post-merge branch cleanup failed", task.ID, "pr=17", "HTTP 503 connection reset", "[REDACTED]"} {
				if !strings.Contains(warning, part) {
					t.Fatalf("cleanup warning lacks %q: %s", part, warning)
				}
			}
			if strings.Count(warning, "\n") != 1 || len(warning) > 500 || strings.Contains(warning, secret) {
				t.Fatal("cleanup warning was not bounded, folded and redacted")
			}
			if err := f.engine.recoverEffect(f.ctx, &task, f.repo); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale admission did not conflict: %v", err)
			}
			if len(f.host.deletedBranches) != 1 {
				t.Fatalf("stale admission repeated the delete: %v", f.host.deletedBranches)
			}
		})
	}
}

func TestPostMergeBranchCleanupRejectsUnverifiedBranch(t *testing.T) {
	for _, tc := range []struct {
		name, branch, head, base, state string
		changeRepo, unverifiedHeadRepo  bool
	}{
		{name: "empty branch", base: "main", state: "merged"},
		{name: "configured base", branch: "main", head: "main", base: "main", state: "merged"},
		{name: "ClickVibe configured base", branch: strictIssueBranch, head: strictIssueBranch, base: strictIssueBranch, state: "merged"},
		{name: "non-ClickVibe", branch: "feature", head: "feature", base: "main", state: "merged"},
		{name: "head mismatch", branch: strictIssueBranch, head: "clickvibe/other", base: "main", state: "merged"},
		{name: "repo mismatch", branch: strictIssueBranch, head: strictIssueBranch, base: "main", state: "merged", changeRepo: true},
		{name: "unverified PR head repo", branch: strictIssueBranch, head: strictIssueBranch, base: "main", state: "merged", unverifiedHeadRepo: true},
		{name: "open", branch: strictIssueBranch, head: strictIssueBranch, base: "main", state: "open"},
		{name: "closed without merge", branch: strictIssueBranch, head: strictIssueBranch, base: "main", state: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := config.Repo{Repo: "fixture/repo", BaseBranch: tc.base}
			task := store.Task{Repo: repo.Repo, Branch: tc.branch, PRNumber: 17, State: store.Merged}
			if tc.changeRepo {
				task.Repo = "fixture/other"
			}
			pr := mergedPR(17, tc.head, tc.base)
			pr.State = tc.state
			pr.SameRepositoryHead = !tc.unverifiedHeadRepo
			host := &fakePRHost{}
			engine := Engine{GitHub: host}
			engine.cleanupMergedBranch(t.Context(), &task, repo, pr)
			if len(host.deletedBranches) != 0 {
				t.Fatalf("cleanup deleted an unverified branch: %v", host.deletedBranches)
			}
		})
	}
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base and head in order", 1)
		// Verification-only resume: the proof fails again without any new
		// merge PUT or Issue I/O, and the marker survives the second park.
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base", 1)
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
		// The F5 marker was persisted from the empty intent before the proof
		// read, so resume stays inspection-only.
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base and head in order")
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base")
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
		requireProofReconcile(t, f, stored, "merge:"+head, "indeterminate merge outcome", 1)
		if f.host.issueReads != 1 {
			t.Fatalf("expected just the pre-merge Issue contract read: %d", f.host.issueReads)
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
		requireProofReconcile(t, f, stored, "merge:"+head, "fixture lost the acknowledged merge response", 1)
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base and head in order")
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
		// The proof passed, so only the F5 marker was persisted before the
		// evidence read: the re-based row now carries verify_merge:<head> for
		// the new owner (inspection-only, no replay authorization).
		if stored.State != store.Merging || stored.PendingEffect != "verify_merge:"+head || stored.ReconcileAction != "" {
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "do not match the frozen reviewed base and head in order")
		// GitHub "reopens" the PR: the journaled known-merged failure is
		// resumed against an open snapshot. The verify_merge recovery must
		// refuse inspection-only — no merge replay, no evidence read, no Issue
		// call — keep the marker and park a fresh reconcile.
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "recorded merge completed")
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
		requireProofReconcile(t, f, stored, "verify_merge:"+head, "requires the frozen reviewed base and head")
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
			// F5: the known-merged marker replaced the (empty) merge intent
			// before the sabotaged evidence read; it is what parks here.
			requireProofReconcile(t, f, stored, "verify_merge:"+head, tc.cause)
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

// TestVerifyMergeMarkerGatesKnownMergedRecovery ports the reviewer's F5
// regression (PR 277 recovery-guidance overlay): once the exact task PR
// identity was observed merged, a waitable proof outage parks the task with
// the durable verify_merge marker that was persisted before the evidence
// read (issue #454) — no reconcile todo, no human attention. The outage is
// production-shaped: the proof GET runs through the real
// github.New(nil).GetCommit against a fake gh on PATH that answers the exact
// git/commits/<OID> endpoint with a multiline HTTP 503 carrying a fake
// Authorization token beyond the 240-rune summary budget. The parked overlay
// reason keeps the bounded redacted cause, resolve_unmerged is refused
// outright on a parked task, and the automatic due admission re-runs the
// proof inspection-only — the same single merge PUT across every recheck —
// until the strict host serves legitimate evidence and the delivery
// finalizes.
func TestVerifyMergeMarkerGatesKnownMergedRecovery(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	// The automatic admission re-enters immediately: the wait schedule is the
	// test's, not the one-minute default.
	f.engine.ExternalBackoff = func(int) time.Duration { return time.Millisecond }
	// Fake gh: only the exact merged-commit GET is served; every attempt is
	// recorded and answered with a multiline redactable 503.
	attemptLog := filepath.Join(t.TempDir(), "gh-attempts.log")
	ghDir := t.TempDir()
	script := fmt.Sprintf(`case "$1:$2:$3:$4:$5:$6:$#" in
  api:--hostname:github.com:repos/testorg/project/git/commits/*:--method:GET:6)
    echo "$4" >> %q
    printf 'GitHub API error: HTTP 503 Service Unavailable\nAuthorization: Bearer ghs_faketoken0123456789abcdef\n' >&2
    i=0
    while [ "$i" -lt 6 ]; do
      echo 'the exact merged-commit GET is temporarily unavailable, please retry after the backend recovers' >&2
      i=$((i+1))
    done
    exit 1;;
  *)
    printf 'unexpected gh invocation: %%s\n' "$*" >&2
    exit 64;;
esac
`, attemptLog)
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// OPEN PR: the first Engine run issues and observes exactly one real
	// fixture merge PUT before the proof gate fails on the outage.
	seedProofAdmission(f, head, frozen, "", "")
	// The delegating host snapshots the SQLite marker and then exercises the
	// real GitHub client, so the proof outage is the production error path.
	realGitHub := github.New(nil)
	var markerDuringRead string
	f.engine.GitHub = finalizationHost{
		GitHub:     f.host,
		getPR:      f.host.GetPR,
		getIssue:   f.host.GetIssue,
		closeIssue: f.host.CloseIssue,
		getCommit: func(ctx context.Context, repo config.Repo, oid string) (merge.Commit, error) {
			current, err := f.db.Task(ctx, f.taskID)
			if err != nil {
				t.Errorf("read task during the proof GET: %v", err)
			} else {
				markerDuringRead = current.PendingEffect
			}
			return realGitHub.GetCommit(ctx, repo, oid)
		},
	}
	task := f.claimMerging()
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	if markerDuringRead != "verify_merge:"+head {
		t.Fatalf("the proof GET ran before the durable marker: %q", markerDuringRead)
	}
	if f.host.mergeCalls != 1 || f.host.merged != 1 {
		t.Fatalf("the open admission did not issue and observe exactly one merge PUT: calls=%d confirmed=%d",
			f.host.mergeCalls, f.host.merged)
	}
	stored, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	// The 503 outage carries waitable evidence, so the task parks for the
	// automatic admission instead of pausing for a human: the queued merge
	// shape keeps the verify_merge marker, the pinned phase and the reviewed
	// identity, and the ordinary resume action carries no explicit consent.
	if stored.State != store.Queued || stored.ResumeState != store.Merging ||
		stored.PendingEffect != "verify_merge:"+head || stored.ReconcileAction != "resume" {
		t.Fatalf("unproven merge did not park for the automatic admission: state=%s resume=%s effect=%q action=%q",
			stored.State, stored.ResumeState, stored.PendingEffect, stored.ReconcileAction)
	}
	if stored.ReviewedSHA == "" {
		t.Fatalf("the frozen candidate was disturbed by an unproven merge: %+v", stored)
	}
	wait := stored.ExternalWait
	if wait == nil || wait.Class != store.WaitClassWaitable || wait.Phase != store.Merging || wait.Attempts != 1 {
		t.Fatalf("proof outage overlay = %+v", wait)
	}
	if stored.WaitEpisode == nil || stored.WaitDue != wait.NextAttemptAt || wait.NextAttemptAt.IsZero() {
		t.Fatalf("proof outage episode/due = %+v / %s", stored.WaitEpisode, stored.WaitDue)
	}
	if _, err := f.db.OpenAttention(f.ctx, stored.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a parked proof outage produced an attention (%v)", err)
	}
	// The parked cause is a folded single line: the upstream final pass
	// replaces the CLI's intermediate redaction with its placeholder while
	// retaining the bounded 240-rune CLI summary, closed by its truncation
	// ellipsis — no credential material leaks.
	reason := wait.Reason
	_, summary, ok := strings.Cut(reason, "GitHub CLI exited with status 1: ")
	if !ok {
		t.Fatalf("reconcile reason lost the proof cause: %q", reason)
	}
	if strings.ContainsAny(reason, "\r\n") || !strings.Contains(summary, "HTTP 503") ||
		!strings.Contains(summary, "[凭据已省略]") || strings.Contains(reason, "[REDACTED]") ||
		!strings.HasSuffix(summary, "...") ||
		strings.Contains(reason, "ghs_") || strings.Contains(reason, "faketoken") ||
		len([]rune(summary)) > 243 {
		t.Fatalf("the outage cause was not folded, redacted and bounded: %q", reason)
	}
	// Only the exact merged-commit endpoint was ever requested, with the
	// bounded read-retry budget (initial + two retries) for one proof GET.
	oid := f.host.pr.MergeCommitOID
	attempts, readAttempts := 0, func() []string {
		raw, err := os.ReadFile(attemptLog)
		if err != nil {
			t.Fatalf("read gh attempt log: %v", err)
		}
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	for _, attempt := range readAttempts() {
		attempts++
		if attempt != "repos/testorg/project/git/commits/"+oid {
			t.Fatalf("the proof outage requested %q", attempt)
		}
	}
	if attempts != 3 {
		t.Fatalf("the exact merged-commit GET attempted %d times, want the bounded 3", attempts)
	}

	// The parked wait produces no reconcile comment: notification-free is the
	// contract (issue #454). The daemon refuses resolve_unmerged outright on
	// a parked task — the action belongs to the reconcile lifecycle, and a
	// park never carries it.
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "resolve_unmerged", hitl.ChannelControlAPI, nil)
		return err
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("parked wait accepted resolve_unmerged: %v", err)
	}

	// The automatic due admission re-enters the merging phase and re-runs the
	// proof under the outage: inspection-only, the same single PUT, no Issue
	// I/O and no extra merge attempts beyond the proof — and it parks again
	// on the second attempt of one and the same episode.
	time.Sleep(2 * time.Millisecond)
	resumed := f.claimMerging()
	if err := f.engine.Run(f.ctx, resumed); err != nil {
		t.Fatalf("automatic recheck run: %v", err)
	}
	stored, err = f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if f.host.mergeCalls != 1 || f.host.issueReads != 1 || f.host.issueCloseCalls != 0 {
		t.Fatalf("the outage recheck was not inspection-only: PUTs=%d reads=%d closes=%d",
			f.host.mergeCalls, f.host.issueReads, f.host.issueCloseCalls)
	}
	if stored.State != store.Queued || stored.ResumeState != store.Merging ||
		stored.ExternalWait == nil || stored.ExternalWait.Attempts != 2 ||
		stored.ExternalWait.Reason != wait.Reason {
		t.Fatalf("the second outage did not continue the episode: %+v", stored.ExternalWait)
	}
	attempts = 0
	for range readAttempts() {
		attempts++
	}
	if attempts != 6 {
		t.Fatalf("two outage proofs attempted %d times, want the bounded 6", attempts)
	}

	// Restore the strict host so legitimate evidence flows, and the next
	// automatic admission finishes the delivery without any further merge
	// PUT and clears the wait bookkeeping entirely.
	f.engine.GitHub = f.host
	time.Sleep(2 * time.Millisecond)
	resumed = f.claimMerging()
	if err := f.engine.Run(f.ctx, resumed); err != nil {
		t.Fatalf("final automatic run: %v", err)
	}
	stored, err = f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Merged || stored.PendingEffect != "" || stored.ReconcileAction != "" ||
		stored.ExternalWait != nil || stored.WaitEpisode != nil ||
		f.host.mergeCalls != 1 || f.host.issueCloseCalls != 1 {
		t.Fatalf("the verified delivery did not finalize: %+v PUTs=%d closes=%d",
			stored, f.host.mergeCalls, f.host.issueCloseCalls)
	}
}

// TestVerifyMergeRecoveryAcceptsCancel pins the other valid resolution for a
// parked known-merged proof failure: an explicit /cancel resolves the
// attention and cancels the task while the durable verify_merge marker stays
// on the row as evidence.
func TestVerifyMergeRecoveryAcceptsCancel(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	materializeMerge(t, f, head)
	f.host.commitErr = errors.New("fixture GitHub HTTP 503 fetching the exact merge commit")
	seedProofAdmission(f, head, frozen, "", "")
	task := f.claimMerging()
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	stored, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	requireProofReconcile(t, f, stored, "verify_merge:"+head, "HTTP 503")
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	response := fmt.Appendf(nil, `{"text":"/cancel","attention_id":%d,"revision":%d}`, attention.ID, attention.Revision)
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "cancel", hitl.ChannelGitHubComment, response)
		return err
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	stored, err = f.db.Task(f.ctx, f.taskID)
	if err != nil || stored.State != store.Cancelled || stored.ReconcileAction != "" ||
		stored.PendingEffect != "verify_merge:"+head {
		t.Fatalf("cancel did not resolve the parked verification: %+v (%v)", stored, err)
	}
	if _, err := f.db.OpenAttention(f.ctx, f.taskID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cancelled attention is still open: %v", err)
	}
}

// TestUnresolvedMergeIntentResolveUnmergedStillMerges is the F5 control for
// the outcome-unknown merge:<head> intent: parked against an open PR, the
// existing resolve_unmerged handling deliberately re-issues exactly one
// merge PUT and finalizes normally.
func TestUnresolvedMergeIntentResolveUnmergedStillMerges(t *testing.T) {
	f, head, frozen := newProofFixture(t)
	seedProofAdmission(f, head, frozen, "merge:"+head, "resume")
	task := f.claimMerging()
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	stored, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	// The open snapshot keeps the outcome-unknown intent and F4's cause.
	requireProofReconcile(t, f, stored, "merge:"+head, "recorded merge completed")

	// The valid human action deliberately re-merges.
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "resolve_unmerged", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	resumed := f.claimMerging()
	if resumed.ReconcileAction != "resolve_unmerged" || resumed.PendingEffect != "merge:"+head {
		t.Fatalf("resolve_unmerged did not re-admit the merge: %+v", resumed)
	}
	if err := f.engine.Run(f.ctx, resumed); err != nil {
		t.Fatalf("resolve run: %v", err)
	}
	stored, err = f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Merged || stored.PendingEffect != "" || stored.ReconcileAction != "" ||
		f.host.mergeCalls != 1 || f.host.merged != 1 || f.host.issueCloseCalls != 1 || f.host.commitReads != 1 {
		t.Fatalf("the deliberate resolve_unmerged merge did not finalize: %+v PUTs=%d confirmed=%d closes=%d GETs=%d",
			stored, f.host.mergeCalls, f.host.merged, f.host.issueCloseCalls, f.host.commitReads)
	}
}

// TestVerifyMergeRecoveryStaysInspectionOnly covers the F5 marker against
// every later non-merged PR snapshot: open, moved to a different head and an
// unavailable PR read. Each refusal keeps the marker, parks a fresh
// inspection-only reconcile and issues no merge PUT, no evidence GET and no
// Issue call; a final merged snapshot finalizes through /resume alone.
func TestVerifyMergeRecoveryStaysInspectionOnly(t *testing.T) {
	readOutage := errors.New("fixture PR read outage: token [REDACTED]")
	for _, tc := range []struct {
		name, cause       string
		snapshot, restore func(t *testing.T, f *strictFixture, head string)
	}{
		{name: "open-snapshot", cause: "recorded merge completed",
			snapshot: func(_ *testing.T, f *strictFixture, _ string) { f.host.pr.State = "open" },
			restore:  func(_ *testing.T, f *strictFixture, _ string) { f.host.pr.State = "merged" }},
		{name: "different-head-snapshot", cause: "for the reviewed PR",
			snapshot: func(t *testing.T, f *strictFixture, head string) {
				// A maintainer push moved the PR branch after the merge was
				// observed: the snapshot still reads merged at another head.
				if moved := f.commitCandidate("moved-after-merge"); moved == head {
					t.Fatal("fixture did not move the branch")
				}
			},
			restore: func(_ *testing.T, f *strictFixture, head string) {
				f.git(f.origin, "update-ref", "refs/heads/"+strictIssueBranch, head)
			}},
		{name: "unavailable-snapshot", cause: "re-verify the recorded merged PR",
			snapshot: func(_ *testing.T, f *strictFixture, _ string) { f.host.readErrAfterMerge = readOutage },
			restore:  func(_ *testing.T, f *strictFixture, _ string) { f.host.readErrAfterMerge = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, head, frozen := newProofFixture(t)
			materializeMerge(t, f, head)
			// Park the known-merged failure first: the proof outage persists
			// the marker before the evidence read.
			f.host.commitErr = errors.New("fixture GitHub HTTP 503 fetching the exact merge commit")
			seedProofAdmission(f, head, frozen, "", "")
			task := f.claimMerging()
			if err := f.engine.Run(f.ctx, task); err != nil {
				t.Fatalf("engine run: %v", err)
			}
			stored, err := f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			requireProofReconcile(t, f, stored, "verify_merge:"+head, "HTTP 503")

			// The next snapshot contradicts the marker: refuse without any
			// remote write, evidence fetch or Issue call.
			f.host.commitErr = nil
			tc.snapshot(t, f, head)
			f.host.mergeCalls, f.host.commitReads, f.host.issueReads = 0, 0, 0
			resumed := resumeProofTask(t, f)
			if err := f.engine.Run(f.ctx, resumed); err != nil {
				t.Fatalf("resume run: %v", err)
			}
			stored, err = f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if f.host.mergeCalls != 0 || f.host.commitReads != 0 || f.host.issueReads != 0 || f.host.issueCloseCalls != 0 {
				t.Fatalf("a contradicted marker was not inspection-only: PUTs=%d GETs=%d reads=%d closes=%d",
					f.host.mergeCalls, f.host.commitReads, f.host.issueReads, f.host.issueCloseCalls)
			}
			requireProofReconcile(t, f, stored, "verify_merge:"+head, tc.cause)

			// Restoring the merged snapshot finishes the delivery by /resume
			// alone — the marker never authorizes a merge replay.
			tc.restore(t, f, head)
			f.host.mergeCalls, f.host.commitReads, f.host.issueReads = 0, 0, 0
			resumed = resumeProofTask(t, f)
			if err := f.engine.Run(f.ctx, resumed); err != nil {
				t.Fatalf("final resume run: %v", err)
			}
			stored, err = f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != store.Merged || stored.PendingEffect != "" ||
				f.host.mergeCalls != 0 || f.host.issueCloseCalls != 1 {
				t.Fatalf("the verified delivery did not finalize after inspection: %+v PUTs=%d closes=%d",
					stored, f.host.mergeCalls, f.host.issueCloseCalls)
			}
		})
	}
}

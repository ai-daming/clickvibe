package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

type downstreamDeliveryKey struct{}
type settledPRDeliveryKey struct{}

func (e *Engine) afterPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
		return err
	}
	return e.afterConfirmedPush(ctx, task, repo, head)
}

func (e *Engine) afterConfirmedPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	ctx = context.WithValue(ctx, downstreamDeliveryKey{}, true)
	// afterPush and the recovered-push continuation both proved the remote
	// branch tip immediately before this call: the proof carries into the
	// metadata reads so a lagging projection converges without a duplicate
	// branch lookup.
	if err := e.deliverLeadGitHubEdits(ctx, task, repo, head, false, true); err != nil {
		if errors.Is(err, errLeadMetadataConflict) || errors.Is(err, errInvalidLeadGitHubEdits) || errors.Is(err, errUndeliveredLeadInput) {
			routed, routeErr := e.returnUnsentMetadataToLead(ctx, task, head, err)
			if routed && !errors.Is(err, errUndeliveredLeadInput) {
				return nil
			}
			return errors.Join(err, routeErr)
		}
		return err
	}
	if task.PRNumber > 0 {
		pr, err := e.readDeliveryPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		return e.syncPRBody(ctx, task, repo, pr, head, true)
	}
	return e.createPR(ctx, task, repo, head, true)
}

// confirmPushedBranch proves the remote branch tip still matches the
// journaled candidate before any write builds on it.
func (e *Engine) confirmPushedBranch(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	actual, exists, err := e.GitHub.GetBranchSHA(ctx, repo, task.Branch)
	if err != nil {
		return boundedPhaseCause(fmt.Errorf("read authoritative remote branch tip: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read authoritative remote branch tip: %w", err)
	}
	if !exists || actual != head || head == "" {
		if !exists {
			actual = ""
		}
		detail := fmt.Sprintf("GitHub did not confirm the pushed branch at the journaled HEAD (expected %s, got %s)", snapshotSHA(head), snapshotSHA(actual))
		if head == "" || (exists && !merge.ValidCommitOID(actual)) {
			return errors.New(detail)
		}
		return candidateIdentityError{detail}
	}
	return nil
}

// deliveredBodyMatches compares the delivered PR body with the intended one
// after CRLF normalization and edge-space trimming, so transport-introduced
// line-ending or padding differences never re-trigger a body write.
func deliveredBodyMatches(actual, expected string) bool {
	return strings.TrimSpace(strings.ReplaceAll(actual, "\r\n", "\n")) ==
		strings.TrimSpace(strings.ReplaceAll(expected, "\r\n", "\n"))
}

func (e *Engine) syncPRBody(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string, branchConfirmed bool) error {
	if pr.State == "closed" && matchesTaskPRBranches(task, repo, pr) {
		return closedRecoveryPR(pr.Number)
	}
	var err error
	pr, err = e.convergeOpenPR(ctx, task, repo, pr, head, branchConfirmed, e.readDeliveryPR)
	if err != nil {
		return err
	}
	desired := *task
	if staged, ok := ctx.Value(sameHeadDeliveryKey{}).(sameHeadDelivery); ok {
		desired.PRBody = staged.body
	}
	if desired.PRBody == "" || deliveredBodyMatches(pr.Body, buildPRBody(&desired)) {
		return e.recordDeliveredPR(ctx, task, pr, head)
	}
	// A replayed body edit is a new write: before re-journaling it under a
	// recovery authorization, verify the frozen candidate against the
	// current base. A false result without an error means the Lead owns the
	// next step: the stale intent was retired and the drift handed off.
	if proceed, err := e.checkDeliveryReplayBase(ctx, task, repo, head); !proceed {
		return err
	}
	// Recovery may have read an already-current PR without proving the
	// branch. Pin that ref before replaying the journaled write.
	if !branchConfirmed && task.ReconcileAction != "" {
		if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
			return err
		}
		branchConfirmed = true
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	ctx = context.WithValue(ctx, downstreamDeliveryKey{}, true)
	// Journaling a new operation always invalidates any earlier queued
	// recovery authorization: each write binds only to its own record.
	if err := e.updateDelivery(ctx, task, func(t *store.Task) {
		t.PRNumber, t.PRURL = pr.Number, pr.URL
		t.PendingEffect = "update_pr_body:" + head
		t.ReconcileAction = ""
	}); err != nil {
		return err
	}
	return e.updatePRBody(ctx, task, repo, head, branchConfirmed)
}

// updatePRBody performs the journaled PR body write with reconcile-first
// retry. Only a transient, uncertain outcome (network fault or HTTP
// 499/5xx) may be retried, and only after an authoritative read of the
// matching open PR proves the desired body is absent and Lead still has
// authority to issue the write. Permanent
// failures return immediately carrying the original redacted, bounded CLI
// cause; every retry delay is bounded and ctx-aware.
func (e *Engine) updatePRBody(ctx context.Context, task *store.Task, repo config.Repo, head string, branchConfirmed bool) error {
	body := buildPRBody(task)
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		writeErr := e.GitHub.UpdatePRBody(ctx, repo, task.PRNumber, body)
		recovery := codehost.BodyWriteRecoveryFor(writeErr)
		readback := recovery == codehost.BodyWriteReadbackOnly
		if writeErr != nil && recovery == codehost.BodyWriteNotRecoverable {
			return boundedPhaseCause(fmt.Errorf("write PR body: %w", writeErr))
		}
		if writeErr != nil && readback {
			// The known statusless GraphQL diagnostic leaves the write outcome
			// uncertain: only the authoritative readback below may settle it.
			// Honor cancellation before the new read; never back off for a
			// replay — this class is never replayed automatically.
			if err := ctx.Err(); err != nil {
				return boundedPhaseCause(fmt.Errorf("waiting to reconcile the PR body update: %w: %w", err, writeErr))
			}
		} else if writeErr != nil && attempt < maxAttempts {
			timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return boundedPhaseCause(fmt.Errorf("waiting to reconcile the PR body update: %w: %w", ctx.Err(), writeErr))
			case <-timer.C:
			}
		}

		// The previous write may have landed. A matching, open PR is the
		// evidence required to either confirm delivery or replay the write.
		pr, readErr := e.readDeliveryPR(ctx, repo, task.PRNumber)
		if readErr == nil {
			pr, readErr = e.convergeOpenPR(ctx, task, repo, pr, head, branchConfirmed, e.readDeliveryPR)
		}
		if readErr != nil {
			if writeErr == nil {
				return readErr
			}
			writeCause := boundedPhaseCause(writeErr)
			if recovery == codehost.BodyWriteReconcileAndRetry {
				// The write is a provider-recognized uncertainty whose generic
				// CLI class can be deterministic (a plain HTTP 499 on the PR
				// body edit). The authoritative read-back is the phase
				// evidence that decides whether the task waits or pauses:
				// carry the read error with its own class and diagnostic, and
				// keep the bounded, redacted write cause as text only so the
				// generic write class cannot veto a waitable read failure.
				return fmt.Errorf("could not reconcile the PR body update (%w): %s", readErr, writeCause.Error())
			}
			return fmt.Errorf("could not reconcile the PR body update (%w): %w", readErr, writeCause)
		}
		if writeErr == nil || deliveredBodyMatches(pr.Body, body) {
			return e.recordDeliveredPR(ctx, task, pr, head)
		}
		if readback {
			// The readback proved the requested body absent (stale or
			// human-modified). This diagnostic is never replayed: keep the
			// pending update_pr_body intent and surface the bounded original
			// cause — a human decides on any retry.
			return boundedPhaseCause(fmt.Errorf("PR body update not confirmed, the update stays pending: %w", writeErr))
		}
		// Readback proved the requested change absent. Recheck the journal
		// and Lead input together before admitting another write.
		err := e.Store.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if !sameDeliverySnapshot(current, *task) {
				return store.ErrConflict
			}
			_, err = checkLeadDeliveryAdmission(ctx, tx, current)
			return err
		})
		if errors.Is(err, errUndeliveredLeadInput) {
			if releaseErr := e.releaseObservedDelivery(ctx, task, "update_pr_body:"+head, err); releaseErr != nil {
				return releaseErr
			}
		}
		if err != nil {
			return err
		}
		if attempt == maxAttempts {
			return boundedPhaseCause(fmt.Errorf("write PR body: %w", writeErr))
		}
	}
}

func (e *Engine) createPR(ctx context.Context, task *store.Task, repo config.Repo, head string, branchConfirmed bool) error {
	if task.ReconcileAction != "" {
		// A replay is a new write and still needs a valid local candidate.
		if proceed, err := e.checkDeliveryReplayBase(ctx, task, repo, head); !proceed {
			return err
		}
	}
	if !branchConfirmed {
		if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
			return err
		}
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	// Journaling a new operation always invalidates any earlier queued
	// recovery authorization: each write binds only to its own record.
	if err := e.updateDelivery(ctx, task, func(t *store.Task) {
		t.PendingEffect = "create_pr:" + head
		t.ReconcileAction = ""
	}); err != nil {
		return err
	}
	pr, err := e.GitHub.CreatePR(ctx, repo, task.Branch, task.Title, buildPRBody(task))
	if err != nil {
		return boundedPhaseCause(fmt.Errorf("create candidate PR: %w", err))
	}
	// CreatePR validates both repositories from the REST write receipt.
	// Its projection predates SameRepositoryHead on the read adapters.
	pr.SameRepositoryHead = true
	return e.confirmPR(ctx, task, repo, pr, head, true)
}

func (e *Engine) confirmPR(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string, branchConfirmed bool) error {
	pr, err := e.convergeOpenPR(ctx, task, repo, pr, head, branchConfirmed, e.readDeliveryPR)
	if err != nil {
		return err
	}
	return e.recordDeliveredPR(ctx, task, pr, head)
}

func (e *Engine) recordDeliveredPR(ctx context.Context, task *store.Task, pr merge.PullRequest, head string) error {
	started := time.Now()
	desired := *task
	if staged, ok := ctx.Value(sameHeadDeliveryKey{}).(sameHeadDelivery); ok {
		desired.PRBody = staged.body
	}
	if desired.PRBody != "" && !deliveredBodyMatches(pr.Body, buildPRBody(&desired)) {
		return fmt.Errorf("GitHub did not confirm the delivered PR body")
	}
	ctx = context.WithValue(ctx, settledPRDeliveryKey{}, true)
	err := e.updateDelivery(ctx, task, func(t *store.Task) {
		t.PRNumber, t.PRURL, t.PendingEffect, t.ReconcileAction = pr.Number, pr.URL, "", ""
		t.ApprovedSHA, t.ReconcileReason = "", ""
		if t.ReviewedSHA != head || t.ReviewedIssueDigest == "" {
			t.ReviewedSHA = ""
		}
		t.State = store.Reviewing
	})
	if err == nil && task.State == store.Reviewing {
		// Successful candidate binding/freeze (#378): one bounded timing
		// milestone at the exact head argument and frozen base.
		logPhaseTiming(task, "candidate_frozen", started,
			"candidate", head, "base", task.ReviewedBaseSHA)
	}
	return err
}

func matchesTaskPR(task *store.Task, repo config.Repo, pr merge.PullRequest, head string) bool {
	return matchesTaskPRBranches(task, repo, pr) && pr.HeadSHA == head && head != ""
}

func matchesTaskPRBranches(task *store.Task, repo config.Repo, pr merge.PullRequest) bool {
	return pr.Number > 0 && (task.PRNumber == 0 || task.PRNumber == pr.Number) && pr.URL != "" &&
		pr.HeadBranch == task.Branch && pr.BaseBranch == repo.BaseBranch
}

// recoveredPRIdentityErr reports why a recovered PR is not the pushed
// candidate: the PR identity (number, task branch, configured base) and the
// exact journaled candidate commit must both match.
func recoveredPRIdentityErr(task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if !matchesTaskPRBranches(task, repo, pr) {
		return fmt.Errorf("PR #%d does not match the recorded task branch and configured base (identity fields: number, URL, head branch, base branch; head expected %s, got %s)",
			pr.Number, snapshotSHA(head), snapshotSHA(pr.HeadSHA))
	}
	if head == "" || pr.HeadSHA != head {
		return fmt.Errorf("PR #%d moved off the recorded candidate commit (expected %s, got %s)",
			pr.Number, snapshotSHA(head), snapshotSHA(pr.HeadSHA))
	}
	return nil
}

// deliveryPRReader is the optional narrow delivery read. Production clients
// implement it; test fakes without it fall back to the full PR read.
type deliveryPRReader interface {
	GetPRDelivery(context.Context, config.Repo, int) (merge.PullRequest, error)
}

// readDeliveryPR reads one known PR with the narrow delivery evidence
// (identity, state, body — no CI gate queries) when the client supports it.
func (e *Engine) readDeliveryPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	read := e.GitHub.GetPR
	if r, ok := e.GitHub.(deliveryPRReader); ok {
		read = r.GetPRDelivery
	}
	pr, err := read(ctx, repo, number)
	if err != nil {
		return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("read delivery PR #%d: %w", number, err))
	}
	return pr, nil
}

// updateDelivery checks the snapshot used to authorize or settle a journaled write.
func (e *Engine) updateDelivery(ctx context.Context, task *store.Task, fn func(*store.Task)) error {
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameDeliverySnapshot(current, *task) {
			return store.ErrConflict
		}
		var turnID int64
		var heldReview bool
		_, decisionDelivery := ctx.Value(leadEffectTurnKey{}).(int64)
		_, downstream := ctx.Value(downstreamDeliveryKey{}).(bool)
		_, confirmedPR := ctx.Value(settledPRDeliveryKey{}).(bool)
		if decisionDelivery || downstream || confirmedPR {
			turnID, err = checkLeadDeliveryAdmission(ctx, tx, current)
			if err != nil {
				effect := reconcile.Parse(current.PendingEffect).Kind
				if !errors.Is(err, errUndeliveredLeadInput) || !confirmedPR ||
					(effect != reconcile.CreatePR && effect != reconcile.UpdatePRBody) {
					return err
				}
				heldReview = true
			}
		}
		if staged, ok := ctx.Value(sameHeadDeliveryKey{}).(sameHeadDelivery); ok && !heldReview {
			applyLeadDoneEvidence(&current, staged.verdict, staged.body, staged.base)
		}
		fn(&current)
		if confirmedPR {
			if heldReview {
				current.State = store.Running
			} else if err := tx.RetireLeadBlocker(current.ID); err != nil {
				return err
			}
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if turnID != 0 && current.PendingEffect != "" {
			if err := tx.BindLeadDecisionEffect(current.ID, turnID, current.PendingEffect); err != nil {
				return err
			}
		}
		updated = current
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

func sameDeliverySnapshot(current, expected store.Task) bool {
	return current.ExecutionGeneration == expected.ExecutionGeneration &&
		current.State == expected.State && current.PendingEffect == expected.PendingEffect &&
		current.ReconcileAction == expected.ReconcileAction && current.Branch == expected.Branch &&
		current.PRNumber == expected.PRNumber && current.PRBody == expected.PRBody &&
		current.ReviewedSHA == expected.ReviewedSHA && current.ApprovedSHA == expected.ApprovedSHA &&
		current.ReviewedBaseSHA == expected.ReviewedBaseSHA && current.ReviewedIssueDigest == expected.ReviewedIssueDigest &&
		current.EffectiveBaseBranch == expected.EffectiveBaseBranch &&
		(expected.ReconcileAction == "" || current.Revision == expected.Revision)
}

// recoveryConflict marks a lost recovery CAS so the stale snapshot never
// pauses over a journal another writer already changed.
func recoveryConflict(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("task or journal changed during the recovery read-back: %w", err)
	}
	return err
}

// deliveryCandidateErr requires the exact journaled candidate before a
// merged PR settles a journaled creation or body update. The lifecycle merge
// convergence for a stale push stays independent of the journal.
func deliveryCandidateErr(effect reconcile.Effect, pr merge.PullRequest) error {
	if (effect.Kind == reconcile.CreatePR || effect.Kind == reconcile.UpdatePRBody) &&
		(effect.Identity == "" || pr.HeadSHA != effect.Identity) {
		return fmt.Errorf("PR #%d merged off the recorded candidate commit", pr.Number)
	}
	return nil
}

// classifyRecoveredPR is the shared read-back verdict for recovered
// creations and body updates: PR identity (number, task branch, configured
// base) and the exact journaled candidate must match, and the remote state —
// including a merge that landed between two reads — decides the outcome.
func classifyRecoveredPR(task *store.Task, repo config.Repo, pr merge.PullRequest, head string) (state string, bodyDrift bool, err error) {
	if err := recoveredPRIdentityErr(task, repo, pr, head); err != nil {
		return "", false, err
	}
	switch pr.State {
	case "merged", "closed", "open":
	default:
		return "", false, fmt.Errorf("PR #%d has invalid lifecycle state", pr.Number)
	}
	return pr.State, pr.State == "open" && task.PRBody != "" && !deliveredBodyMatches(pr.Body, buildPRBody(task)), nil
}

// settleRecoveredPR settles one recovered creation purely from the shared
// read-back verdict: a proven merged PR converges terminally while storing
// the discovered identity, then runs post-merge branch cleanup. A closed-unmerged
// or moved/wrong PR never settles or writes. An open matching PR advances
// review after the queued authorization is consumed under the recovery CAS,
// and a mismatching body only arms a separately authorized body repair.
func (e *Engine) settleRecoveredPR(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if pr.State == "open" {
		var err error
		pr, err = e.convergeOpenPR(ctx, task, repo, pr, head, false, e.readDeliveryPR)
		if err != nil {
			return err
		}
	}
	state, bodyDrift, err := classifyRecoveredPR(task, repo, pr, head)
	if err != nil {
		return err
	}
	switch state {
	case "merged":
		return e.finalizeRecoveredMergedTask(ctx, task, repo, pr)
	case "closed":
		return closedRecoveryPR(pr.Number)
	}
	if bodyDrift {
		// Arm a separate, explicitly authorized body repair; the recovered
		// creation authorization never bleeds into a body edit.
		if err := e.updateDelivery(ctx, task, func(t *store.Task) {
			t.PRNumber, t.PRURL = pr.Number, pr.URL
			t.PendingEffect = "update_pr_body:" + head
			t.ReconcileAction = ""
		}); err != nil {
			return recoveryConflict(err)
		}
		return fmt.Errorf("GitHub did not confirm the delivered PR body")
	}
	return e.recordDeliveredPR(ctx, task, pr, head)
}

func (e *Engine) recoverEffect(ctx context.Context, task *store.Task, repo config.Repo) error {
	effect := reconcile.Parse(task.PendingEffect)
	if effect.Kind == reconcile.Invalid || effect.Kind == reconcile.None {
		return fmt.Errorf("invalid durable operation record")
	}
	if effect.Kind == reconcile.UpdateGitHubMetadata {
		// The journaled metadata delivery is recovered only in the running
		// phase for the exact recorded effect, reconcile-first: the remote
		// candidate branch is confirmed before any write, then the ordinary
		// delivery continues deterministically. (The external phase mapping
		// for this kind lives with the rest of hitl.EffectPhase.)
		if task.State != store.Running || strings.TrimSpace(task.Branch) == "" || effect.Identity == "" {
			return fmt.Errorf("durable operation does not match the current phase or task branch")
		}
		switch action := task.ReconcileAction; {
		case action == reconcile.Cancel:
			return fmt.Errorf("the cancelled recovery was interrupted before finishing")
		case effect.Authorizes(action), action == reconcile.Resume:
			if err := e.confirmPushedBranch(ctx, task, repo, effect.Identity); err != nil {
				return err
			}
			if err := e.deliverLeadGitHubEdits(ctx, task, repo, effect.Identity, true, true); err != nil {
				// Acceptance (c) for the automatic wait recovery: remote
				// evidence that conflicts with the recorded operation keeps
				// the existing reconcile pause with the journal and its
				// pending evidence preserved (the read arm above left the
				// row pending). The manual and legacy handback and the
				// newer-human-input routing stay for every other admission.
				if errors.Is(err, errLeadMetadataConflict) && episodeBackedRecovery(*task) {
					return err
				}
				if !errors.Is(err, errUndeliveredLeadInput) && !errors.Is(err, errLeadMetadataConflict) {
					return err
				}
				routed, routeErr := e.returnUnsentMetadataToLead(ctx, task, effect.Identity, err)
				if routed {
					return nil
				}
				return errors.Join(err, routeErr)
			}
			return e.continueRecoveredPush(ctx, task, repo, effect.Identity)
		default:
			return fmt.Errorf("the interrupted external operation has no valid recovery authorization")
		}
	}
	if task.State != hitl.EffectPhase(effect.Kind) || strings.TrimSpace(task.Branch) == "" {
		return fmt.Errorf("durable operation does not match the current phase or task branch")
	}
	if repo.GitMergeQueue != nil && effect.Kind == reconcile.CloseIssue {
		// Queue repos never reinterpret legacy merge:/verify_merge: intents:
		// only a journaled close_issue recovery finalizes, under the same
		// explicit resume authorization and exact reviewed-HEAD identity the
		// legacy path requires.
		if task.ReconcileAction != "resume" || task.ReviewedSHA != effect.Identity {
			return store.ErrConflict
		}
		return e.finalizeQueueLanding(ctx, task, repo)
	}

	// Running recovery uses the same lifecycle evidence as fresh Lead
	// startup. Merge recovery keeps its exact-head PR read and merge guard.
	var associated merge.PullRequest
	if task.State == store.Running {
		pr, err := e.readRecordedPR(ctx, task, repo)
		if err != nil {
			return err
		}
		switch pr.State {
		case "merged":
			// The lifecycle merge convergence stays independent of the journal
			// for a stale push; a journaled delivery operation additionally
			// requires the exact journaled candidate before any settle.
			if err := deliveryCandidateErr(effect, pr); err != nil {
				return err
			}
			return e.finalizeRecoveredMergedTask(ctx, task, repo, pr)
		case "closed":
			return closedRecoveryPR(pr.Number)
		case "open":
			associated = pr
		default:
			if task.PRNumber > 0 {
				return fmt.Errorf("PR #%d has invalid lifecycle state", task.PRNumber)
			}
		}
	}
	// Invalid, unsupported (including a bare resume_confirm) and stale
	// queued actions fail closed: the journal is preserved and nothing is
	// written, with a diagnostic that names the facts, not a command.
	action := task.ReconcileAction
	switch {
	case action == reconcile.Cancel:
		return fmt.Errorf("the cancelled recovery was interrupted before finishing")
	case effect.Authorizes(action), action == reconcile.Resume,
		action == reconcile.ResolveUnmerged && effect.Allows(action):
	case action == reconcile.ResolveUnmerged:
		return fmt.Errorf("legacy merge authorization cannot recover this delivery operation")
	default:
		if strings.HasPrefix(action, reconcile.ResumeConfirm) {
			return fmt.Errorf("the queued explicit recovery authorization does not match the current journaled operation")
		}
		return fmt.Errorf("the interrupted external operation has no valid recovery authorization")
	}
	explicit := action == reconcile.ResolveUnmerged
	head := effect.Identity
	switch effect.Kind {
	case reconcile.Push:
		return e.recoverPush(ctx, task, repo, head)
	case reconcile.CreatePR:
		var (
			pr     merge.PullRequest
			exists bool
			err    error
		)
		if associated.Number > 0 {
			// Lifecycle evidence omits the body. Read the recorded PR with the
			// narrow delivery read and never search for a replacement.
			pr, err = e.readDeliveryPR(ctx, repo, associated.Number)
			exists = err == nil
		} else {
			pr, exists, err = e.GitHub.FindPR(ctx, repo, task.Branch)
		}
		if err != nil {
			return err
		}
		if exists {
			// Confirm the discovered identity, state and candidate through
			// the shared read-back verdict.
			return e.settleRecoveredPR(ctx, task, repo, pr, head)
		}
		// The previous create did not land. Gate and prove the exact branch
		// before admitting another write under the queued authorization.
		writeCtx := context.WithValue(ctx, downstreamDeliveryKey{}, true)
		err = e.createPR(writeCtx, task, repo, head, false)
		return e.releaseObservedDelivery(ctx, task, effect.Record(), err)
	case reconcile.UpdatePRBody:
		if associated.Number <= 0 || task.PRBody == "" {
			return fmt.Errorf("recorded PR body update is missing its PR or intended body")
		}
		pr, err := e.readDeliveryPR(ctx, repo, associated.Number)
		if err != nil {
			return err
		}
		if pr.State == "merged" || pr.State == "closed" {
			// A merge between the lifecycle and delivery reads still
			// requires exact journaled candidate identity.
			return e.settleRecoveredPR(ctx, task, repo, pr, head)
		}
		writeCtx := context.WithValue(ctx, downstreamDeliveryKey{}, true)
		err = e.syncPRBody(writeCtx, task, repo, pr, head, false)
		return e.releaseObservedDelivery(ctx, task, effect.Record(), err)
	case reconcile.Merge:
		if task.PRNumber <= 0 || task.ReviewedSHA != head {
			return fmt.Errorf("recorded merge does not match the reviewed PR and HEAD")
		}
		pr, err := e.readMergedPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if err := verifyPRIdentity(task, repo, pr); err != nil {
			return err
		}
		if pr.State == "closed" {
			return closedRecoveryPR(pr.Number)
		}
		if pr.State == "merged" {
			// A reviewed merge-delivery finalization: the exact ordered-parent
			// proof and the source-issue closure gate run inside finalizeMerge.
			return e.finalizeMerge(ctx, task, repo, pr)
		}
		if !matchesTaskPR(task, repo, pr, head) {
			return fmt.Errorf("PR moved after the recorded merge operation")
		}
		if pr.State != "open" {
			return fmt.Errorf("GitHub did not confirm the recorded merge completed")
		}
		if !explicit {
			return fmt.Errorf("GitHub did not confirm the recorded merge completed: the matching PR is still open")
		}
		if repo.GitMergeQueue != nil {
			return audit.FreshCause{Detail: "The recorded GitHub merge is still open. Restore the prior direct merge configuration to replay it."}
		}
		return e.merge(ctx, task, repo)
	case reconcile.CloseIssue:
		if task.ReconcileAction != "resume" || task.State != store.Merging ||
			task.ReviewedSHA != head || task.PRNumber <= 0 {
			return store.ErrConflict
		}
		pr, err := e.readMergedPR(ctx, repo, task.PRNumber)
		if err != nil {
			return fmt.Errorf("verify merged PR before resuming issue closure: %w", err)
		}
		return e.finalizeMerge(ctx, task, repo, pr)
	case reconcile.VerifyMerge:
		// The known-merged marker is inspection-only: resume re-runs the proof
		// gate alone; a later open/moved/missing snapshot keeps the marker and
		// parks again (no merge replay, no Issue I/O). Only /resume (or the
		// valid /cancel) applies; resolve_unmerged is refused.
		if task.State != store.Merging || task.ReconcileAction != "resume" ||
			task.ReviewedSHA != head || task.PRNumber <= 0 {
			return store.ErrConflict
		}
		pr, err := e.readMergedPR(ctx, repo, task.PRNumber)
		if err != nil {
			return fmt.Errorf("re-verify the recorded merged PR: %w", err)
		}
		if pr.State == "merged" && matchesTaskPR(task, repo, pr, head) {
			return e.finalizeMerge(ctx, task, repo, pr)
		}
		return fmt.Errorf("GitHub did not confirm the recorded merge completed for the reviewed PR. Merge-commit verification is still pending")
	default:
		return fmt.Errorf("invalid durable operation record")
	}
}

func closedRecoveryPR(number int) error {
	return fmt.Errorf("PR #%d is closed and unmerged. Reopen the same PR on GitHub before requesting recovery", number)
}

// readMergedPR reads one recorded PR for the merging-phase recovery and
// finalization paths: the narrow lifecycle projection plus the reported
// mergeCommit — exactly the evidence the reviewed ordered-parent proof
// consumes. Mergeability, required-check rollup and the CI query stay
// reserved for the live merge guard.
func (e *Engine) readMergedPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return e.GitHub.GetPRLifecycle(ctx, repo, number)
}

func (e *Engine) recoverPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	got, exists, err := e.GitHub.GetBranchSHA(ctx, repo, task.Branch)
	if err != nil {
		return boundedPhaseCause(fmt.Errorf("reconcile pushed branch tip: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reconcile pushed branch tip: %w", err)
	}
	if exists && got == head && head != "" {
		// The push is confirmed. Proceed with normal delivery and journal
		// any subsequent write as a separate operation.
		return e.continueRecoveredPush(ctx, task, repo, head)
	}
	if exists {
		// After a rejected or manually reopened review ReviewedSHA is cleared.
		// The report still identifies the previous reviewed branch head.
		prior := task.ReviewedSHA
		if prior == "" && task.ReviewReport != "" {
			prior = storedReviewBaseline(task.ReviewReport)
		}
		if got != prior || task.PRNumber == 0 {
			return fmt.Errorf("a different commit now occupies the recorded branch (expected %s, got %s)", snapshotSHA(head), snapshotSHA(got))
		}
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
	if err != nil {
		return fmt.Errorf("GitHub did not confirm the recorded push completed: %w", err)
	}
	if proceed, err := e.checkDeliveryBase(ctx, task, repo, ws, head); !proceed {
		if err != nil {
			return fmt.Errorf("GitHub did not confirm the recorded push completed: %w", err)
		}
		return nil
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	// Consume authorization immediately before the push. The journal persists.
	writeCtx := context.WithValue(ctx, downstreamDeliveryKey{}, true)
	if err := e.updateDelivery(writeCtx, task, func(t *store.Task) { t.ReconcileAction = "" }); err != nil {
		return e.releaseObservedDelivery(ctx, task, "push:"+head, err)
	}
	if err := e.Worktrees.PushSHA(ctx, repo, ws, head); err != nil {
		return err
	}
	if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
		return err
	}
	return e.continueRecoveredPush(ctx, task, repo, head)
}

// continueRecoveredPush has read back the exact candidate. A newer reply
// can stop further delivery while the completed push is settled.
func (e *Engine) continueRecoveredPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	decision, err := e.Store.UnsettledLeadDecision(ctx, task.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && decision.Action == "done" && decision.Status != store.LeadDecisionPending {
		plan, err := decodeLeadDecision(decision)
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, sameHeadDeliveryKey{}, sameHeadDelivery{
			base: task.ReviewedBaseSHA, body: leadDoneBody(*task, plan.Verdict), verdict: plan.Verdict,
		})
	}
	err = e.afterConfirmedPush(ctx, task, repo, head)
	return e.releaseObservedDelivery(ctx, task, "push:"+head, err)
}

// The remote state was read before admission lost to newer input. Settle
// that operation and let Lead consider the pending reply before more work.
func (e *Engine) releaseObservedDelivery(ctx context.Context, task *store.Task, effect string, cause error) error {
	if !errors.Is(cause, errUndeliveredLeadInput) {
		return cause
	}
	if task.PendingEffect == "" {
		return nil
	}
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Running || current.PendingEffect != effect ||
			!sameDeliverySnapshot(current, *task) {
			return store.ErrConflict
		}
		if _, err := tx.RetireUnsentLeadGitHubEdits(task.ID); err != nil {
			return err
		}
		current.PendingEffect, current.ReconcileAction = "", ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

// checkDeliveryReplayBase verifies the baseline of the journaled HEAD
// before a resumed delivery performs a new write. A landed effect can be
// confirmed from GitHub alone; a false result without an error means the
// stale intent was retired and the verified drift handed off to the Lead.
func (e *Engine) checkDeliveryReplayBase(ctx context.Context, task *store.Task, repo config.Repo, head string) (bool, error) {
	if task.ReconcileAction == "" {
		return true, nil
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
	if err != nil {
		return false, err
	}
	return e.checkDeliveryBase(ctx, task, repo, ws, head)
}

// checkDeliveryBase pins the local worktree to the recorded operation
// (branch and exact HEAD) and verifies the frozen tip, or checks ancestry
// for a legacy operation. On drift it retires the obsolete intent via
// handleBaseDrift so the Lead re-syncs and produces a fresh candidate.
func (e *Engine) checkDeliveryBase(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace, head string) (bool, error) {
	if ws.Branch != task.Branch {
		return false, fmt.Errorf("local branch differs from the recorded operation")
	}
	current, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return false, err
	}
	if current != head {
		return false, fmt.Errorf("local HEAD differs from the recorded operation")
	}
	if task.ReviewedBaseSHA == "" || repo.GitMergeQueue != nil {
		// Legacy operations have no frozen tip. Verify the candidate's
		// ancestry, or the existence of the target ref for queue delivery.
		_, drifted, err := e.gateCandidateAncestry(ctx, task, repo, ws)
		return !drifted && err == nil, err
	}
	if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, task.ReviewedBaseSHA); err != nil {
		if errors.Is(err, baseDriftHandled) {
			return false, nil
		}
		return false, err
	}
	// Older journals may carry a frozen tip without Done Gate evidence.
	drifted, err := e.gateCandidateAtBase(ctx, task, repo, ws, task.ReviewedBaseSHA)
	return !drifted && err == nil, err
}

func storedReviewBaseline(report string) string {
	// Recovery uses the previous commit identity from the archived report.
	// The report itself never authorizes a merge or a new approval.
	var evidence struct {
		Baseline string `json:"baseline"`
	}
	raw := strings.TrimSpace(report)
	if body, ok := strings.CutPrefix(raw, "```json\n"); ok {
		raw, ok = strings.CutSuffix(body, "\n```")
		if !ok {
			return ""
		}
	}
	if err := json.Unmarshal([]byte(raw), &evidence); err != nil {
		return ""
	}
	return evidence.Baseline
}

var errReviewContractRedirected = errors.New("review contract changed before merge")

func (e *Engine) merge(ctx context.Context, task *store.Task, repo config.Repo) error {
	if repo.GitMergeQueue != nil {
		// Native Git merge queue lane: the exact reviewed HEAD is submitted
		// for integration into the live base; the manual approval policy and
		// the reviewed-HEAD requirement are enforced inside queueMerge.
		return e.queueMerge(ctx, task, repo)
	}
	if task.ReviewedSHA == "" {
		return fmt.Errorf("merge requires an approved review at the exact HEAD")
	}
	if repo.MergePolicy == "manual" && task.ApprovedSHA == "" {
		proceed, err := e.validateReviewBeforeMergeApproval(ctx, task, repo, nil)
		if err != nil || !proceed {
			return err
		}
		if task.ReviewedBaseSHA != "" {
			ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
			if err != nil {
				return err
			}
			if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, task.ReviewedBaseSHA); err != nil {
				if errors.Is(err, baseDriftHandled) {
					return nil
				}
				return err
			}
		}
		return e.readyForApproval(ctx, task, nil, nil)
	}
	if task.ApprovedSHA != "" && task.ApprovedSHA != task.ReviewedSHA {
		return fmt.Errorf("approval does not match the candidate reviewed HEAD")
	}
	interval, limit := e.CIPollInterval, e.CIWaitLimit
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
	if err != nil {
		return err
	}
	if task.ReviewedBaseSHA == "" {
		// A live pre-existing merge approval without a frozen baseline came
		// from an old candidate. Do not authorize it by checking the latest
		// local HEAD: send it to a fresh review instead, clearing the
		// approved/reviewed HEAD while leaving the drift counter unchanged.
		if err := e.update(ctx, task, func(t *store.Task) {
			t.ApprovedSHA, t.ReviewedSHA = "", ""
			// Clear any stale merge intent and reconciliation bookkeeping so
			// the next phase cannot replay a journaled merge:<sha> from the
			// wrong (fresh-review) state.
			t.PendingEffect, t.ReconcileAction, t.ReconcileReason = "", "", ""
			// Return the re-review to the coding queue for admission.
			t.State, t.ResumeState = store.Queued, store.Reviewing
		}); err != nil {
			return err
		}
		return nil
	}
	parent, err := e.latestRun(ctx, task.ID, roleLead)
	if err != nil {
		return err
	}
	fetchBase := func(context.Context) (string, error) {
		// Fresh Git read through the shared worktree; the guard runs this
		// under the (repo, base_branch) merge lock so a concurrent merge can
		// never advance the base between the check and the merge. The fetch
		// is deliberately bounded by the task context, never by the hosted-CI
		// poll window: a window expiry mid-fetch must not kill a real git
		// update-ref (a killed ref update strands a tracking-ref lock and
		// hides an I/O failure as pending), it only ends the poll cycle.
		base, err := e.Worktrees.FetchBase(ctx, repo, ws)
		if err != nil {
			return "", boundedPhaseCause(err)
		}
		return base, nil
	}
	// Exact human authorization covers this candidate (including an explicit
	// replay of the still-journaled merge). The guard still checks all SHAs.
	authorizedReplay := task.PendingEffect == "merge:"+task.ReviewedSHA &&
		task.ReconcileAction == reconcile.ResolveUnmerged
	// Durable hosted-CI wait state for the guarded merge (#515). The prior
	// record comes from the claim when the binding still matches; a stale
	// record is retired before any new wait evidence is written. The merge
	// loop never uses a deferred review result: a resume always re-runs the
	// full guarded merge including its approval, contract and readback gates.
	prior := e.ciWaitPriorFor(task, store.Merging, task.ReviewedSHA, repo.BaseBranch, "", task.ReviewedIssueDigest)
	var tracker *ciWaitTracker
	parkMergeWait := func(now time.Time) error {
		// Local expiry parks WITHOUT escalating and WITHOUT re-observing a
		// possibly stale or inconclusive snapshot: bounds are evaluated only
		// on a fresh, matching, confirmed pending read (the ErrChecksPending
		// path below). parkCIWait bounds the next due by the earliest active
		// deadline so a reached bound rechecks and escalates then. The caller
		// guarantees tracker is non-nil: an episode with no confirmed pending
		// observation is an ordinary read failure, never a hosted-CI wait.
		return e.parkCIWait(ctx, task, store.Merging, tracker, task.ReviewedSHA, repo.BaseBranch, "",
			task.ReviewedIssueDigest, nil, now)
	}
	// Local workspace preparation and journal reads precede CI polling.
	// Start the window at the first guarded read, not during Git setup.
	window := e.mergePollWindow
	if window == nil {
		window = context.WithTimeout
	}
	waitCtx, cancel := window(ctx, limit)
	defer cancel()
	for {
		var writer *runlog.Writer
		var leave func()
		effectCtx := ctx
		pr, err := e.Guard.MergeWithSnapshot(waitCtx, repo, task.PRNumber, task.ReviewedSHA, task.ReviewedBaseSHA, fetchBase, func(snapshot merge.PullRequest) error {
			if err := waitCtx.Err(); err != nil {
				return err
			}
			// Final admission runs under the service hot-config read guard:
			// the effective branch and path protection is re-resolved from the
			// current config with the task's pinned target, and the intent
			// journal commits before the guard releases — immediately before
			// the remote write. The guard never spans the PUT or the post-write
			// readback, so a reload can only gate the next admission, never an
			// in-flight write.
			unlock := e.lockHotSettings()
			defer unlock()
			admission := repo
			if e.ResolveRepo != nil {
				fresh, resolveErr := e.ResolveRepo(waitCtx, task.Repo)
				if resolveErr != nil {
					return resolveErr
				}
				admission = fresh
			}
			pinned, pinErr := e.resolveTaskTarget(waitCtx, task, admission, false)
			if pinErr != nil {
				return pinErr
			}
			admission = pinned
			if approval := protectedBranchApproval(admission); approval != nil && task.ApprovedSHA == "" {
				return approval
			}
			if admission.MergePolicy == "auto-if-green" && task.ApprovedSHA == "" && len(admission.ProtectedPaths) > 0 {
				// An exact approval for the reviewed HEAD already satisfies the
				// tightened rules; a resolve_unmerged replay does not, so the
				// paths gate covers it too — begin only runs after the guard's
				// own read proved the PR open at the reviewed head, i.e. the
				// original unknown-outcome write did not land.
				if err := e.checkProtectedPaths(waitCtx, task, admission, fetchBase); err != nil {
					return err
				}
				if err := waitCtx.Err(); err != nil {
					return err
				}
			}
			proceed, err := e.validateLandingReview(waitCtx, task, admission, &snapshot, "", false)
			if err != nil {
				return err
			}
			if !proceed {
				return errReviewContractRedirected
			}
			// Contract validation reads the Issue even for legacy outcomes.
			// Confirm the authoritative target before journaling the PUT.
			if _, err := merge.CheckBase(waitCtx, task.ReviewedBaseSHA, fetchBase); err != nil {
				return fmt.Errorf("merge review evidence: refresh target base after checking the contract: %w", err)
			}

			// Carry the same admission into issue closure, which may continue
			// after the merge guard releases its lock and its CI deadline.
			admitted, endEffect, err := e.beginEffect(ctx)
			if err != nil {
				return err
			}
			effectCtx = admitted
			leave = endEffect
			record := store.Run{TaskID: task.ID, Role: roleMerge, Label: "guarded merge", Backend: "github"}
			if parent != nil {
				record.ParentRunID = &parent.ID
			}
			writer, err = runlog.Open(waitCtx, e.Store, e.LogRoot, *task, record, "")
			if err != nil {
				return err
			}
			return e.updateDelivery(waitCtx, task, func(t *store.Task) {
				t.PendingEffect = "merge:" + t.ReviewedSHA
				t.ReconcileAction = ""
			})
		})
		if leave != nil {
			defer leave()
		}
		if writer != nil {
			record := writer.Run
			// Only an acknowledged, confirmed readback may carry the
			// observed-merged summary — and even then it stays a snapshot, not
			// delivery success: the merge-commit proof and issue closure
			// verify afterwards. Failed guards keep finishRun's own report.
			if err == nil {
				record.Summary = fmt.Sprintf("PR #%d readback observed merged; delivery verification pending", pr.Number)
			}
			if finishErr := finishRun(effectCtx, writer, record, err); finishErr != nil {
				return finishErr
			}
		}
		if err == nil {
			return e.finalizeMerge(effectCtx, task, repo, pr)
		}
		if errors.Is(err, errReviewContractRedirected) {
			return nil
		}
		var approval *mergeApproval
		if errors.As(err, &approval) {
			var retire func(*store.Task)
			if authorizedReplay {
				// The guard's own read confirmed the PR open at the reviewed
				// head, so the journaled merge did not land. Retire only the
				// superseded pending intent before the new approval pause.
				retire = func(t *store.Task) {
					t.PendingEffect, t.ReconcileAction, t.ReconcileReason = "", "", ""
				}
			}
			return e.readyForApproval(ctx, task, retire, approval)
		}
		var observedMerge *mergedDuringFilesRead
		if errors.As(err, &observedMerge) {
			return e.finalizeMerge(ctx, task, repo, observedMerge.pr)
		}
		// A failure that only carries the engine's own poll-window deadline
		// (#515) parks like ErrChecksPending — but ONLY when this episode has
		// already confirmed a pending snapshot (tracker != nil) and nothing
		// uncertain happened: an expiry after the intent journal committed
		// (task.PendingEffect set) or from the merge write/readback
		// (ErrUnknownOutcome) is unknown-write territory and keeps the
		// existing failure/reconcile path. Parent cancellation and
		// exit-carrying diagnostics never classify as window expiry.
		if task.PendingEffect == "" && !errors.Is(err, merge.ErrUnknownOutcome) &&
			tracker != nil && pollWindowExpired(waitCtx, ctx, err) {
			parkErr := parkMergeWait(e.ciNow())
			if parkErr == nil || errors.Is(parkErr, errCIWaitParked) ||
				errors.Is(parkErr, errCIWaitSuperseded) {
				return nil
			}
			return parkErr
		}
		var staleBase *merge.BaseBranchStaleError
		if errors.As(err, &staleBase) && !errors.Is(err, merge.ErrFetchBase) {
			// Typed drift was confirmed under the merge lock; route it back
			// to the Lead strictly outside the lock. An already-completed
			// merge returns success above and is never undone here.
			return e.classifyStaleBase(ctx, task, repo, ws, staleBase, task.ReviewedBaseSHA)
		}
		if !errors.Is(err, merge.ErrChecksPending) {
			if errors.Is(err, merge.ErrStaleReview) && task.PendingEffect == "" {
				if updateErr := e.update(ctx, task, func(t *store.Task) {
					t.ApprovedSHA, t.ReviewedSHA = "", ""
					// Return the re-review to the coding queue so it takes
					// its turn under the current node capacity and repo order.
					t.State, t.ResumeState = store.Queued, store.Reviewing
				}); updateErr != nil {
					return errors.Join(err, updateErr)
				}
				return nil
			}
			return err
		}
		now := e.ciNow()
		if tracker == nil {
			tracker = e.newCIWaitTracker(ctx, prior, now, pr)
		} else {
			tracker.observe(pr, now)
		}
		// Escalation is evaluated only after the guard's fresh snapshot
		// proved the PR still open, identified, baseline-matched and pending.
		if err := e.checkCIWaitBound(ctx, task, store.Merging, tracker, task.ReviewedSHA, repo.BaseBranch, "",
			task.ReviewedIssueDigest, nil, now); err != nil {
			if errors.Is(err, errCIWaitEscalated) || errors.Is(err, errCIWaitSuperseded) {
				return nil
			}
			return err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			err := parkMergeWait(e.ciNow())
			if err == nil || errors.Is(err, errCIWaitParked) || errors.Is(err, errCIWaitSuperseded) {
				return nil
			}
			return err
		case <-timer.C:
		}
	}
}

// finalizeMerge is the reviewed merge-delivery finalization entry: only a
// merging-phase task that has observed the merged PR identity may enter. The
// exact ordered-parent proof and the source-issue closure gate below must run
// before any durable reviewed merge completion, and the terminal write itself
// goes through the common commitMergedTask transaction. A partial delivery
// skips the closure gate: the human agreed that the merge leaves the source
// Issue open.
func (e *Engine) finalizeMerge(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	started := time.Now()
	if task.State != store.Merging {
		return fmt.Errorf("%w: reviewed merge-delivery finalization requires the merging phase", store.ErrConflict)
	}
	if pr.State != "merged" || task.PRNumber <= 0 || task.Branch == "" || repo.BaseBranch == "" ||
		!matchesTaskPR(task, repo, pr, task.ReviewedSHA) {
		return fmt.Errorf("GitHub did not confirm the reviewed PR was merged")
	}
	// The proof and its failure journaling run inside the hot-exit effect
	// barrier: once admitted, a detach waits for the verification outcome and
	// no journal write can escape it.
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	// Durable marker before the proof read: the merged identity was just
	// observed, so the row switches to inspection-only verification before
	// any evidence is fetched and no later admission can replay the merge.
	if err := e.persistVerifyMerge(ctx, task); err != nil {
		return fmt.Errorf("record merge verification phase: %w", err)
	}
	if err := e.proveMergedCommit(ctx, task, repo, pr); err != nil {
		// The verify_merge marker is already durable, so reconciliation can
		// only resume the proof (or cancel): no re-merge, no Issue I/O.
		return fmt.Errorf("merge proof: %w", err)
	}
	// Hosted merge commit proven (#378): one bounded timing milestone with
	// the exact merge-commit identity the proof just validated.
	logPhaseTiming(task, "hosted_merge_commit_proven", started,
		"merge_commit", pr.MergeCommitOID)
	// Staleness gate before the first Issue GET: the persisted row must still
	// describe the exact operation this engine just proved, or another
	// admission owns the task and this instance must not touch the issue.
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("re-read the merging task before source issue closure: %w", err)
	}
	if !sameMergeOperation(&current, task) {
		return fmt.Errorf("%w: the merging operation changed during delivery verification", store.ErrConflict)
	}
	if current.PartialDelivery == nil {
		state, err := e.sourceIssueState(ctx, task, repo)
		if err != nil {
			inspectErr := fmt.Errorf("inspect source issue before closure: %w", err)
			// The PR is already merged. Record the recovery phase even though
			// inspection failed before any PATCH could be attempted.
			if recordErr := e.recordIssueClosure(ctx, task); recordErr != nil {
				return fmt.Errorf("%w (record source issue closure phase: %w)", inspectErr, recordErr)
			}
			return inspectErr
		}
		if state == "open" {
			if err := e.recordIssueClosure(ctx, task); err != nil {
				return fmt.Errorf("record source issue closure intent: %w", err)
			}
			if err := e.GitHub.CloseIssue(ctx, repo, task.IssueNumber); err != nil {
				return fmt.Errorf("close source issue after PR merge: %w", err)
			}
			state, err = e.sourceIssueState(ctx, task, repo)
			if err != nil {
				return fmt.Errorf("read back source issue after closure: %w", err)
			}
			if state != "closed" {
				return fmt.Errorf("read back source issue after closure: GitHub did not confirm it closed")
			}
		}
	}
	// A partial delivery leaves the source Issue open by the human's decision:
	// no Issue read, no closure journal, no write.
	if err := e.commitMergedTask(ctx, task, pr); err != nil {
		return fmt.Errorf("record merge and source issue closure: %w", err)
	}
	e.cleanupMergedBranch(ctx, task, repo, pr)
	return nil
}

// finalizeRecoveredMergedTask runs delivery cleanup after the terminal CAS.
// Lead lifecycle callers use finalizeMergedTask for local settlement.
func (e *Engine) finalizeRecoveredMergedTask(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
		return recoveryConflict(err)
	}
	e.dropStaleLeadCheckpoint(task.ID)
	e.cleanupMergedBranch(ctx, task, repo, pr)
	return nil
}

// cleanupMergedBranch uses the repo-scoped PR readers' same-repository
// evidence. Only the caller that committed Merged runs this one-shot cleanup.
func (e *Engine) cleanupMergedBranch(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) {
	if task.State != store.Merged || pr.State != "merged" || !pr.SameRepositoryHead || pr.HeadSHA == "" ||
		repo.Repo == "" || !strings.EqualFold(task.Repo, repo.Repo) ||
		repo.BaseBranch == "" || task.Branch == repo.BaseBranch || !strings.HasPrefix(task.Branch, "clickvibe/") ||
		!matchesTaskPRBranches(task, repo, pr) {
		return
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return
	}
	defer leave()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.GitHub.DeleteBranch(ctx, repo, task.Branch); err != nil {
		slog.Warn("runner: post-merge branch cleanup failed",
			"task", task.ID, "pr", pr.Number, "error", github.SummarizeDiagnostic(err.Error()))
	}
}

// proveMergedCommit is the one merge-proof gate in front of all finalization
// side effects. It requires the PR's reported MergeCommitOID to be a full
// 40-hex Git OID (validated before any transport call), to resolve via the
// phase-local repo-scoped exact commit GET to the very same commit, and that
// commit to carry the frozen reviewed base and head as its first and second
// parent in order. Squash (one parent) and octopus (more than two) shapes are
// explicitly unsupported. Error text never echoes remote SHA strings; the
// identity and ordered-parent policy lives here, wire integrity in the
// transport. An empty frozen base or head fails closed.
func (e *Engine) proveMergedCommit(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	if !merge.ValidCommitOID(pr.MergeCommitOID) {
		return fmt.Errorf("GitHub did not report a valid merged commit for PR #%d", task.PRNumber)
	}
	if task.ReviewedSHA == "" || task.ReviewedBaseSHA == "" {
		return fmt.Errorf("delivery proof requires the frozen reviewed base and head")
	}
	commit, err := e.GitHub.GetCommit(ctx, repo, pr.MergeCommitOID)
	if err != nil {
		return fmt.Errorf("read the reported merged commit: %w", err)
	}
	if commit.SHA != pr.MergeCommitOID {
		return fmt.Errorf("the fetched commit does not match the PR's reported merged commit")
	}
	if len(commit.Parents) != 2 {
		return fmt.Errorf("unsupported post-merge shape: the merged commit has %d parents, want exactly [reviewed base, reviewed head]", len(commit.Parents))
	}
	if commit.Parents[0] != task.ReviewedBaseSHA || commit.Parents[1] != task.ReviewedSHA {
		return fmt.Errorf("the merged commit parents do not match the frozen reviewed base and head in order")
	}
	return nil
}

// persistVerifyMerge durably switches the row to the known-merged
// verify_merge:<sha> intent after finalizeMerge validated the merged PR
// identity (inside beginEffect, before the proof GET). The sameMergeOperation
// compare-and-set accepts an empty or matching merge:<sha> intent — dropping
// any stale resolve_unmerged authorization with it — and preserves
// close_issue:<sha> or an existing marker untouched; anything else fails
// closed.
func (e *Engine) persistVerifyMerge(ctx context.Context, task *store.Task) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, store.Merging, func(current *store.Task) error {
		if !sameMergeOperation(current, task) {
			return store.ErrConflict
		}
		switch current.PendingEffect {
		case "", "merge:" + task.ReviewedSHA:
			current.PendingEffect, current.ReconcileAction = "verify_merge:"+task.ReviewedSHA, ""
		case "verify_merge:" + task.ReviewedSHA:
			current.ReconcileAction = ""
		case "close_issue:" + task.ReviewedSHA:
		default:
			return store.ErrConflict
		}
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

// sameMergeOperation pins the exact reviewed delivery this engine instance
// is finalizing: lifecycle state, journaled intent, reconciliation mode,
// frozen candidate and base, PR, branch, repo and issue identity. The frozen
// ReviewedBaseSHA is part of the transaction identity so a task re-based
// after a drift can never be finalized against another baseline's evidence.
// The state comparison uses the caller's expected phase: the reviewed
// merge-delivery finalization pins merging, while a Running-phase delivery
// settle pins running with its own journaled intent.
func sameMergeOperation(current, expected *store.Task) bool {
	return current.State == expected.State && current.PendingEffect == expected.PendingEffect &&
		current.ReconcileAction == expected.ReconcileAction && current.ReviewedSHA == expected.ReviewedSHA &&
		current.ReviewedBaseSHA == expected.ReviewedBaseSHA &&
		current.PRNumber == expected.PRNumber && current.Branch == expected.Branch &&
		current.Repo == expected.Repo && current.IssueNumber == expected.IssueNumber &&
		current.EffectiveBaseBranch == expected.EffectiveBaseBranch
}

func (e *Engine) recordIssueClosure(ctx context.Context, task *store.Task) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, store.Merging, func(current *store.Task) error {
		if !sameMergeOperation(current, task) {
			return store.ErrConflict
		}
		current.PendingEffect, current.ReconcileAction = "close_issue:"+task.ReviewedSHA, ""
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

func (e *Engine) sourceIssueState(ctx context.Context, task *store.Task, repo config.Repo) (string, error) {
	if task.IssueNumber <= 0 || repo.Repo == "" || !strings.EqualFold(task.Repo, repo.Repo) {
		return "", fmt.Errorf("invalid source issue identity")
	}
	issue, err := e.GitHub.GetIssue(ctx, repo, strconv.Itoa(task.IssueNumber))
	if err != nil {
		return "", err
	}
	if issue.Number != task.IssueNumber || !strings.EqualFold(issue.Repo, task.Repo) || issue.IsPullRequest {
		return "", fmt.Errorf("GitHub returned a different source issue or a pull request")
	}
	if issue.State != "open" && issue.State != "closed" {
		return "", fmt.Errorf("GitHub returned an unknown issue state")
	}
	return issue.State, nil
}

// closeLeadActorTerminal closes a task's Lead actor and drops its mailbox
// inside the caller's terminal transition transaction. A missing actor is
// not an error; an already-closed actor is left untouched.
func closeLeadActorTerminal(tx *store.Tx, taskID string) error {
	lead, err := tx.Actor(taskID, store.LeadActorID(taskID))
	switch {
	case err == nil && lead.State != store.ActorClosed:
		lead.State = store.ActorClosed
		if err := tx.SaveActor(&lead); err != nil {
			return err
		}
		return tx.DropActorMessages(taskID, lead.ID)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return err
	}
	return nil
}

// finalizeMergedTask is the Running-phase terminal entry for a PR whose
// merge GitHub has already proven: the Lead preflight and closure verdicts
// and the delivery recovery settles converge here after verifying the merged
// PR identity (number, task branch, configured base) for their own path. It
// delegates to the common commitMergedTask transaction and never performs
// Issue I/O, so a Lead already-merged verdict can never authorize or
// substitute an Issue close; a merging-phase task may only reach the terminal
// write through finalizeMerge's reviewed proof and closure gates.
func (e *Engine) finalizeMergedTask(ctx context.Context, task *store.Task, pr merge.PullRequest) error {
	// Running-only entry: every Lead already-merged verdict and delivery
	// settle converges a running-phase row. A merging-phase task may only
	// reach this terminal write through finalizeMerge's reviewed proof and
	// closure gates, never through this entry.
	if task.State != store.Running {
		return fmt.Errorf("%w: the merged-PR terminal convergence is a Running-phase entry", store.ErrConflict)
	}
	return e.commitMergedTask(ctx, task, pr)
}

// commitMergedTask is the common durable terminal transaction shared by the
// Running-phase Lead entry and the reviewed merge-delivery finalization.
// The terminal state and validated merge milestone commit together. An
// isolated audit failure leaves the state transition intact and is logged
// after commit. The publisher wakes after the outbox write commits.
func (e *Engine) commitMergedTask(ctx context.Context, task *store.Task, pr merge.PullRequest) error {
	return e.settleMergedTask(ctx, task, pr, nil)
}

func (e *Engine) settleMergedTask(ctx context.Context, task *store.Task, pr merge.PullRequest, external *config.Repo) error {
	var merged store.Task
	var auditErr error
	commit := func(tx *store.Tx, current *store.Task) error {
		if external != nil {
			if err := settleExternalMergeEvidence(tx, current, *external, pr); err != nil {
				return err
			}
		}
		if err := closeLeadActorTerminal(tx, task.ID); err != nil {
			return err
		}
		current.State = store.Merged
		current.PRNumber, current.PRURL = pr.Number, pr.URL
		current.PendingEffect, current.ReconcileAction, current.ReconcileReason = "", "", ""
		// A confirmed merge is the definitive end of consecutive drift; later
		// branch advances never resurrect a merged task.
		current.BaseDriftRounds = 0
		if err := tx.SaveTask(current); err != nil {
			return err
		}
		merged = *current
		auditErr = audit.EnqueueMergeTx(tx, merged, pr.Number, pr.HeadSHA)
		return nil
	}
	var err error
	if external != nil {
		err = e.Store.ChangeExternalMerge(ctx, *task, commit)
	} else {
		err = e.Store.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if !sameMergeOperation(&current, task) || current.Revision != task.Revision {
				return store.ErrConflict
			}
			return commit(tx, &current)
		})
	}
	if err != nil {
		return err
	}
	*task = merged
	e.settleAuditTx("merge", merged.ID, auditErr)
	return nil
}

// readyToMergePrompt is the manual approval prompt shared by the verdict
// transaction and the readyForApproval entry.
func readyToMergePrompt(task *store.Task) string {
	if task.PartialDelivery != nil {
		return "审查已通过。这是部分交付：合并后不关闭 Issue #" + strconv.Itoa(task.IssueNumber) +
			"，剩余验收事项见 PR 描述。请确认是否合并 " + task.PRURL + "。"
	}
	return "审查已通过，请确认是否合并 " + task.PRURL + "。"
}

func (e *Engine) readyForApproval(ctx context.Context, task *store.Task, update func(*store.Task), policy *mergeApproval) error {
	prompt := readyToMergePrompt(task)
	if policy != nil {
		prefix := hitl.ProtectedPathsApprovalPrefix
		if policy.branch != "" {
			prefix = ""
		}
		prompt = prefix + policy.reason + "\n" + prompt
	}
	return e.commitTaskTx(ctx, task, store.ReadyToMerge, hitl.KindReadyToMerge, prompt, nil, update, nil, policy, holdReviewForLead)
}

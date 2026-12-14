package audit

// Durable redelivery of audit milestones (issue #454). The dispatcher claims
// a milestone's identity through the once-only journal and opens one durable
// attempt row per write stage in the same transaction, so the payload and
// progress state survive any restart. Every write stage performs at most one
// POST per attempt; a replay after an uncertain or crashed attempt happens
// only after the conclusive marker read-back proves the write conclusively
// absent, behind the same preparation gates the original write passed.
//
// Outcomes are additive and crash-window safe:
//
//   - transport success settles the stage (confirmed published — nothing to
//     reconcile); a settled row is deleted and the journal keeps the
//     identity tombstone forever;
//   - an ambiguous successful-looking acknowledgement (a response without a
//     positive identity) is never trusted: it defers the stage to a marker
//     read-back exactly like a failure;
//   - a typed waitable or needs_human failure — or any unclassified,
//     uncertain one — defers the stage on the configured schedule and keeps
//     the marker, while other milestones keep draining;
//   - a read-back that confirms the write published settles the stage
//     without any POST;
//   - a read-back that proves conclusive absence behind the live gates
//     allows exactly one write;
//   - definitive conflicting or malformed evidence and deterministic 4xx
//     rejections refuse the stage: no replay, the sanitized diagnostics and
//     the journal entry are preserved.
//
// Reads run only during reconciliation: fresh dispatch performs no GitHub
// read, and every replay is a reconciliation of a due attempt row.

import (
	"context"
	"errors"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// auditReviewReader is the conclusive pure-read surface the review stage's
// reconciliation uses; the production transport implements it through the
// bounded audit lookups.
type auditReviewReader interface {
	FindAuditReviewForReconciliation(ctx context.Context, repo config.Repo, pr int, commit, marker string) (github.AuditReviewLookup, error)
}

var _ auditReviewReader = (*github.Client)(nil)

// auditCommentReader is the conclusive pure-read surface every comment
// stage's reconciliation uses.
type auditCommentReader interface {
	FindAuditCommentForReconciliation(ctx context.Context, repo config.Repo, issue int, marker string) (github.AuditCommentLookup, error)
}

var _ auditCommentReader = (*github.Client)(nil)

// auditStage is one durable write stage of a claimed milestone: at most one
// POST per invocation, plus the conclusive read-back that gates any replay.
type auditStage struct {
	stage string
	// phase names the stage's write in diagnostics; readPhase names its
	// read-back. Both are fixed bounded vocabulary.
	phase     string
	readPhase string
	// write performs exactly one POST attempt and returns nil only for a
	// conclusive success.
	write func(ctx context.Context) error
	// read settles the conclusive question: found with a nil error proves
	// the stage's write published; absence with a nil error proves it
	// conclusively absent over a complete read; any error is inconclusive.
	read func(ctx context.Context) (bool, error)
	// warns marks a stage whose write already emitted its own diagnostic
	// (the rich PR review shapes); the outcome machinery then persists the
	// cause without repeating the log line.
	warns bool
}

// deliveryTarget is the local routing a milestone's read-back and write
// resolve to: the resolved repository and the target issue. The replay path
// re-reads it after a conclusive absent lookup and refuses any drift, so a
// replay can never substitute a different target or identity than the one
// the read-back proved absent.
type deliveryTarget struct {
	repo  config.Repo
	issue int
}

// reconcileBatch bounds one reconciliation pass; the loop drains more on the
// next tick like the dispatcher's per-claim batches.
const reconcileBatch = 8

// outcomeKind is the additive outcome vocabulary of one write attempt.
type outcomeKind int

const (
	outcomeSuccess outcomeKind = iota
	outcomeDeferred
	outcomeRefused
)

// classifyOutcome reads one write or read outcome through the typed failure
// classes. Only definitive deterministic evidence — or a proven typed PR
// review submission refusal — refuses a stage; a waitable or unclassified
// uncertain failure defers, so an unknown outcome can never bypass the
// marker read-back. A proven typed refusal that carries a needs_human CLI
// class (an explicit 403 permission denial) is terminal, never parked for an
// automatic repost; a waitable typed refusal (429) still defers on the
// configured schedule. An uncertain acknowledgement defers even when its
// chain carries a deterministic CLI cause: the outcome is unknown, never a
// proven POST rejection, so the marker read-back stays the only referee.
func classifyOutcome(err error) outcomeKind {
	if err == nil {
		return outcomeSuccess
	}
	var uncertain *github.PRReviewUncertainError
	if errors.As(err, &uncertain) {
		return outcomeDeferred
	}
	class, hasClass := gitexec.FailureClassOf(err)
	if _, _, rejection := reviewRejectionOf(err); rejection {
		if hasClass && class == gitexec.FailureWaitable {
			return outcomeDeferred
		}
		return outcomeRefused
	}
	if hasClass && class == gitexec.FailureDeterministic {
		return outcomeRefused
	}
	return outcomeDeferred
}

// runStages performs each prepared stage of a claimed milestone once, in
// delivery order, recording every outcome durably. A deferred stage stops
// the sequence: the companion stage reports the earlier stage's outcome and
// must not post ahead of it. A deterministic refusal keeps the sequence so
// the companion still reports the unconfirmed state, exactly like the
// single-shot dispatch it replaces.
func (p *Publisher) runStages(ctx context.Context, claimed store.AuditEvent, stages []auditStage) {
	rows, err := p.store.AuditAttemptsFor(ctx, claimed.TaskID, claimed.Key)
	if err != nil {
		p.warn("read audit attempts", claimed.ID, err)
		return
	}
	for _, st := range stages {
		if ctx.Err() != nil {
			return
		}
		row, ok := findAttempt(rows, st.stage)
		if !ok {
			p.warn("open audit attempt", claimed.ID, FreshCause{Detail: "claimed milestone lacks its durable attempt row"})
			return
		}
		err := st.write(ctx)
		switch classifyOutcome(err) {
		case outcomeSuccess:
			p.settleAttempt(ctx, row, claimed.ID)
		case outcomeRefused:
			p.refuseAttempt(ctx, row, auditPhase{label: refusalPhase(st, err), warned: st.warns}, err, claimed.ID)
		default:
			p.deferAttempt(ctx, row, auditPhase{label: st.phase, warned: st.warns}, err, claimed.ID)
			return
		}
	}
}

func findAttempt(rows []store.AuditAttempt, stage string) (store.AuditAttempt, bool) {
	for _, row := range rows {
		if row.Stage == stage {
			return row, true
		}
	}
	return store.AuditAttempt{}, false
}

func stageNames(stages []auditStage) []string {
	names := make([]string, 0, len(stages))
	for _, st := range stages {
		names = append(names, st.stage)
	}
	return names
}

func findStage(stages []auditStage, stage string) (auditStage, bool) {
	for _, st := range stages {
		if st.stage == stage {
			return st, true
		}
	}
	return auditStage{}, false
}

// ReconcileDue settles or redelivers every due audit attempt: pending rows
// (a claim whose outcome never became known, including any shutdown between
// claim and remote call) and deferred rows whose scheduled retry instant has
// passed. It reports whether any attempt changed state, so the caller can
// drain again immediately. Disabled without the production opt-in: the
// durable read-back never runs for a publisher wired without the backoff
// callback.
func (p *Publisher) ReconcileDue(ctx context.Context) bool {
	if p == nil || p.ExternalBackoff == nil || p.store == nil || p.github == nil {
		return false
	}
	due, err := p.store.DueAuditAttempts(ctx, p.now(), reconcileBatch)
	if err != nil {
		p.warn("read due audit attempts", 0, err)
		return false
	}
	worked := false
	for _, row := range due {
		if ctx.Err() != nil {
			return worked
		}
		if p.reconcileAttempt(ctx, row) {
			worked = true
		}
	}
	return worked
}

// replayGate is the outcome of the live gate re-validation between a
// conclusive absent read-back and the single replay write.
type replayGate int

const (
	gateProceed replayGate = iota
	gateRefuse
	gateWait
)

// reconcileAttempt drives one due attempt row through its conclusive
// read-back and, when proven absent behind the live gates, exactly one
// write. It re-runs the same preparation gates as the original dispatch
// before the read-back and again after a conclusive absence — the lookup
// takes time and routing or authorization may move — so a milestone whose
// authorization or routing expired never replays, and the write can never
// substitute a different target or identity than the one proved absent.
func (p *Publisher) reconcileAttempt(ctx context.Context, row store.AuditAttempt) bool {
	// A companion comment stage waits until its review stage reached a
	// terminal state: a settled review row is deleted, a refused review row
	// is terminal, and anything unfinished keeps the comment parked.
	if row.Stage == store.AuditStageComment {
		pending, err := p.store.AuditStagePending(ctx, row.TaskID, row.Key, store.AuditStageReview)
		if err != nil {
			p.warn("read audit review stage", 0, err)
			return false
		}
		if pending {
			return false
		}
	}
	// The stored reconcile claim predicate gates the replay ahead of any
	// read: a closed or replaced attention retires the milestone without a
	// lookup, exactly like the dispatcher's claim would have.
	if row.Kind == store.AuditReconcile {
		authorized, err := p.store.AuditReconcileAuthorized(ctx, row.TaskID, row.Round)
		if err != nil {
			p.warn("read reconcile attention", 0, err)
			return false
		}
		if !authorized {
			p.refuseAttempt(ctx, row, auditPhase{label: "audit redelivery"}, FreshCause{Detail: "the open reconcile attention no longer matches this milestone"}, 0)
			return true
		}
	}
	event := row.Event()
	stages, proved, ready := p.prepare(ctx, event, true)
	if !ready {
		// A local read failed; the row stays due and the next tick re-runs
		// the same gates, like the dispatcher keeps a queue head.
		return false
	}
	if len(stages) == 0 {
		// The milestone can never be prepared again (task removed, routing
		// identity invalid): refuse without any read or write.
		p.refuseAttempt(ctx, row, auditPhase{label: "audit redelivery"}, FreshCause{Detail: "invalid audit task or routing identity"}, 0)
		return true
	}
	st, ok := findStage(stages, row.Stage)
	if !ok {
		// The prepared plan no longer carries the persisted stage — its
		// write surface vanished with the transport or the evidence. The
		// identity's journal entry keeps gating re-enqueue, so the stage is
		// refused instead of replayed blind.
		p.refuseAttempt(ctx, row, auditPhase{label: "audit redelivery"}, FreshCause{Detail: "prepared delivery no longer carries the persisted stage"}, 0)
		return true
	}
	found, readErr := st.read(ctx)
	if readErr != nil {
		if classifyOutcome(readErr) == outcomeRefused {
			p.refuseAttempt(ctx, row, auditPhase{label: st.readPhase}, readErr, 0)
		} else {
			p.deferAttempt(ctx, row, auditPhase{label: st.readPhase}, readErr, 0)
		}
		return true
	}
	if found {
		// Confirmed published: settle without any POST.
		p.settleAttempt(ctx, row, 0)
		return true
	}
	// Revalidate the live gates behind the conclusive absence, before the
	// single write: the replay may only proceed when the fresh gates still
	// resolve to the exact target the read-back proved absent.
	switch p.revalidateReplay(ctx, event, proved) {
	case gateRefuse:
		p.refuseAttempt(ctx, row, auditPhase{label: "audit redelivery"}, FreshCause{Detail: "the replay gates moved while the read-back ran"}, 0)
		return true
	case gateWait:
		return false
	}
	writeErr := st.write(ctx)
	switch classifyOutcome(writeErr) {
	case outcomeSuccess:
		p.settleAttempt(ctx, row, 0)
	case outcomeRefused:
		p.refuseAttempt(ctx, row, auditPhase{label: refusalPhase(st, writeErr), warned: st.warns}, writeErr, 0)
	default:
		p.deferAttempt(ctx, row, auditPhase{label: st.phase, warned: st.warns}, writeErr, 0)
	}
	return true
}

// revalidateReplay re-runs the live gates between a conclusive absent
// read-back and the single replay write: the task identity and routing must
// still resolve to the exact target the read-back proved absent, and a
// reconcile milestone must still stand behind its exact open attention.
// Any drift refuses the replay; only a failed local read keeps it pending.
func (p *Publisher) revalidateReplay(ctx context.Context, event store.AuditEvent, proved deliveryTarget) replayGate {
	task, err := p.store.Task(ctx, event.TaskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return gateRefuse
		}
		p.warn("read task", 0, err)
		return gateWait
	}
	if err := validateTarget(task); err != nil {
		return gateRefuse
	}
	repo := config.Repo{Repo: task.Repo}
	if p.resolve != nil {
		repo, err = p.resolve(ctx, task.Repo)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return gateRefuse
			}
			p.warn("resolve repository", 0, err)
			return gateWait
		}
	}
	if !validRepo(repo.Repo) || !strings.EqualFold(repo.Repo, task.Repo) {
		return gateRefuse
	}
	// No substitution: the replay may only hit the exact resolved target the
	// read-back proved absent — the same repository identity and the same
	// credential scope (gh config dir). Other routing members gate admission
	// elsewhere and cannot redirect a milestone write.
	if !strings.EqualFold(repo.Repo, proved.repo.Repo) || repo.GHConfigDir != proved.repo.GHConfigDir ||
		task.IssueNumber != proved.issue {
		return gateRefuse
	}
	if event.Kind == store.AuditReconcile {
		authorized, err := p.store.AuditReconcileAuthorized(ctx, task.ID, event.Round)
		if err != nil {
			p.warn("read reconcile attention", 0, err)
			return gateWait
		}
		if !authorized {
			return gateRefuse
		}
	}
	return gateProceed
}

// settleAttempt deletes a settled row; the journal keeps the identity
// tombstone. The bookkeeping detaches from the dispatch context: an outcome
// that became known must survive the POST context dying under it.
func (p *Publisher) settleAttempt(ctx context.Context, row store.AuditAttempt, eventID int64) {
	if err := p.store.SettleAuditAttempt(context.WithoutCancel(ctx), row.TaskID, row.Key, row.Stage); err != nil {
		p.warn("settle audit attempt", eventID, err)
	}
}

// auditPhase names one outcome's delivery phase in diagnostics and whether
// the stage already logged its own cause.
type auditPhase struct {
	label  string
	warned bool
}

// deferAttempt books one known failure: the marker is kept, the consumed
// attempt is counted, and the retry is scheduled on the configured schedule
// behind the sanitized cause and phase.
func (p *Publisher) deferAttempt(ctx context.Context, row store.AuditAttempt, phase auditPhase, cause error, eventID int64) {
	if !phase.warned {
		p.warn(phase.label, eventID, cause)
	}
	next := p.now().Add(p.ExternalBackoff(row.Attempts + 1))
	book := context.WithoutCancel(ctx)
	if err := p.store.DeferAuditAttempt(book, row, Privacy{}.Diagnostic(cause).String(), phase.label, next, p.now()); err != nil {
		p.warn("defer audit attempt", eventID, err)
	}
}

// refuseAttempt records one deterministic terminal outcome beside the
// journal: no replay, sanitized diagnostics preserved.
func (p *Publisher) refuseAttempt(ctx context.Context, row store.AuditAttempt, phase auditPhase, cause error, eventID int64) {
	if !phase.warned {
		p.warn(phase.label, eventID, cause)
	}
	if err := p.store.RefuseAuditAttempt(context.WithoutCancel(ctx), row, Privacy{}.Diagnostic(cause).String(), phase.label, p.now()); err != nil {
		p.warn("refuse audit attempt", eventID, err)
	}
}

// readBackComment is the conclusive pure read for a comment stage. Only
// reconciliation calls it; the marker is the canonical rendering the client
// validator pins parity with.
func (p *Publisher) readBackComment(ctx context.Context, repo config.Repo, issue int, marker string) (bool, error) {
	transport, ok := p.github.(auditCommentReader)
	if !ok {
		return false, FreshCause{Detail: "audit comment read-back transport is unavailable"}
	}
	lookup, err := transport.FindAuditCommentForReconciliation(ctx, repo, issue, marker)
	if err != nil {
		return false, err
	}
	return lookup.Found, nil
}

// readBackReview is the conclusive pure read for a review stage. Only
// reconciliation calls it; the lookup carries the confirmed review identity
// the companion stage reports.
func (p *Publisher) readBackReview(ctx context.Context, repo config.Repo, pr int, commit, marker string) (github.AuditReviewLookup, error) {
	transport, ok := p.github.(auditReviewReader)
	if !ok {
		return github.AuditReviewLookup{}, FreshCause{Detail: "audit review read-back transport is unavailable"}
	}
	return transport.FindAuditReviewForReconciliation(ctx, repo, pr, commit, marker)
}

// postStageComment performs exactly one comment POST for a stage and refuses
// an empty success acknowledgement: an ack without a positive identity is
// ambiguous — it defers the stage to the marker read-back instead of
// settling it.
func (p *Publisher) postStageComment(ctx context.Context, repo config.Repo, issue int, body, phase string) error {
	postCtx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()
	comment, err := p.github.PostComment(postCtx, repo, issue, body)
	if err != nil {
		return err
	}
	if comment.ID <= 0 {
		return FreshCause{Detail: "comment response is missing a positive ID"}
	}
	return nil
}

// submitPRReview performs exactly one native PR review POST attempt and
// returns the transport's result for the companion stage. The established
// deterministic 422 fallback and reconciliation stay inside the transport,
// unchanged. Every failure shape is logged here exactly once, so callers
// persist the outcome without repeating the line.
func (p *Publisher) submitPRReview(ctx context.Context, id int64, repo config.Repo, pr int, request codehost.ChangeReviewRequest) (codehost.ChangeReviewResult, error) {
	const phase = "publish PR review"
	transport, ok := p.github.(prReviewPublisher)
	if !ok {
		err := FreshCause{Detail: "PR review transport is unavailable"}
		p.warn(phase, id, err)
		return codehost.ChangeReviewResult{}, err
	}
	reviewCtx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	result, err := transport.PublishPRReview(reviewCtx, repo, pr, request)
	if err != nil {
		p.warnPRReview(phase, id, err)
		return codehost.ChangeReviewResult{}, err
	}
	if result.ID <= 0 {
		// An ambiguous successful-looking acknowledgement: logged here,
		// never trusted.
		err := FreshCause{Detail: "PR review response is missing a positive ID"}
		p.warn(phase, id, err)
		return codehost.ChangeReviewResult{}, err
	}
	if result.Note != nil {
		p.warn("publish PR review with fallback or reconciliation", id, result.Note)
	}
	return result, nil
}

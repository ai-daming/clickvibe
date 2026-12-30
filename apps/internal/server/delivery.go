package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// humanFeedbackDigest binds the human feedback a claim saw into its job.
// It is the protocol's shared claim-time digest: the role filtering, the
// unknown-role warning and the structural row hashing live in one place
// so the Server, the Team and a recorded approval's basis all compute the
// same fact.
func humanFeedbackDigest(issue string, cs []p.Comment) string {
	return p.HumanFeedbackDigest(issue, cs)
}

// The target may advance between claim and review. Verify ancestry against
// the reviewed commit and compare it to the actual branch before publishing.
// Running project commands must not block heartbeats or other projects.
func (s *Server) Finish(ctx context.Context, key string, r p.Result) error {
	return s.finish(ctx, key, r, nil)
}

func (s *Server) finish(ctx context.Context, key string, r p.Result, incoming *candidateTransfer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	finishedAt := s.now()
	// Read the live lease without renewing yet: a replayed result on a
	// lease whose round already settled must be refused before any lease
	// or candidate write.
	l, err := s.currentLease(key, false)
	if err != nil {
		return err
	}
	j := l.Job
	// Every nested base refresh of this delivery carries the claim, so a
	// refresh that waited for the repository boundary re-checks it first.
	ctx = withClaimKey(ctx, key)
	// The whole delivery is one issue's business: it holds the issue's
	// keyed write lock under the project compatibility gate, so a slow
	// write never blocks other projects' claims, heartbeats or deliveries,
	// nor the same project's other issues' deliveries. The project merge
	// guard is not held across the delivery: the lane-touching transitions
	// (a candidate parking with its sequence, the FIFO judgment, the one
	// merge write and its read-back) take it themselves, and the slow
	// publish, review record, close and notification stay outside it.
	unlock, err := s.lockIssue(ctx, j.Project.Name, j.Issue.ID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.currentLease(key, false)
	if err != nil {
		return err
	}
	l = cur
	// The lease retains the claimed policy. Only the currently configured
	// checkout may receive objects or refs.
	pr, ok := s.projects[j.Project.Name]
	if !ok {
		return fmt.Errorf("submission: project %s is no longer configured", j.Project.Name)
	}
	if incoming != nil && pr.Path != j.Project.Path {
		return ErrStale
	}
	// The settled-round gate (#1024 F2): under the issue lock and before
	// any candidate stage or external write, an ordinary task lease whose
	// decision already settled this round cannot replay its finish. The
	// decision is the settlement authority; the leftover lease file from an
	// interrupted removal is not. Queue verification keeps its own lane
	// path and only renews through queueFinish as before.
	if j.Queue == nil {
		d, derr := readDecision(ctx, pr, j.Issue.ID)
		if derr != nil {
			return derr
		}
		if taskLeaseSettled(d, l) {
			return ErrStale
		}
	}
	// Extend the confirmed live lease only after the settled-round gate.
	if _, err = s.current(key, true); err != nil {
		return err
	}
	candidate := pr
	if incoming != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidate, err = incoming.stage(ctx, pr, j, r.Head)
		if err != nil {
			return err
		}
	}
	if j.Queue != nil {
		return s.queueFinish(ctx, key, r, incoming, candidate)
	}
	if r.Status == "ready" {
		if e := validate(j, r); e != nil {
			return e
		}
		if incoming != nil {
			if !p.GitOID(r.Review.Base) {
				return errors.New("submission: invalid review baseline")
			}
			if kind, e := git(ctx, pr.Path, nil, "cat-file", "-t", r.Review.Base); e != nil || kind != "commit" {
				return errors.New("submission: review baseline is absent from the project")
			}
			if _, e := commitParents(ctx, candidate, r.Head); e != nil {
				return errors.New("submission: candidate is not a commit")
			}
			if j.Head != "" {
				if _, e := git(ctx, candidate.Path, nil, "merge-base", "--is-ancestor", j.Head, r.Head); e != nil {
					return errors.New("submission: candidate does not preserve the claimed head")
				}
			}
		}
		if e := verify(ctx, candidate, r.Head, r.Review.Base); e != nil {
			return e
		}
		// The review baseline is supplied by the runner. Use the server's
		// claimed target to bound the history checked for internal commits.
		if e := verifyNoProgressHistory(ctx, candidate.Path, j.Base, r.Head); e != nil {
			return e
		}
		if len(j.Project.Checks) > 0 && strings.TrimSpace(r.Evidence) == "" {
			return errors.New("submission: missing required verification evidence")
		}
	}
	acceptCandidate := func() error {
		var err error
		if incoming == nil {
			err = currentHead(ctx, pr, j.Branch, r.Head)
		} else {
			previous := j.Head
			if l.BranchMissing {
				previous = ""
			}
			err = s.acceptTaskRef(ctx, key, pr, j.Branch, r.Head, previous, incoming)
		}
		if err != nil {
			return err
		}
		// The formal head now contains the accepted candidate. Development
		// progress it already contains is no longer pending work: retire it
		// by its confirmed version here, before rework, queue or partial
		// delivery can carry the old candidate into a later claim.
		s.retireDeliveredProgress(ctx, pr, j.Issue.ID, r.Head, false)
		return nil
	}
	i := j.Issue
	h := s.hosts[pr.Name]
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil {
		return err
	}
	if d.Hold != "" {
		return ErrStale
	}
	// A newly reported execution result supersedes any earlier stored fact;
	// the non-ready branch below stores its own verified outcome.
	d.clearResult()
	if r.Status == "wait" {
		// A proved task-scope environment gap (#1024) settles on its own
		// path: it never counts as a failure of the work and never enters
		// the model-failure backoff below.
		if m := s.provedTaskEnvGap(ctx, pr, key, j, r); m != nil {
			return s.taskEnvGapSettle(ctx, pr, key, i, &d, j, m, false, true)
		}
		// The typed unconfirmed handoff (#1024): every typed fact binds but
		// the head proves nothing about the round's state. The settlement
		// pauses the issue for a human through the existing pause entry —
		// no machine, schedule, restart or candidate change re-dispatches
		// it — and names the recovery path; it never counts a model
		// failure and never claims lossless recovery.
		if m, envExempt := s.unconfirmedTaskHandoff(ctx, pr, key, j, r); m != nil {
			return s.taskEnvGapSettle(ctx, pr, key, i, &d, j, m, true, envExempt)
		}
		// A stable resumed run ends the previous failure streak. A lease
		// written before ClaimedAt existed cannot prove a stable run.
		if !l.ClaimedAt.IsZero() && finishedAt.Sub(l.ClaimedAt) >= stableRunResetWindow {
			d.Wait = nil
			d.EnvGap = nil
		}
		// Both Runner failure stages use the same re-claim schedule.
		failure, ferr := resultWaitFailure(r)
		if ferr != nil {
			return ferr
		}
		if e := s.armWaitUntil(ctx, pr, i, &d, "model", failure, proofUnknown, r.RetryAt, false, false); e != nil {
			return e
		}
		// The handoff describes current admission. Labels and native
		// blockers can change while Runner owns the issue.
		if autoWaiting(&d) {
			fresh, gerr := h.Get(ctx, i.ID)
			if gerr == nil && admits(pr, fresh) {
				fresh.OpenBlockers, gerr = s.openBlockers(ctx, pr, fresh)
			}
			if gerr != nil || !admits(pr, fresh) || len(fresh.OpenBlockers) != 0 {
				if e := s.annotateWaitEligibility(ctx, pr, i, &d, fresh, gerr); e != nil {
					return e
				}
			}
		}
		return s.release(ctx, key, i, &d)
	}
	// A recovery run that cannot produce the mandatory evidence its
	// Recovery block names yet returns failed with an explicit retry hint:
	// the approval stays valid and untouched, the ordinary backoff carries
	// the named gaps, and the due claim re-offers the recovery with the
	// missing list recomputed from the archive — a paused budget still
	// surfaces as the existing human pause. Other failures of a recovery
	// claim keep the ordinary failed handling (#820).
	if r.Status == "failed" && j.Recovery != nil && !r.RetryAt.IsZero() {
		if !l.ClaimedAt.IsZero() && finishedAt.Sub(l.ClaimedAt) >= stableRunResetWindow {
			d.Wait = nil
		}
		failure, ferr := resultWaitFailure(r)
		if ferr != nil {
			return ferr
		}
		if e := s.armWaitUntil(ctx, pr, i, &d, "model", failure, proofUnknown, r.RetryAt, false, false); e != nil {
			return e
		}
		return s.release(ctx, key, i, &d)
	}
	// Retain a verified candidate across a transient platform read, so the
	// next claim can resume it after the Server's existing delivery backoff.
	waitResult := func(cause error) error {
		if incoming != nil {
			if err := acceptCandidate(); err != nil {
				return err
			}
		}
		if err := s.armWaitResult(ctx, pr, i, &d, Safe(cause), r); err != nil {
			return err
		}
		return s.release(ctx, key, i, &d)
	}
	// Only the exact interrupted delivery may use a claim-time round.
	// Re-read the archive and the current history before accepting it.
	resumed := r.Status == "ready" && r.Review.Round > 0 && r.Review.Round <= len(j.Rounds)
	if r.Status == "ready" {
		if e := s.deliveredRound(ctx, &d, j, r); e != nil {
			return e
		}
		// A ready result opens a fresh chain only when it delivers a
		// genuinely different candidate than the one the chain was armed
		// against: a resumed run re-recording the same candidate — under a
		// new reviewer round or the legacy shape — has not made the
		// interrupted delivery step any healthier, so its failures keep
		// counting to the same bound instead of restarting at one forever.
		if d.Wait != nil && d.Wait.Cand != cand(r) {
			d.Wait = nil
			d.EnvGap = nil
			if e := d.save(ctx, pr, i.ID); e != nil {
				return e
			}
		}
	}
	// While a body write is unresolved or a correction still awaits the
	// proposer's decision, the acceptance basis may be changing: a ready
	// candidate must not publish until the basis settles. A failure or
	// progress report may still pass. The proposer's confirm and reject
	// entries always decide an open proposal, so the pause is never permanent.
	fresh := i
	finishUnchanged := canFinishUnchanged(j, r, &d)
	if finishUnchanged {
		current, err := s.unchangedBasis(ctx, pr, j)
		if err != nil {
			if p.IsTransient(err) {
				return waitResult(err)
			}
			return err
		}
		if !current {
			return s.release(ctx, key, i, &d)
		}
	}
	if r.Status == "ready" || r.Status == "failed" || finishUnchanged {
		var e error
		if fresh, e = h.Get(ctx, i.ID); e != nil {
			// A typed transient failure of the chain's own reads waits out
			// the persisted backoff and releases the claim: no write was
			// attempted, so the due claim safely re-takes the issue, and no
			// human to-do is manufactured.
			if p.IsTransient(e) {
				return waitResult(e)
			}
			return e
		}
		// A user may have rewritten the issue body or title directly while
		// the failed round ran — a requirement change that no comment ever
		// carries and that ignoring the Team's progress comments would
		// otherwise miss. The round releases so the next claim reads the
		// new basis; the old result and lease handling stay conservative.
		if r.Status == "failed" && digest(fresh) != j.Digest {
			return s.release(ctx, key, i, &d)
		}
		if r.Status == "ready" && d.Proposal != nil {
			if d.Proposal.Status == "applying" {
				return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
			}
			if liveProposal(&d, fresh) {
				return errors.New("正文修改提案待原提出人确认：请先在其确认入口接受或拒绝提案，再交付候选")
			}
			// Unbound or expired: the proposer already moved the body
			// elsewhere, so this proposal cannot decide the current basis
			// and must not block the delivery the new requirements asked for.
			d.Proposal = nil
		}
	}
	// A late human comment, including one posted directly on the host,
	// must not be silently overwritten by a result that never saw it.
	comments, err := teamComments(ctx, h, i.ID, d)
	if err != nil {
		if p.IsTransient(err) {
			return waitResult(err)
		}
		return err
	}
	latest := p.Transcript(comments)
	changed := latest != j.Feedback
	// A failed round's own progress conversation — Lead progress notes and
	// system notices posted while it ran — is not late user feedback: only
	// a change in the human feedback the claim saw counts as changed, so
	// the round keeps its normal failed handling. A legacy lease without a
	// persisted digest conservatively keeps the full-transcript comparison;
	// ready and wait results are never reinterpreted.
	// A resumed delivery had no new Lead turn to acknowledge feedback.
	// Never let a submitted transcript digest stand in for one.
	if resumed || (r.Status == "failed" && j.FeedbackHuman != "") {
		changed = humanFeedbackDigest(i.ID, comments) != j.FeedbackHuman
	}
	if changed && (resumed || r.FeedbackDigest != p.FeedbackDigest(latest)) {
		// A late comment must never be silently overwritten by a result that
		// never saw it — and the finished round's facts must not be lost
		// either: a ready round returns to the Lead with its candidate,
		// review conclusion, evidence and exact issue version kept as
		// context for the next claim, which also reads the unread comment.
		// The snapshot never revives the approval; delivering still requires
		// a live review bound to the round it judged.
		if r.Status == "ready" {
			reviewed, vErr := reviewedVersion(i.ID, r)
			if vErr != nil {
				reviewed = p.Issue{}
			}
			// The kept candidate must be a verifiable fact, not the result's
			// claim: read the task branch back before the round is recorded.
			// A branch that no longer holds the candidate is a conflict —
			// refuse with the bounded cause instead of snapshotting an
			// unverified head, exactly like the publish path below.
			if err := acceptCandidate(); err != nil {
				return err
			}
			// The returned round's conclusion joins the issue's review
			// history with its handoff facts.
			d.Rounds = appendRound(d.Rounds, r.Review)
			defer s.release(ctx, key, i, &d)
			d.Ready = nil
			d.Handoff = roundFromResult(r, reviewed, j.Issue, commentArrived)
			return s.returnToLead(ctx, pr, i, &d, commentArrived)
		}
		return s.release(ctx, key, i, &d)
	}
	if finishUnchanged {
		defer s.release(ctx, key, fresh, &d)
		if fresh.ID != i.ID || fresh.Title != r.IssueTitle || fresh.Body != r.IssueBody || !admits(pr, fresh) {
			return nil
		}
		return s.closeUnchanged(ctx, pr, fresh, &d, r.Summary)
	}
	if r.Status != "ready" {
		switch r.Status {
		case "failed", "needs_input", "no_changes":
		default:
			return errors.New("unknown execution result")
		}
		if r.Status == "needs_input" && d.Proposal != nil && d.Proposal.Status == "" && d.Proposal.Question != "" {
			// The waiting flag is bound to the hold this finish wrote. When
			// the run verifiably ended on a concrete ask, the flag follows it
			// exactly — armed only on the ask carrying the proposal, cleared
			// on a replaced ask, so the next fact never inherits the old
			// identity or question (#876 round 2). An unverifiable end keeps
			// a previously armed flag so legacy records stay working.
			if _, started, question := s.ownership(pr.Name, i.ID); started && question != "" {
				d.Proposal.Waiting = question == d.Proposal.Question
			}
		} else if d.Proposal != nil && d.Proposal.Status == "" {
			// A failed or no-change finish rewrote the hold off the ask too;
			// the flag only survives when no other ask verifiably owns the
			// wait this finish ended on.
			if _, started, question := s.ownership(pr.Name, i.ID); started && question != "" && question != d.Proposal.Question {
				d.Proposal.Waiting = false
			}
		}
		d.Hold = "needs_input"
		d.Detail = r.Status + ": " + r.Summary
		waitID := proposalWaitID(&d)
		questionWait := false
		if waitID == "" && r.Status == "needs_input" {
			if _, started, question := s.ownership(pr.Name, i.ID); started && question != "" {
				waitID, questionWait = question, true
			}
		}
		d.Result = resultFact(p.ResultKind(r.Status), r.Summary, waitID, comments)
		d.ResultQuestionWait = questionWait
		d.Wait = nil
		s.applyLeaseRunToDecision(&d, s.issueLeaseKey(pr.Name, i.ID), s.now())
		if e := d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		return s.release(ctx, key, i, &d)
	}
	if err := s.eligible(ctx, pr, fresh); err != nil {
		if p.IsTransient(err) {
			return waitResult(err)
		}
		_ = s.release(ctx, key, fresh, &d)
		return fmt.Errorf("submission: %w", err)
	}
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		if errors.Is(e, ErrStale) {
			return e
		}
		if p.IsTransient(e) {
			return waitResult(e)
		}
		return e
	}
	// The delivered round must carry the exact issue version its review
	// judged, and that version must be the platform's current one. The
	// Server verifies the pairing instead of trusting it and never rewrites
	// a review onto a newer version: any drift returns the round to the
	// Lead with its facts preserved for the next claim.
	reviewed, e := reviewedVersion(i.ID, r)
	if e != nil {
		return e
	}
	bind := digest(fresh)
	if bind != r.Review.Digest {
		if incoming != nil {
			if err := acceptCandidate(); err != nil {
				return err
			}
		}
		d.Rounds = appendRound(d.Rounds, r.Review)
		defer s.release(ctx, key, i, &d)
		d.Handoff = roundFromResult(r, reviewed, j.Issue, issueEdited)
		return s.returnToLead(ctx, pr, i, &d, issueEdited)
	}
	// The round is judged against the delivery rules the server holds now:
	// a lease claimed before a rule change never publishes evidence that
	// was gathered under the old ones. The round returns to the Lead with
	// its facts and re-runs under the new rules.
	if policy(pr) != policy(j.Project) {
		reason := deliveryRulesChanged
		if incoming != nil {
			if err := acceptCandidate(); err != nil {
				return err
			}
		}
		d.Rounds = appendRound(d.Rounds, r.Review)
		defer s.release(ctx, key, i, &d)
		d.Handoff = roundFromResult(r, reviewed, j.Issue, reason)
		return s.returnToLead(ctx, pr, i, &d, reason)
	}
	if base != r.Review.Base {
		if incoming != nil && r.Review.Base != j.Base {
			if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", r.Review.Base, base); err != nil {
				return errors.New("submission: review baseline is outside target history")
			}
		}
		// The target advanced past the reviewed baseline: instead of a full
		// model round, the candidate parks in the project's merge lane and
		// is mechanically re-verified on the latest baseline when its turn
		// comes. The facts stay verifiable in the recorded round, and the
		// read state this delivery verified is what the queue dispatch
		// compares later feedback against.
		feedback := p.FeedbackDigest(humanFeedback(comments))
		d.Rounds = appendRound(d.Rounds, r.Review)
		d.Ready = nil
		if err := s.parkCandidate(ctx, pr, i, &d, j, r, feedback, acceptCandidate); err != nil {
			return err
		}
		return s.release(ctx, key, i, &d)
	}
	old, e := h.Lookup(ctx, i.ID, j.Branch)
	if e != nil {
		if p.IsTransient(e) {
			return waitResult(e)
		}
		return e
	}
	if old.Merged || old.Closed {
		return errors.New("submission: existing PR closed externally")
	}
	if old.ID != j.PriorPR.ID || (old.Head != j.PriorPR.Head && old.Head != r.Head) {
		return errors.New("submission: PR head changed externally")
	}
	// An older client proves its review's issue version by digest only — no
	// carried body. It stays compatible while the platform still holds the
	// version the claim carried; once the body has moved, an unverified
	// pairing must not deliver: the Lead reads the current version, reviews
	// against it and delivers carrying that exact version.
	if reviewed.Title == "" && reviewed.Body == "" && r.Review.Digest != j.Digest {
		return errors.New("submission: the delivered result identifies its reviewed issue version by digest only and the claimed version has changed; reread the current issue, review against it and deliver carrying that exact version")
	}
	deliveredSpec, e := bindDeliveredSpec(&d, bind, r)
	if e != nil {
		return e
	}
	judgment := judgeHumanApproval(ctx, candidate, &d, base, r.Head, nil)
	if err := acceptCandidate(); err != nil {
		return err
	}
	d.Ready = nil
	d.Delivery = &delivery{
		Issue: i.ID, Policy: policy(pr), Review: r.Review,
		PR:       p.PR{Branch: j.Branch, Head: r.Head, Base: base},
		PriorPR:  &old,
		Evidence: r.Evidence, Spec: deliveredSpec, Summary: r.Summary, Pending: "publish",
		Authorized: !judgment.NeedsApproval, Manual: judgment.NeedsApproval || judgment.Inherited != nil,
		Approval: judgment.Inherited, ApprovalReason: judgment.Reason,
		Rework:     j.Handoff != nil || old.ID != "",
		IssueTitle: fresh.Title, IssueBody: fresh.Body, FeedbackDigest: p.FeedbackDigest(humanFeedback(comments)),
	}
	// The delivered round's review enters the issue's history next to the
	// conclusions recorded while the run was live. A result from an older
	// team carries no round number; the Server numbers it here.
	d.Rounds = appendRound(d.Rounds, r.Review)
	d.Hold = "needs_input"
	d.Detail = "Checking PR publication"
	d.clearResult()
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	s.auditApprovalJudgment(pr, fresh, &d, "approval", judgment)
	// Publish, the review record and the completion announcement describe
	// the platform's current version, never the copy the claim carried: a
	// correction adopted mid-run must not leak stale text outward.
	defer s.release(ctx, key, fresh, &d)
	return s.publishCandidate(ctx, pr, fresh, i, &d, false)
}

// publishCandidate carries one exact candidate through Publish and its
// read-back, shared by the fresh delivery and the reconciled re-drive. No
// step repeats a completed write: Publish reuses a standing PR and pushes
// only a missing branch tip, both proven by reads. A typed transient
// failure of the publish's own reads proves no write started: the
// approval receipt stays live and the round enters the persisted
// auto-wait instead of failing or returning to the Lead.
func (s *Server) publishCandidate(ctx context.Context, pr p.Project, fresh, i p.Issue, d *decision, resumed bool) error {
	x := d.Delivery
	h := s.hosts[pr.Name]
	s.auditOpen(pr, i, d, "publish", "发布候选 "+x.PR.Head+" 到分支 "+x.PR.Branch+"（base "+x.PR.Base+"），回执待核对")
	published, e := h.Publish(ctx, fresh, x.PR.Branch, x.PR.Head, x.PR.Base, x.Summary)
	if errors.Is(e, p.ErrBaseChanged) {
		// The target moved before the record landed: the same candidate
		// parks in the merge lane for one mechanical re-verification.
		return s.parkDelivery(ctx, pr, i, d, "发布时目标分支已推进，候选需要按序重验。", true)
	}
	if e != nil && p.IsTransient(e) && !p.WriteWasAttempted(e) {
		x.Pending = ""
		d.Hold = "approval"
		d.clearResult()
		s.auditWriteRefused(pr, i, d, "publish", Safe(e))
		return s.armWait(ctx, pr, i, d, "publish", Safe(e), proofPreWrite)
	}
	if e != nil {
		actual, readErr := h.Lookup(ctx, i.ID, x.PR.Branch)
		if p.IsTransient(readErr) {
			// The write was issued; only its confirmation read is lost. The
			// receipt persists and the backoff gates the re-read — the due
			// reconciliation completes the chain by reading, never a replay.
			x.Pending = "publish"
			s.auditWriteUnconfirmed(pr, i, d, "publish", Safe(readErr))
			return s.armWait(ctx, pr, i, d, "publish", Safe(readErr), proofWritten)
		}
		if readErr == nil && actual.ID != "" && actual.Head != "" && actual.Head != x.PR.Head && !actual.Closed && !actual.Merged {
			s.auditWriteUnconfirmed(pr, i, d, "publish", Safe(e))
			return s.changedCandidate(ctx, pr, i, d, actual)
		}
		if readErr != nil || actual.ID == "" || actual.Head != x.PR.Head || actual.Merged {
			return s.uncertain(pr, i, d, e)
		}
		published = actual
	}
	return s.review(ctx, pr, fresh, d, published, resumed)
}

// republish re-drives an interrupted publish once the persisted wait is
// due. The marker — the armed wait of the publish stage — is the only
// proof that no write ever started; everything else is re-verified against
// the platform's current truth before the pending marker is persisted and
// the idempotent publish path takes over, so a moved issue, a changed rule,
// a drifted target or an unread comment never publishes over it.
func (s *Server) republish(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR) error {
	x := d.Delivery
	h := s.hosts[pr.Name]
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		if p.IsTransient(e) {
			return s.armWait(ctx, pr, i, d, "publish", Safe(e), proofUnknown)
		}
		return e
	}
	if digest(fresh) != x.Review.Digest {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, issueEdited)
	}
	// A pending body proposal leaves the acceptance basis undecided, as in
	// the fresh delivery path.
	if d.Proposal != nil {
		if d.Proposal.Status == "applying" {
			return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
		}
		if liveProposal(d, fresh) {
			return errors.New("正文修改提案待原提出人确认：请先在其确认入口接受或拒绝提案，再交付候选")
		}
		d.Proposal = nil
	}
	if policy(pr) != x.Policy {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, deliveryRulesChanged)
	}
	if x.Queue != nil && x.PriorPR != nil && queuePRChanged(actual, *x.PriorPR) {
		return s.returnToLead(ctx, pr, i, d, "候选 PR 在发布等待期间被外部改动，退回独立核对。")
	}
	if e := s.eligible(ctx, pr, fresh); e != nil {
		if p.IsTransient(e) {
			return s.armWait(ctx, pr, i, d, "publish", Safe(e), proofUnknown)
		}
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, "项目准入已变化："+Safe(e))
	}
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		if errors.Is(e, ErrStale) {
			return e
		}
		if p.IsTransient(e) {
			return s.armWait(ctx, pr, i, d, "publish", Safe(e), proofUnknown)
		}
		return e
	}
	if base != x.PR.Base {
		// The target advanced while the publish waited: the same candidate
		// parks in the merge lane for one mechanical re-verification.
		d.Wait = nil
		return s.parkDelivery(ctx, pr, i, d, "发布等待期间目标分支已推进，候选需要按序重验。", true)
	}
	if err := currentHead(ctx, pr, x.PR.Branch, x.PR.Head); err != nil {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, "候选分支在发布等待期间被外部改动（"+Safe(err)+"），退回独立核对。")
	}
	comments, err := teamComments(ctx, h, i.ID, *d)
	if err != nil {
		if p.IsTransient(err) {
			return s.armWait(ctx, pr, i, d, "publish", Safe(err), proofUnknown)
		}
		return err
	}
	if x.FeedbackDigest != "" && p.FeedbackDigest(humanFeedback(comments)) != x.FeedbackDigest {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, commentArrived)
	}
	// The marker persists before the external write: a crash between this
	// save and the publish leaves the exact receipt to reconcile, never a
	// blind replay. Any write proof a wait still carries describes an
	// earlier step's write, never this one — it goes before this write can
	// be armed again.
	if d.Wait != nil {
		d.Wait.Rewrite = false
	}
	x.Pending = "publish"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	return s.publishCandidate(ctx, pr, fresh, i, d, true)
}

// cand names the delivered candidate a result carries: the exact head and
// the reviewed issue version it judged.
func cand(r p.Result) string {
	return r.Head + " " + r.Review.Digest
}

// armWaitResult arms the ready-delivery chain's lost read and stamps the
// delivered candidate the chain is armed against: a later ready result of
// the same candidate counts in the same chain, a different candidate opens
// a fresh one.
func (s *Server) armWaitResult(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string, r p.Result) error {
	if e := s.armWait(ctx, pr, i, d, "remote", reason, proofUnknown); e != nil {
		return e
	}
	d.Wait.Cand = cand(r)
	return d.save(ctx, pr, i.ID)
}

func freshTitle(i p.Issue, r p.Result) string {
	if r.IssueTitle != "" {
		return r.IssueTitle
	}
	return i.Title
}

func freshBody(i p.Issue, r p.Result) string {
	if r.IssueBody != "" {
		return r.IssueBody
	}
	return i.Body
}

// bindDeliveredSpec applies the delivery-time plan rules of a ready round
// to the decision, shared by the direct and lane-parked delivery paths.
func bindDeliveredSpec(d *decision, bind string, r p.Result) (string, error) {
	deliveredSpec := ""
	if r.Spec != "" {
		deliveredSpec = strings.TrimSpace(r.Spec)
		if d.Spec != "" && d.SpecDigest == r.Review.Digest && deliveredSpec != d.Spec {
			return "", errors.New("submission: the delivered plan does not match the plan recorded for the reviewed issue version; the recorded plan stays authoritative — request review carrying the recorded plan, or record the corrected plan first and review again")
		}
		if d.Spec != "" && d.SpecDigest != r.Review.Digest && deliveredSpec == d.Spec {
			return "", errors.New("submission: the delivered plan is the record bound to an earlier issue version and the body has moved; a plan must not be silently rebound — record the plan for the current version through the spec entry, then deliver")
		}
		d.Spec, d.SpecDigest = deliveredSpec, bind
	} else if d.Spec != "" && d.SpecDigest == r.Review.Digest {
		return "", errors.New("submission: the delivered result drops the plan recorded for the reviewed issue version; the recorded plan stays authoritative — request review carrying the recorded plan")
	}
	return deliveredSpec, nil
}

func validate(j p.Job, r p.Result) error {
	v := r.Review
	if v.Decision != "approve" || v.Digest == "" || v.Base == "" || v.Head != r.Head || strings.TrimSpace(v.Message) == "" {
		return errors.New("submission: need independent approval for exact candidate, base and issue")
	}
	// The review's issue version is checked against the platform's current
	// state after the fresh read below, so an edit after the claim never
	// passes silently and a review never gets rewritten onto a newer version.
	if j.Project.RequireSpec && strings.TrimSpace(r.Spec) == "" {
		return errors.New("submission: required spec missing")
	}
	return nil
}
func currentHead(ctx context.Context, pr p.Project, b, h string) error {
	actual, e := git(ctx, pr.Path, nil, "rev-parse", "--verify", "refs/heads/"+b)
	if e != nil {
		return e
	}
	if actual != h {
		return errors.New("candidate branch changed")
	}
	return nil
}
func (s *Server) uncertain(pr p.Project, i p.Issue, d *decision, cause error) error {
	// The real failure replaces any spent wait: the record never keeps
	// claiming that no human action is needed while it holds one. The lane
	// position stays with the receipt — the next recovery pass releases it
	// when the read still cannot confirm the write.
	d.Wait = nil
	d.Hold = "needs_input"
	// ExecutionDiagnosticSummary keeps both ends of the redacted cause: a
	// long joined host error carries its stage phrase at the head and the
	// line that decides at the tail, so neither truncation end alone may
	// record only padding in the audit, detail, notice and returned error.
	detail := p.ExecutionDiagnosticSummary(d.Delivery.Pending+": "+SafeLine(cause), 400)
	detailCause := strings.TrimPrefix(detail, d.Delivery.Pending+": ")
	if d.Delivery.Pending != "" {
		s.auditWriteUnconfirmed(pr, i, d, d.Delivery.Pending, detailCause)
	}
	d.Detail = detail
	d.clearResult()
	notice := armUncertain(d, pr.Name, i.ID)
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	if e := d.save(context.Background(), pr, i.ID); e != nil {
		saveCause := p.ExecutionDiagnosticSummary(SafeLine(e), 120)
		return errors.New(p.ExecutionDiagnosticSummary("delivery "+d.Delivery.Pending+": "+detailCause+"（保存记录失败："+saveCause+"）", 400))
	}
	if notice != "" {
		s.emitUncertainNotice(pr, i, d, notice)
	}
	return errors.New(p.ExecutionDiagnosticSummary("delivery "+d.Delivery.Pending+": "+detailCause, 400))
}

// emitUncertainNotice sends the one bounded, redacted notice for a
// persisted uncertain delivery receipt through the existing channel
// notification route. The caller has already persisted the decision and
// its stable notice identifier, so a channel failure can never change the
// recorded human hold or the returned diagnostic.
func (s *Server) emitUncertainNotice(pr p.Project, i p.Issue, d *decision, notice string) {
	if notice == "" || d.Delivery == nil || d.Delivery.Pending == "" {
		return
	}
	stage := d.Delivery.Pending
	cause := strings.TrimPrefix(d.Detail, stage+": ")
	if cause == d.Detail {
		cause = d.Detail
	}
	cause = p.ExecutionDiagnosticSummary(cause, 180)
	text := p.Diagnostic("交付结果需要人工核对：#" + i.ID + " 在 " + stage +
		" 阶段无法自动确认回执，系统未重放写入。原因：" + cause +
		"。请在 Web Console 打开工单 #" + i.ID + " 核对实际状态后恢复执行。")
	it := s.displayItem(pr.Name, i, *d, lease{})
	s.auditDelivery(pr, i, d, "notify", attemptNoted,
		"交付不确定回执通知（请求 "+notice+"）：阶段 "+stage+" 原因 "+cause, notice)
	s.emit(it, p.Comment{Role: "server", RequestID: notice, Text: text, At: s.now().UTC()})
}
func (s *Server) review(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR, resumed bool) error {
	x := d.Delivery
	if actual.ID == "" || actual.Head != x.PR.Head || actual.Merged || actual.Closed || actual.Branch != x.PR.Branch {
		return s.uncertain(pr, i, d, errors.New("unexpected published candidate"))
	}
	d.PublicationMismatch = nil
	x.PR.ID, x.PR.URL = actual.ID, actual.URL
	x.PriorPR = nil
	// A confirmed publication resolves any previous uncertain receipt; a
	// later review-stage uncertainty is a fresh state with its own notice.
	x.clearUncertain()
	// A recovered publish receipt can carry a stale PR base. Only the
	// target branch can confirm drift from the candidate's verified base.
	if actual.Base != "" && actual.Base != x.PR.Base {
		base, err := s.projectBase(ctx, pr)
		if err != nil {
			if errors.Is(err, ErrStale) {
				return err
			}
			if p.IsTransient(err) {
				return s.armWait(ctx, pr, i, d, waitKind(x.Pending), Safe(err), proofUnknown)
			}
			laneClear(d)
			return s.uncertain(pr, i, d, err)
		}
		if base != x.PR.Base {
			return s.parkDelivery(ctx, pr, i, d, "发布确认时目标分支已推进，候选需要按序重验。", true)
		}
	}
	// The publish write is confirmed here: a publish-stage chain the wait
	// still carries is genuinely over, so the review stage's own failures
	// open a fresh segment instead of inheriting its spent budget.
	if d.Wait != nil && d.Wait.Kind == "publish" {
		d.Wait.Progress = true
	}
	s.auditConfirmed(pr, i, d, "publish", "发布已确认：PR "+actual.ID+"（head "+actual.Head+"）")
	if x.Queue != nil {
		// A merge-queue derivation records no host review: the recorded
		// history keeps the original round bound to the original candidate,
		// and writing that judgment onto the synthesized head — or inventing
		// a reviewer identity for it — would forge a review nobody made. The
		// machine evidence travels in the decision's queue trace instead.
		return s.afterReview(ctx, pr, i, d, resumed)
	}
	// The review write is about to be issued: any write proof a wait still
	// carries describes an earlier step's write, never this one — it goes
	// before this save, so a crash or a lost read can never transfer it to
	// the review write.
	if d.Wait != nil {
		d.Wait.Rewrite = false
	}
	x.Pending = "review"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	s.auditOpen(pr, i, d, "review", "向 PR "+x.PR.ID+" 写入审查记录（独立核对结论），回执待核对")
	if e := s.hosts[pr.Name].RecordReview(ctx, x.PR, x.Review); e != nil {
		if p.IsTransient(e) && !p.WriteWasAttempted(e) {
			s.auditWriteRefused(pr, i, d, "review", Safe(e))
			// The write's own pre-write read failed transiently: nothing was
			// issued, so the armed wait carries the one proof that lets the
			// due pass re-drive this exact write — behind review's own
			// identity re-check, and after the proof was cleared.
			return s.armWait(ctx, pr, i, d, "review", Safe(e), proofPreWrite)
		}
		if p.IsTransient(e) {
			// The write was issued and its outcome is unknown: the pending
			// receipt stays and the chain reconciles read-only — the due pass
			// verifies by reading, never a second blind record.
			s.auditWriteUnconfirmed(pr, i, d, "review", Safe(e))
			return s.armWait(ctx, pr, i, d, "review", Safe(e), proofWritten)
		}
		return s.uncertain(pr, i, d, e)
	}
	s.auditConfirmed(pr, i, d, "review", "审查记录已写入 PR "+x.PR.ID)
	return s.afterReview(ctx, pr, i, d, resumed)
}
func (s *Server) afterReview(ctx context.Context, pr p.Project, i p.Issue, d *decision, resumed bool) error {
	x := d.Delivery
	if !x.Authorized && x.Policy != policy(pr) {
		return s.returnToLead(ctx, pr, i, d, deliveryRulesChanged)
	}
	x.Pending = ""
	x.clearUncertain()
	// The publish-and-review chain completed: its wait, if any, is over.
	// The next independent failure of a later step arms a fresh chain with
	// its own retry budget.
	d.Wait = nil
	// A candidate that still owes a human approval waits for the hosted CI
	// first when the platform's merge gate would judge one: asking for the
	// approval while the checks run would make the approval useless on a
	// failure and force a second human round. A candidate that never asks
	// for approval, or a host without a CI-verdict gate, goes straight to
	// the approval hold as before.
	if !x.Authorized {
		if v, gated := s.hosts[pr.Name].(p.CIVerdict); gated {
			return s.approvalGate(ctx, pr, i, d, v, resumed)
		}
	}
	return s.awaitApproval(ctx, pr, i, d, resumed)
}

// The first empty read uses the normal persisted CI wait (30s). A
// transient read alone never counts. Only an approved candidate whose own
// pre-approval gate already judged this head's checks may treat an empty
// snapshot as final — an approval-inherited head is new and owes its own
// first read.
func (d *decision) gatePR() p.PR {
	x, w := d.Delivery, d.Wait
	pr := x.PR
	// An interrupted check cannot establish an empty successful rollup.
	if w != nil && w.Stage == interruptedChecks {
		pr.CIRecheck = false
		return pr
	}
	pr.CIRecheck = (w != nil && !w.Progress && (w.isCI() || w.CIPolls > 0)) || (x.Manual && x.Authorized && x.GatePassed)
	return pr
}

// An interruption never authorizes rerunning a workflow. Release the lane
// and observe the same candidate for a replacement result under the normal
// external-failure budget. The original gate still decides what may follow.
func (s *Server) observeInterruptedCI(ctx context.Context, pr p.Project, i p.Issue, d *decision, err error) error {
	laneClear(d)
	d.Hold = "blocked"
	d.clearResult()
	failure := p.WaitFailure{Stage: interruptedChecks, Reason: Safe(err)}
	return s.armWaitUntil(ctx, pr, i, d, "checks", failure, proofPreWrite, time.Time{}, true, d.Delivery.Pending == "gate")
}

// approvalGate reads the hosted-CI verdict of the exact candidate before
// the approval hold: pass opens the approval gate, pending arms the same
// persisted checks wait the merge gate uses (re-read on its backoff
// schedule, never a second approval card while it runs), failed enters the
// existing CI-fix loop with no approval notice, and a typed transient
// read failure backs off. The due pass re-enters here through recover's
// gate stage.
func (s *Server) approvalGate(ctx context.Context, pr p.Project, i p.Issue, d *decision, v p.CIVerdict, resumed bool) error {
	x := d.Delivery
	err := v.CIVerdict(ctx, d.gatePR())
	if err == nil {
		x.GatePassed = true
		s.auditDelivery(pr, i, d, "checks", attemptPassed, "托管门禁通过：候选转入人工审批。")
		if e := s.gateFresh(ctx, pr, i, d, resumed); e != nil {
			return e
		}
		if d.Delivery == nil {
			// A stale basis already completed its own transition — the round
			// returned to the Lead; nothing here re-enters the delivery.
			return nil
		}
		return s.awaitApproval(ctx, pr, i, d, resumed)
	}
	if p.IsTransient(err) {
		x.Pending = "gate"
		d.Hold = "blocked"
		d.clearResult()
		s.auditWriteRefused(pr, i, d, "checks", Safe(err))
		return s.armWait(ctx, pr, i, d, "checks", Safe(err), proofUnknown)
	}
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) {
		// A deterministic, untyped read refusal — an auth rejection, a gone
		// record — surfaces with its real cause instead of masquerading as
		// a CI verdict.
		return s.restGateRead(ctx, pr, i, d, err)
	}
	if ci.CIState() == "interrupted" {
		x.Pending = "gate"
		return s.observeInterruptedCI(ctx, pr, i, d, err)
	}
	if ci.CIState() == "pending" {
		x.Pending = "gate"
		d.Hold = "blocked"
		d.clearResult()
		// The user-facing wait reason names the checks still owed in
		// Chinese; the internal English verdict stays in the audit trail.
		waitReason := Safe(err)
		var ciWait interface{ CIWaitText() string }
		if errors.As(err, &ciWait) {
			waitReason = ciWait.CIWaitText()
		}
		s.auditDelivery(pr, i, d, "checks", attemptWaiting, "托管 CI 进行中，候选等待检查结果后再转人工审批："+waitReason)
		return s.armCIApprovalWait(ctx, pr, i, d, waitReason)
	}
	// A failed verdict keeps its own structured evidence — run identity,
	// pinned links, bounded logs — bound to this exact candidate in the
	// event history, and enters the existing CI-fix loop: the round returns
	// to the Lead with its diagnosis, never an approval notice.
	diag := s.ciDiag(ctx, s.hosts[pr.Name], x, failedJobsFromErr(err), Safe(err))
	s.auditDeliveryCI(pr, i, d, "checks", attemptFailed, "托管 CI 失败："+Safe(err)+" 失败作业: "+failedJobs(diag), diag)
	return s.returnCIFailed(ctx, pr, i, d, diag, Safe(err))
}

// restGateRead rests a pre-approval candidate after a deterministic read
// refusal of the gate's own checks. No write is in flight: the candidate
// keeps the gate marker so a pause/resume re-enters the gate instead of
// opening an approval a verdict never confirmed, and the stale automatic
// wait goes with the refusal so the rest is visible and no old schedule
// keeps driving reads.
func (s *Server) restGateRead(ctx context.Context, pr p.Project, i p.Issue, d *decision, err error) error {
	if x := d.Delivery; x != nil {
		x.Pending = "gate"
	}
	laneClear(d)
	d.Wait = nil
	d.Hold = "needs_input"
	d.Detail = "checks: " + Safe(err)
	d.clearResult()
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	if e := d.save(ctx, pr, i.ID); e != nil {
		return errors.Join(e, err)
	}
	return err
}

// gateFresh re-verifies, on a resumed gate pass, the facts the fresh
// delivery proved at Finish: the issue version, unread human feedback and
// the target branch. A candidate whose basis moved while the checks ran
// never reaches the approval hold stale — it returns to the Lead, or parks
// in the merge lane for one mechanical re-verification when only the base
// advanced.
func (s *Server) gateFresh(ctx context.Context, pr p.Project, i p.Issue, d *decision, resumed bool) error {
	if !resumed {
		return nil
	}
	x := d.Delivery
	h := s.hosts[pr.Name]
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		if p.IsTransient(e) {
			return s.armWait(ctx, pr, i, d, "checks", Safe(e), proofUnknown)
		}
		return s.restGateRead(ctx, pr, i, d, e)
	}
	if digest(fresh) != x.Review.Digest {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, issueEdited)
	}
	comments, err := teamComments(ctx, h, i.ID, *d)
	if err != nil {
		if p.IsTransient(err) {
			return s.armWait(ctx, pr, i, d, "checks", Safe(err), proofUnknown)
		}
		return s.restGateRead(ctx, pr, i, d, err)
	}
	if x.FeedbackDigest != "" && p.FeedbackDigest(humanFeedback(comments)) != x.FeedbackDigest {
		d.Wait = nil
		return s.returnToLead(ctx, pr, i, d, commentArrived)
	}
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		if errors.Is(e, ErrStale) {
			return e
		}
		if p.IsTransient(e) {
			return s.armWait(ctx, pr, i, d, "checks", Safe(e), proofUnknown)
		}
		return s.restGateRead(ctx, pr, i, d, e)
	}
	if base != x.PR.Base {
		d.Wait = nil
		return s.parkDelivery(ctx, pr, i, d, "等待托管 CI 期间目标分支已推进，候选需要按序重验。", true)
	}
	return nil
}

// awaitApproval is the approval hold itself: the candidate rests for the
// human's exact-candidate approval, and an authorized chain proceeds to
// the merge write. Recovered and inherited approvals recheck the feedback
// that could have arrived since the candidate was reviewed.
func (s *Server) awaitApproval(ctx context.Context, pr p.Project, i p.Issue, d *decision, resumed bool) error {
	x := d.Delivery
	x.Pending = ""
	// The gate chain — publish, review, the pre-approval CI wait — is over:
	// the next independent failure arms a fresh one.
	d.Wait = nil
	d.Hold = "approval"
	d.clearResult()
	d.Detail = x.Summary
	// A candidate that rests for the human's approval owes the channels the
	// approval notice (#783): the stable identifier arms inside the decision
	// before the save, so the crash window between that save and the
	// emission leaves the identifier owed and the next reconciliation
	// replays the very same id — never a lost or doubled card. A candidate
	// that will proceed on its existing authorization owes nothing: it
	// never rests in this hold and lands without an approval round.
	if !x.Authorized {
		armApprovalNotice(d, pr.Name, i.ID, x.PR.Head)
		s.captureApprovalContext(ctx, pr, x)
	}
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	if !x.Authorized {
		// The stable identifier armed before the save drives the approval
		// notice on every path — fresh runner delivery, standalone recovery
		// after hosted CI, and interrupted-write reconciliation — so the
		// channels dedupe on it and never see a second unleased announce.
		return s.approvalNotice(ctx, pr, i, d)
	}
	return s.land(ctx, pr, i, d, resumed || x.Approval != nil)
}

const (
	deliveryRulesChanged = "项目交付规则已变更，请按新规则重新执行检查和评审。"
	issueEdited          = "Issue 已更新。请对照最新需求检查任务分支，决定是否调整实现，已有成果可直接送审。"
	commentArrived       = "交付前收到未读留言，本轮未发布。请先读取留言并自行判断它对候选的影响；已评候选、审查结论与证据已保留，确认仍适用后可再次送审。"
	queueCommentArrived  = "队列等待期间收到未读留言，本轮未派发。请先读取留言并自行判断它对候选的影响；已评候选、审查结论与证据已保留，确认仍适用后可再次送审。"
)

// reviewedVersion reconstructs the exact issue version a delivered round's
// review bound to. A result that carries its worked version must pair with
// Review.Digest byte for byte — anything else is a forged pairing the
// Server refuses instead of delivering over an unverified version. Results
// from older teams during a rolling upgrade carry no version: their digest
// is still checked against the platform below, and Finish additionally
// accepts them only while the claimed version is still the current one —
// a moved body with a digest-only pairing is never delivered.
func reviewedVersion(id string, r p.Result) (p.Issue, error) {
	if r.IssueTitle == "" && r.IssueBody == "" {
		return p.Issue{}, nil
	}
	v := p.Issue{ID: id, Title: r.IssueTitle, Body: r.IssueBody}
	if p.Digest(v) != r.Review.Digest {
		return v, errors.New("submission: the delivered issue version does not match the reviewed version digest")
	}
	return v, nil
}

// liveProposal reports whether an open body correction still decides the
// current acceptance basis: a proposal is live only while the platform
// still holds the body version it was bound to. A proposal bound to another
// version — or to none — expired when the body moved and cannot block a
// delivery; "applying" is never expired here, because its write outcome
// must be reconciled first.
func liveProposal(d *decision, current p.Issue) bool {
	if d.Proposal == nil {
		return false
	}
	if d.Proposal.Status == "applying" {
		return true
	}
	return d.Proposal.Base != "" && d.Proposal.Base == digest(current)
}

// Keep the task branch, keep the round's verifiable facts for the next
// Lead and Reviewer, and never reuse approval of an earlier candidate.
// A lane position the issue still holds is released with it.
func (s *Server) returnToLead(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	return s.returnToLeadDiag(ctx, pr, i, d, reason, nil)
}

// returnToLeadDiag returns the round to the Lead and attaches a structured
// hosted-CI diagnosis to the kept handoff facts when one exists. The
// diagnosis travels bound to its own candidate; it never authorizes
// anything and never revives the expired approval.
func (s *Server) returnToLeadDiag(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string, diag *p.CIDiagnosis) error {
	head := ""
	if x := d.Delivery; x != nil {
		head = x.PR.Head
	} else if d.Handoff != nil {
		head = d.Handoff.Head
	}
	s.auditDelivery(pr, i, d, "return", attemptRefused, "候选 "+head+" 退回 Lead，未交付："+reason)
	keepRound(d, reason)
	if diag != nil && d.Handoff != nil {
		d.Handoff.CI = diag
	}
	d.Delivery = nil
	d.Wait = nil
	laneClear(d)
	d.Hold = ""
	d.clearResult()
	d.Detail = reason
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return d.save(ctx, pr, i.ID)
}

// maxCIFixes, ciDiag, failedJobsFromErr, isMergeStateRefusal, returnCIFailed
// and failedJobs live in ci.go: the hosted-CI failure loop is one
// responsibility on its own.

// roundFromResult snapshots a finished round the Server refused to deliver:
// its candidate, review, evidence and the exact issue version it was judged
// against stay available to the next claim. The reviewed version comes from
// the carried copy when the result has one; otherwise the claimed copy is
// used only when the digests agree — an unknown body is never fabricated.
func roundFromResult(r p.Result, reviewed, claimed p.Issue, reason string) *p.Handoff {
	v := reviewed
	if v.Title == "" && v.Body == "" {
		if r.Review.Digest == digest(claimed) {
			v = claimed
		} else {
			v = p.Issue{}
		}
	}
	return &p.Handoff{Reason: reason, Digest: r.Review.Digest, Title: v.Title, Body: v.Body,
		Head: r.Head, Base: r.Review.Base, Decision: r.Review.Decision, Message: r.Review.Message,
		Evidence: r.Evidence, Summary: r.Summary}
}

// keepRound preserves a finished delivery round's facts — the issue version
// it was reviewed against, the candidate, baseline, review conclusion and
// verified evidence — so the next claim can judge what a requirement or
// baseline change invalidated and what still applies. A snapshot never
// authorizes anything: only a live d.Delivery can.
func keepRound(d *decision, reason string) {
	x := d.Delivery
	if x == nil {
		return
	}
	// The handoff names the candidate the recorded decision actually judged
	// — the review's own binding — never a synthesized head the reviewer
	// never saw; a queue derivation travels beside it, so the machine
	// evidence of a re-verification is never presented as the reviewed
	// round's own facts.
	h := &p.Handoff{Reason: reason, Digest: x.Review.Digest, Title: x.IssueTitle, Body: x.IssueBody,
		Head: x.Review.Head, Base: x.Review.Base, PR: x.PR.ID, Merged: x.PR.Merged,
		Decision: x.Review.Decision, Message: x.Review.Message, Evidence: x.Evidence, Summary: x.Summary}
	if x.Queue != nil {
		h.Queue = x.Queue.derivation()
	}
	d.Handoff = h
}

// land carries the approved candidate into the merge write. Everything is
// re-verified against the platform's current truth first; the one external
// write is issued only over the exact recorded candidate. resumed marks a
// land call that continues an interrupted chain (the recovery pass, a
// parked queue candidate): such a round re-judges the comments that
// arrived while it waited, while the human's own explicit approval at the
// gate never re-reads them.
//
// land takes the project merge guard itself: the FIFO judgment (the lane
// scan and the ahead check), a parking decision made inside it, and the
// one merge write plus its confirmation read-back all run inside a single
// guard hold, so no same-sequence window and no concurrent or out-of-order
// merge can open. The post-merge close and notification run after the
// guard is released: their latency never holds the project's merge lane.
func (s *Server) land(ctx context.Context, pr p.Project, i p.Issue, d *decision, resumed bool) error {
	var merged bool
	err := s.withMergeGuard(ctx, pr.Name, func() error {
		var e error
		merged, e = s.landLocked(ctx, pr, i, d, resumed)
		return e
	})
	if err != nil || !merged {
		return err
	}
	// The post-merge chain (#1133) also runs on a live context: a merge
	// whose receipt was just confirmed live closes normally — bounded —
	// even when the caller's context was canceled mid-merge, instead of
	// the dead context forging an unknown close receipt. But the close is
	// fresh remote work, never work already in flight: after the server's
	// own shutdown no new write starts under any detached context. A live
	// service bounds the chain on the lifecycle (so a shutdown that
	// arrives mid-close still stops it), and a dead one persists the
	// confirmed merge receipt for the read-only reconciliation that
	// finishes the delivery on a later pass.

	if ctx.Err() != nil {
		if s.lifecycleContext().Err() != nil {
			bctx, bcancel := liveCancelCtx(ctx)
			defer bcancel()
			x := d.Delivery
			x.PR.Merged = true
			x.PreMerge = false
			x.clearUncertain()
			s.auditConfirmed(pr, i, d, "merge", "合入已确认：PR "+x.PR.ID+"（head "+x.PR.Head+"）已进入 "+x.PR.Base)
			return d.save(bctx, pr, i.ID)
		}
		live, cancelLive := context.WithTimeout(s.lifecycleContext(), mergeCancelBound)
		defer cancelLive()
		return s.afterMerge(live, pr, i, d)
	}
	actx, acancel := liveCancelCtx(ctx)
	defer acancel()
	return s.afterMerge(actx, pr, i, d)
}

// landLocked is land's guarded body: the merge guard is held on entry and
// released by land. It reports whether the merge write was confirmed by
// its read-back, so land can run afterMerge outside the guard.
func (s *Server) landLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision, resumed bool) (bool, error) {
	x := d.Delivery
	h := s.hosts[pr.Name]
	if x.Policy != policy(pr) {
		return false, s.returnToLead(ctx, pr, i, d, deliveryRulesChanged)
	}
	if !x.Authorized || x.Review.Decision != "approve" {
		return false, errors.New("missing approval")
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return false, s.landRead(ctx, pr, i, d, e)
	}
	// A correction still deciding the current basis pauses the merge; an
	// unbound or expired one cannot decide it and releases the delivery.
	if d.Proposal != nil {
		if d.Proposal.Status == "applying" {
			return false, errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
		}
		if liveProposal(d, fresh) {
			return false, errors.New("正文修改提案待原提出人确认：请先在其确认入口接受或拒绝提案，再合入候选")
		}
		d.Proposal = nil
	}
	// The approval lands only over the exact version its review judged;
	// anything else returns the round to the Lead with its facts preserved.
	if digest(fresh) != x.Review.Digest {
		return false, s.returnToLead(ctx, pr, i, d, issueEdited)
	}
	// A human comment that arrived while the round sat inside an automatic
	// wait is unread: the resumed merge waits until the round has judged
	// it. A legacy record without the read state cannot prove a drift and
	// merges as before. The human's own explicit approval — the normal
	// gate decision — is never second-guessed by this check: the approver
	// just acted on the thread they read.
	if resumed {
		comments, err := teamComments(ctx, h, i.ID, *d)
		if err != nil {
			return false, s.landRead(ctx, pr, i, d, err)
		}
		if x.FeedbackDigest != "" && p.FeedbackDigest(humanFeedback(comments)) != x.FeedbackDigest {
			return false, s.returnToLead(ctx, pr, i, d, commentArrived)
		}
	}
	if e = s.eligible(ctx, pr, fresh); e != nil {
		return false, s.landRead(ctx, pr, i, d, e)
	}
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		if errors.Is(e, ErrStale) {
			return false, e
		}
		return false, s.landRead(ctx, pr, i, d, e)
	}
	if base != x.PR.Base {
		// The target advanced between publication and merge: the candidate
		// parks in the merge lane instead of a full model round.
		return false, s.parkDeliveryLocked(ctx, pr, i, d, "合入前目标分支已推进，候选需要按序重验。", true)
	}
	// Strict FIFO: a candidate may merge only when every older unresolved
	// candidate has merged, returned or paused. An approval held by a human
	// never holds a lane position, so it never appears here.
	ahead, e := s.laneAhead(ctx, pr, d, i.ID)
	if e != nil {
		return false, s.landRead(ctx, pr, i, d, e)
	}
	if len(ahead) > 0 {
		return false, s.parkDeliveryLocked(ctx, pr, i, d, "等待前序候选按序合入。", false)
	}
	actual, e := h.Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		return false, s.landRead(ctx, pr, i, d, e)
	}
	if actual.ID != x.PR.ID || actual.Head != x.PR.Head || actual.Branch != x.PR.Branch || actual.Merged || actual.Closed {
		cause := p.Diagnostic(fmt.Sprintf("PR id %s head %s merged=%v closed=%v", actual.ID, actual.Head, actual.Merged, actual.Closed))
		return false, s.returnToLead(ctx, pr, i, d, "候选 PR 在合入核对时被外部改动（"+cause+"），退回独立核对。")
	}
	if err := currentHead(ctx, pr, x.PR.Branch, x.PR.Head); err != nil {
		return false, s.landRead(ctx, pr, i, d, err)
	}
	if err := verify(ctx, pr, x.PR.Head, base); err != nil {
		return false, s.landRead(ctx, pr, i, d, err)
	}
	pendingBefore := x.Pending
	x.Pending = "merge"
	// The breakpoint marker ends here: past this save the merge write may
	// be issued and its receipt become unknown, and an unknown receipt is
	// never resumable as a pre-merge gate — only reconciliation by reading
	// may resolve it.
	x.PreMerge = false
	d.Hold = "needs_input"
	d.Detail = "Checking merge"
	d.clearResult()
	if e = d.save(ctx, pr, i.ID); e != nil {
		return false, e
	}
	s.auditOpen(pr, i, d, "merge", "合入 PR "+x.PR.ID+"（head "+x.PR.Head+"）到 "+base+"，回执待核对")
	writeErr := h.Merge(ctx, d.gatePR())
	if _, hosted := h.(p.CIVerdict); hosted && writeErr == nil {
		// The gate's own pre-merge read saw all reported checks satisfied —
		// a passing verdict has its own history, bound to the candidate,
		// not just the failing ones.
		s.auditDelivery(pr, i, d, "checks", attemptPassed, "托管门禁通过：合入调用未被所需检查拒绝。")
	}
	if errors.Is(writeErr, p.ErrBaseChanged) {
		return false, s.parkDeliveryLocked(ctx, pr, i, d, "合入时目标分支已推进，候选需要按序重验。", true)
	}
	// CIState is only returned before the adapter issues a merge.
	var ci interface{ CIState() string }
	if errors.As(writeErr, &ci) {
		x.Pending = ""
		if ci.CIState() == "interrupted" {
			x.Pending = "checks"
			return false, s.observeInterruptedCI(ctx, pr, i, d, writeErr)
		}
		if ci.CIState() == "pending" {
			x.Pending = "checks"
			d.Hold = "blocked"
			d.clearResult()
			s.auditDelivery(pr, i, d, "checks", attemptWaiting, "托管 CI 进行中，合入等待检查结果："+Safe(writeErr))
			// The user-facing wait reason names the checks still owed in
			// Chinese; the internal English verdict stays in the audit trail.
			waitReason := Safe(writeErr)
			var ciWait interface{ CIWaitText() string }
			if errors.As(writeErr, &ciWait) {
				waitReason = ciWait.CIWaitText()
			}
			// The pending checks hold the lane position: later candidates
			// must not merge ahead of this one. The wait is persisted so
			// the gate is re-read on the backoff schedule, not hammered on
			// every claim pass.
			if e := s.laneEnsureSeq(ctx, pr, d); e != nil {
				return false, e
			}
			if d.Lane == nil {
				d.Lane = &laneSlot{Stage: laneChecks, Issue: i.ID, Note: "等待托管 CI 结果。"}
			}
			// The CI verdict was served before the adapter issued a merge: the
			// failure proves no merge was written, so the wait carries the
			// proof that lets the due pass re-drive land.
			return false, s.armCIWait(ctx, pr, i, d, waitReason)
		} else if ci.CIState() == "failed" {
			if isMergeStateRefusal(writeErr) {
				// A draft or a conflicting merge state is the repository's
				// own explicit refusal: a plain, visible return that never
				// spends the CI-fix budget and never reads a diagnosis. The
				// user line names the Chinese stage, cause and action; the
				// bounded English verdict stays as the diagnosis (#663).
				refusal := "托管门禁拒绝合入：" + mergeRefusalText(writeErr) + "（诊断：" + Safe(writeErr) + "）"
				if x.Queue != nil {
					if paused, err := s.queueCharge(ctx, pr, i, d, Safe(writeErr), x.PR.Base); err != nil || paused {
						return false, err
					}
					return false, s.queueWithdraw(ctx, pr, i, d, refusal)
				}
				return false, s.returnToLead(ctx, pr, i, d, refusal)
			}
			// The diagnosis reads what the failed checks left behind — bound
			// to the exact candidate, bounded and redacted — before the
			// round returns to the Lead with its own independent fix budget.
			// Every failed job the gate judged fills a failed or partial
			// diagnosis, deduplicated. Only the CI-fix counter applies.
			diag := s.ciDiag(ctx, h, x, failedJobsFromErr(writeErr), Safe(writeErr))
			// The failed verdict keeps its own structured evidence — run
			// identity, pinned links, bounded logs — bound to this exact
			// candidate in the event history, where later rounds cannot
			// overwrite it.
			s.auditDeliveryCI(pr, i, d, "checks", attemptFailed, "托管 CI 失败："+Safe(writeErr)+" 失败作业: "+failedJobs(diag), diag)
			return false, s.returnCIFailed(ctx, pr, i, d, diag, Safe(writeErr))
		}
	}
	// A canceled context (#1133) is a transport or shutdown interruption,
	// never a remote verdict: with no write attempted it joins the typed
	// transient pre-write recovery below, and the persisted restore runs
	// on a bounded live context so the dead one cannot forge a receipt. A
	// failed context with a nil write error is the opposite — the adapter
	// completed the write and returned success — so it is never pre-write
	// evidence; the confirmation read below settles it.
	canceled := writeErr != nil && (errors.Is(writeErr, context.Canceled) || ctx.Err() != nil)
	pctx, pcancel := liveCancelCtx(ctx)
	defer pcancel()
	if !p.WriteWasAttempted(writeErr) && (p.IsTransient(writeErr) || canceled) {
		// A typed transient failure of the merge gate's own reads proves no
		// write was issued — a rate limit while reading the PR state must
		// never read as a merge that was called. The pre-merge state is
		// restored exactly and the delivery chain enters the persisted
		// auto-wait; the due pass re-drives land, whose reads re-verify
		// everything before any write. A wait of the same interrupted stage
		// keeps its accumulated count — a chain never restarts at one
		// because the pass that re-drove it failed again; a genuinely new
		// stage arms a fresh chain inside armWait.
		x.Pending = pendingBefore
		if pendingBefore == "merge" {
			// The only land call whose pending is already "merge" is the resumed
			// pre-merge breakpoint (#688): the write boundary above had cleared the
			// marker, but this failure proves the merge was never issued, so the
			// breakpoint identity goes back with the pending. recover then
			// re-drives land on the due pass — under the same backoff and with
			// land's full gate revalidation — instead of reading the record as an
			// issued merge whose receipt is unconfirmed, and a spent window or a
			// later refusal still leaves an explicit resume that continues the
			// merge: the approved candidate is never stranded.
			x.PreMerge = true
		}
		s.auditWriteRefused(pr, i, d, waitKind(pendingBefore), Safe(writeErr))
		d.clearResult()
		switch pendingBefore {
		case "":
			d.Hold = "approval"
		case "checks":
			d.Hold = "blocked"
		default:
			d.Hold = "queue"
		}
		return false, s.armWait(pctx, pr, i, d, waitKind(pendingBefore), Safe(writeErr), proofPreWrite)
	}
	// The post-write confirmation read (#1133) never reuses a canceled
	// context: a dead ctx would turn even a successful merge into a forged
	// "github lookup pr: context canceled" unknown receipt. A canceled
	// caller confirms through one bounded live read; a shutdown that
	// cancels this very read mid-flight (the adapter now surfaces it as a
	// typed cancellation) joins the same lost-read recovery as a transient
	// below — never a second merge write, never a forged unknown receipt.
	lctx, lcancel := liveCancelCtx(ctx)
	defer lcancel()
	actual, e = h.Lookup(lctx, i.ID, x.PR.Branch)
	if p.IsTransient(e) || errors.Is(e, context.Canceled) {
		// The merge was issued; only its confirmation read is lost. The
		// pending receipt stays and the backoff gates the re-read — the due
		// reconciliation completes the delivery by reading, never a second
		// merge. The persistence runs on a bounded live context so the
		// retryable state survives even a shutdown-induced cancellation.
		wctx, wcancel := liveCancelCtx(lctx)
		defer wcancel()
		s.auditWriteUnconfirmed(pr, i, d, "merge", Safe(e))
		return false, s.armWait(wctx, pr, i, d, "merge", Safe(e), proofWritten)
	}
	if e != nil || !actual.Merged || actual.ID != x.PR.ID || actual.Head != x.PR.Head {
		return false, s.uncertain(pr, i, d, errors.Join(writeErr, e, errors.New("merge not confirmed")))
	}
	return true, nil
}

// landRead handles one read failure of the merge chain's own verification:
// a typed transient cause arms the persisted backoff of the interrupted
// stage, and a deterministic refusal surfaces with its real cause while
// releasing the lane position — never masked by a spent wait, never
// holding the queue head.
func (s *Server) landRead(ctx context.Context, pr p.Project, i p.Issue, d *decision, err error) error {
	// A canceled context (#1133) is a lost poll or a shutdown, not a
	// remote refusal: like a typed transient it arms the persisted backoff
	// of the interrupted stage — never a needs_input manual hold. The
	// persistence runs on a bounded live context so the record durably
	// keeps its retryable pre-write state.
	if p.IsTransient(err) || errors.Is(err, context.Canceled) {
		wctx, wcancel := liveCancelCtx(ctx)
		defer wcancel()
		return s.armWait(wctx, pr, i, d, waitKind(d.Delivery.Pending), Safe(err), proofUnknown)
	}
	laneClear(d)
	d.Wait = nil
	if d.Delivery.Authorized && !d.Delivery.PR.Merged {
		// Every landRead cause is a failure of the merge chain's own reads
		// before any merge write was issued (#688): keep the breakpoint so
		// a human resume can continue the merge instead of re-running the
		// whole round. land re-verifies candidate, review, approval,
		// baseline and requirement version before any write.
		d.Delivery.Pending = "merge"
		d.Delivery.PreMerge = true
	} else {
		d.Delivery.Pending = ""
	}
	d.Hold = "needs_input"
	d.Detail = "merge: " + Safe(err)
	d.clearResult()
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	if e := d.save(ctx, pr, i.ID); e != nil {
		return errors.Join(e, err)
	}
	return fmt.Errorf("merge: %w", err)
}
func (s *Server) afterMerge(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	h := s.hosts[pr.Name]
	x := d.Delivery
	x.PR.Merged = true
	// The merge is settled: a stale pre-write breakpoint marker must not
	// survive the transition into the post-merge chain, and an earlier
	// uncertain merge receipt is resolved (a close receipt is a new state).
	x.PreMerge = false
	x.clearUncertain()
	s.auditConfirmed(pr, i, d, "merge", "合入已确认：PR "+x.PR.ID+"（head "+x.PR.Head+"）已进入 "+x.PR.Base)
	// The merge write is confirmed here: a pre-merge chain the wait still
	// carries — hosted checks, publish, review — is genuinely over, so the
	// post-merge stage's own failures open a fresh segment instead of
	// inheriting its spent budget. A merge-stage chain continues: its
	// post-merge reads are the same interrupted stage.
	if d.Wait != nil && d.Wait.Kind != "merge" && d.Wait.Kind != "close" {
		d.Wait.Progress = true
	}
	// A confirmed merge clears both queue failures and CI fixes.
	// The wait chain — if one is still armed from the merge stage's lost
	// reads — keeps accumulating through the post-merge reads: a fresh
	// failure of the same stage counts, it never restarts at one. The
	// chain ends when the delivery does.
	d.resetQueueFailures()
	d.CIFixes = 0
	if d.Partial != "" {
		laneClear(d)
		d.Hold = "paused"
		d.clearResult()
		d.Detail = "Partial delivery: " + d.Partial
		x.Pending = ""
		d.Wait = nil
		s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
		if e := d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		// A partial receipt keeps the issue open: only progress already
		// contained in the merged formal head is retired; progress still
		// holding unreceived work stays for the resumed claim.
		s.retireDeliveredProgress(ctx, pr, i.ID, x.PR.Head, false)
		return nil
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		if p.IsTransient(e) || errors.Is(e, context.Canceled) {
			// The post-merge read is lost, not the merge — to a transient
			// cause or to a shutdown canceling the very read (#1133): the
			// backoff gates the re-read, which decides the close below by
			// reading. The decision keeps its needs_input marker beneath
			// the automatic wait line, so no human question is
			// manufactured. The persistence survives the cancellation on a
			// bounded live context.
			wctx, wcancel := liveCancelCtx(ctx)
			defer wcancel()
			return s.armWait(wctx, pr, i, d, waitKind(x.Pending), Safe(e), proofUnknown)
		}
		return s.uncertain(pr, i, d, e)
	}
	if !fresh.Closed {
		if x.Pending == "close" {
			// The close was already issued and this very read contradicts it:
			// never a second close. The contradicting observation holds for
			// the human with the bounded cause.
			return s.uncertain(pr, i, d, errors.New("close receipt unconfirmed: the issue is still open"))
		}
		if digest(fresh) != x.Review.Digest {
			return s.uncertain(pr, i, d, errors.New("issue changed after merge"))
		}
		x.Pending = "close"
		if e = d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		s.auditOpen(pr, i, d, "close", "关闭工单 #"+i.ID+"，回执待核对")
		writeErr := h.Close(ctx, i.ID)
		actual, readErr := h.Get(ctx, i.ID)
		if readErr != nil {
			if p.IsTransient(readErr) || errors.Is(readErr, context.Canceled) {
				// The close was issued; only its confirmation read is lost —
				// to a transient cause or to a shutdown canceling the very
				// read (#1133). The backoff gates the re-read — never a
				// second close. The lane position stays until the closure
				// confirms, so the record keeps reconciling through the lane
				// head even when the closed issue has left the host's issue
				// list. A reconciliation that later reads the issue still
				// open confirms the ambiguity the existing manual handling
				// already owns; a retry never writes blindly.
				wctx, wcancel := liveCancelCtx(ctx)
				defer wcancel()
				s.auditWriteUnconfirmed(pr, i, d, "close", Safe(readErr))
				return s.armWait(wctx, pr, i, d, "close", Safe(readErr), proofUnknown)
			}
			return s.uncertain(pr, i, d, errors.Join(writeErr, readErr, errors.New("issue closure not confirmed")))
		}
		if !actual.Closed {
			return s.uncertain(pr, i, d, errors.Join(writeErr, errors.New("issue closure not confirmed")))
		}
		s.auditConfirmed(pr, i, d, "close", "工单已关闭")
	} else if x.Pending == "close" {
		// The close write was issued earlier and its receipt was lost (or
		// its process died before confirmation); this fresh platform read
		// confirms it. Supplement the confirmed audit fact under the same
		// request identity — never a second close write, and a replay of the
		// same fact dedupes on its deterministic event ID.
		s.auditConfirmed(pr, i, d, "close", "工单已关闭")
	}
	// The delivery is complete: the lane position releases only now, the
	// wait chain ended with it, and the receipts carry no pending marker.
	laneClear(d)
	d.Hold = "closed"
	d.clearResult()
	d.Detail = x.Summary
	x.Pending = ""
	x.clearUncertain()
	d.Wait = nil
	// The completion time is persisted atomically with the terminal save
	// itself: the audit event below is recorded before the save, so a save
	// that fails and recovers later could otherwise retain only an earlier
	// audit observation. The saved time is the one this contract reads for
	// future deliveries; the audit event remains the verifiable evidence
	// for records saved before the field existed.
	x.CompletedAt = s.now().UTC()
	s.auditConfirmed(pr, i, d, "deliver", "交付完成：PR "+x.PR.ID+" 已合入 "+s.projects[pr.Name].Base+"，工单已关闭。"+x.Summary)
	// The completion notice is owed only when no live claim will announce
	// the finish through its own release — the asynchronous merge that a
	// wait re-drive or the merge queue completes without a Team lease. The
	// stable notification identifier persists with the terminal decision
	// itself, before any announcement: the crash window between the save
	// and the emission re-announces under the same id instead of losing
	// the notice, and receivers dedupe on it.
	if key, _ := s.ownedLease(pr.Name, i.ID); key == "" && d.FinishNotice == "" {
		d.FinishNotice = hash(pr.Name+"/"+i.ID, "finish")
	}
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	// The approval receipt is handed off at the actual afterMerge transition
	// (#1106): the approve action and every lane, queue and resume path
	// converge here, so the receipt goes out exactly once under its stable
	// identifier at the moment the merge, the closure and the read-back are
	// all proved — after the terminal save, so the card update the receipt
	// triggers reads the settled terminal state, never a mid-transition
	// one. A crash between the save and the emission (or the converging
	// save below) leaves the identifier armed beside the durable
	// TerminalReceipt marker: the recovery announces it once more under the
	// same id — the channels dedupe it, never the human. The transition
	// save clears the unsettled approval notice atomically, and the receipt
	// identifier and its marker clear only once every channel callback has
	// returned (#624 ack pattern), so no scan or restart ever finds a
	// converged record that still owes a receipt: anything persisted in the
	// terminal shape without the marker
	// is pre-#1106 residue, and it converges silently (#1106 acceptance:
	// zero receipt emits from a persisted closed record with nothing
	// pending and no owed notice, even on the first scan).
	receipt := x.ApprovalMessage
	if receipt != "" {
		x.TerminalReceipt = true
	}
	// The approval notice (#783) is obsolete at the terminal transition
	// itself, regardless of the receipt identifier: an approval that went
	// out on an empty RequestID, a settle callback that never confirmed, or
	// an identifier still armed from the approval hold must never keep the
	// settled record in the scan or replay a reminder for a merged
	// candidate. Clearing it inside the terminal save makes the convergence
	// atomic with the transition — no scan or restart ever observes a
	// terminal record that still owes an approval reminder.
	d.ApprovalNotice = ""
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	// The real terminal time is recorded only here, after the merge, the
	// issue closure and the decision save have all verified — never from
	// the release of a lease alone. An approval, an asynchronous pending
	// receipt recovery and a reconciliation of a pre-close issue copy all
	// converge on this path, so every real closure marks the same way.
	s.markIssueEnd(pr.Name, i.ID, s.now())
	s.retireDeliveredProgress(ctx, pr, i.ID, x.PR.Head, true)
	// The terminal decision is durable: the issue's own local task branch is
	// reclaimed now — under the repository lock this delivery pass already
	// holds issue authority for — instead of waiting for the weekly round
	// (#1127). A failure here never touches the settled delivery: the branch
	// stays for maintenance and the cause is one bounded, redacted
	// diagnostic. When the closing lease is still live on this pass the
	// release that follows the durable close retries the cleanup.
	s.closeTaskBranch(ctx, pr, i.ID, *d)
	if receipt != "" {
		// The close was confirmed above; the item the receipt travels with
		// must render the settled terminal state, not the stale pre-close
		// issue copy the post-merge chain started from. The identifier and
		// the marker stay armed until the channel callbacks return — never
		// cleared at the in-memory enqueue (#1106).
		i.Closed = true
		if err := s.emitTerminalReceipt(ctx, pr, i, d, receipt); err != nil {
			return err
		}
	}
	// The completion notice replays while it stays owed (#624), independently
	// of the receipt: the receipt update edits the approval card, and the
	// notice gives the Web session — which never sees the receipt — the same
	// terminal fact, and the Feishu topic its explicit completion line.
	if d.FinishNotice != "" {
		if err := s.finishNotice(ctx, pr, i, d); err != nil {
			return err
		}
	}
	return nil
}

// finishNotice announces the terminal completion of a delivery that ended
// without a live Team claim: the wait re-drive or the merge queue merged
// the candidate and closed the issue while nobody held it, so the claim
// release's own finish line never runs. The notice carries the delivered
// PR and the merged target branch and goes out under the persisted stable
// identifier the terminal decision armed — the Web conversation dedupes on
// the identifier it stores with the message and the Feishu reply derives
// its dedup key from it, so a crash-window replay of the same identifier
// never doubles the notice.
//
// The identifier clears only after every registered channel callback has
// returned — not as soon as the in-memory queue accepted the callback. A
// process that dies while the callback is still queued or in flight leaves
// the identifier armed, so the restarted Server replays the same id and the
// receivers' persisted dedup suppresses any duplicate; the delivered state
// never moves. The wait is bounded to a short grace so a fast subscriber
// settles synchronously while a slow connector never holds the project lock
// over its network I/O; past the grace the clear is persisted asynchronously
// once the callback returns.
func (s *Server) finishNotice(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	notice := d.FinishNotice
	if notice == "" {
		return nil
	}
	key := pr.Name + "/" + i.ID
	s.finishMu.Lock()
	if s.finishPending == nil {
		s.finishPending = map[string]bool{}
	}
	if s.finishPending[key] {
		s.finishMu.Unlock()
		return nil
	}
	s.finishPending[key] = true
	s.notifyBackgroundChanged()
	s.finishMu.Unlock()
	unmark := func() {
		s.finishMu.Lock()
		delete(s.finishPending, key)
		s.finishMu.Unlock()
		s.notifyBackgroundChanged()
	}

	it := s.item(pr.Name, i, *d)
	// The delivery audit ties the notice emission to the stable request id
	// the decision persists: a replay under the same id never records twice,
	// and a deferred or lost delivery keeps its unconfirmed attempt visible.
	notifyD := *d
	s.auditDelivery(pr, i, &notifyD, "notify", attemptOpen, "完成通知发出（请求 "+notice+"）：工单已交付关闭", notice)
	// The terminal progress card goes out over the ordinary progress route:
	// the closed status renders the card's completion state (Terminal), and
	// the session notice below carries the merged branch and the PR.
	s.progressChanged(pr.Name, i, false)
	branch := s.projects[pr.Name].Base
	prRef := ""
	if it.PR.ID != "" {
		prRef = "PR " + it.PR.ID + " "
	}
	dones, deferred := s.emitAck(it, p.Comment{Role: "server", RequestID: notice,
		Text: "本次执行结束：#" + i.ID + " 的改动（" + prRef + "已合入 " + branch + "）已交付，任务关闭。",
		At:   s.now().UTC()})
	if len(dones) == 0 {
		unmark()
		s.auditDelivery(pr, i, d, "notify", attemptNoted, "完成通知无已注册接收方（请求 "+notice+"）", notice)
		d.FinishNotice = ""
		return d.save(ctx, pr, i.ID)
	}
	all := make(chan struct{})
	go func() {
		defer close(all)
		for _, done := range dones {
			if done != nil {
				<-done
			}
		}
	}()
	if !deferred {
		// A fast in-process subscriber (tests, local sinks) usually settles
		// inside the grace, so the persisted identifier clears before the
		// pass returns. A deferred connector never waits here: its network
		// callback runs outside the project lock and settles asynchronously.
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-all:
			defer unmark()
			if d.FinishNotice != notice {
				return nil
			}
			// The callback's return proves only that the subscriber's handler
			// finished — never that the send reached the platform. The record
			// states exactly that; the platform's accept, refusal or unknown
			// receipt lives in the channel's own audit under the same request
			// id, never as a confirmed delivery here.
			s.auditDelivery(pr, i, d, "notify", attemptNoted, "完成通知回调结束（请求 "+notice+"）：平台受理以渠道审计为准", notice)
			d.FinishNotice = ""
			return d.save(ctx, pr, i.ID)
		case <-timer.C:
		}
	}
	go func() {
		<-all
		// The clear carries its own bounded context: the goroutine outlives
		// the delivery pass, so the pass's ctx no longer applies, and the
		// lock wait, decision read and save must never hang forever on a
		// contended issue lock or a wedged record write.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s.clearFinishNotice(ctx, pr.Name, i.ID, notice, key, unmark)
	}()
	return nil
}

// clearFinishNotice settles the owed identifier once the asynchronous channel
// callbacks have returned: the notice is no longer only sitting in an in-memory
// queue, so a crash from here replays nothing. It runs under the issue-keyed
// lock — other issues of the project keep writing independently, while legacy
// project-lock holders still exclude it through the shared compatibility
// gate. It reads the current decision and clears only the exact identifier it
// observed, so a late callback from an older round never clears a newer
// notice, and a concurrent state change is never overwritten. A canceled or
// expired context releases the pending marker and leaves the owed identifier
// armed for the next replay, never a half-written record.
func (s *Server) clearFinishNotice(ctx context.Context, project, issue, notice, key string, unmark func()) {
	defer unmark()
	unlock, err := s.lockIssue(ctx, project, issue)
	if err != nil {
		slog.Error("lock issue to clear finish notice", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	defer unlock()
	pr := s.projects[project]
	d, err := readDecision(ctx, pr, issue)
	if err != nil {
		slog.Error("read decision to clear finish notice", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	if d.FinishNotice != notice {
		return
	}
	// The callback's return proves only that the subscriber's handler
	// finished — never that the send reached the platform; the platform
	// receipt lives in the channel's own audit under the same request id.
	notifyD := d
	s.auditDelivery(pr, p.Issue{ID: issue}, &notifyD, "notify", attemptNoted, "完成通知回调结束（请求 "+notice+"）：平台受理以渠道审计为准", notice)
	d.FinishNotice = ""
	if err := d.save(ctx, pr, issue); err != nil {
		slog.Error("clear finish notice", "project", project, "issue", issue, "err", Safe(err))
	}
}

// preMergeHold reports whether the decision rests on the pre-merge
// breakpoint (#688): an approved, unmerged candidate stopped by a
// pre-merge external step with no merge write issued. This is a human
// pause: it holds on its own persisted state — independent of any
// residual Wait record — and stays inert across background scans,
// reads, backoff and restart until an explicit resume lifts the hold.
func preMergeHold(d *decision) bool {
	x := d.Delivery
	return d.Hold == "needs_input" && x != nil && x.PreMerge &&
		x.Pending == "merge" && x.Authorized && !x.PR.Merged
}

// Only move past a pending write when the provider confirms its effect.
// An ambiguous response never results in a second blind write. A read that
// succeeds but names another candidate — or a PR closed externally — is a
// known change, never a transient error: the round returns to the Lead
// with a bounded, queryable cause and releases its lane position, so a
// dead PR can never hold the queue forever or provoke a repeated write.
func (s *Server) recover(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	if x.Pending == "close" && x.PR.ID == "" && x.PR.Head == "" && !x.PR.Merged {
		return s.confirmUnchanged(ctx, pr, i, d)
	}
	if preMergeHold(d) {
		// The pre-merge breakpoint holds for its human (#688): no merge was
		// issued, so there is no receipt to reconcile and the pass never
		// re-drives a needs_input stop on its own — not through a residual
		// wait, not through a scan, not after a restart. The guard sits
		// before any external read: a lookup or reconciliation here could
		// arm a wait or return the round and silently release the human's
		// pause. Only the human's resume — which lifts the hold — moves
		// this record.
		return nil
	}
	uncertain := deliveryRequiresHuman(d)
	if uncertain {
		// Once a receipt is a human verification stop (#1117) it stays one:
		// reconciliation may still read remote facts to converge a landed
		// write, but it never re-arms an automatic wait or re-drives a write
		// behind the human. The marker is persisted with the next save.
		x.markUncertain()
	}
	// The reconciliation serves the interrupted step the chain is armed
	// for: a pending publish read is the publish stage's read, and a
	// resting approval re-checking its candidate continues the publish
	// stage it interrupted — never a relabeled stage that would route the
	// next due pass into the wrong recovery.
	stage := waitKind(x.Pending)
	if x.Pending == "" && d.Hold == "approval" && d.Wait != nil && d.Wait.Kind == "publish" {
		stage = "publish"
	}
	actual, e := s.hosts[pr.Name].Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		if p.IsTransient(e) || errors.Is(e, context.Canceled) {
			if uncertain {
				// The human already owns this unresolved receipt; a lost
				// re-read must not turn it into an automatic wait.
				return nil
			}
			// A lost reconciliation read — a transient cause or a shutdown
			// canceling the very read (#1133) — waits out the persisted
			// backoff instead of re-reading the remote on every claim
			// pass. The persistence survives the cancellation on a bounded
			// live context; the retry reads, it never re-writes.
			wctx, wcancel := liveCancelCtx(ctx)
			defer wcancel()
			return s.armWait(wctx, pr, i, d, stage, Safe(e), proofUnknown)
		}
		// A deterministic read refusal — an auth rejection, a gone record —
		// surfaces with its real cause and releases the position at once:
		// it never holds the queue head, and a stale wait never masks it.
		laneClear(d)
		d.Hold = "needs_input"
		d.Detail = p.Diagnostic(x.Pending + ": " + Safe(e))
		d.clearResult()
		d.Wait = nil
		if uncertain {
			x.markUncertain()
		}
		if saveErr := d.save(ctx, pr, i.ID); saveErr != nil {
			return errors.Join(saveErr, e)
		}
		return e
	}
	if x.Pending == "" && d.Hold == "approval" {
		if waiting(d, s.now()) {
			return nil
		}
		if d.Wait != nil && d.Wait.Kind == "publish" {
			// The one confirmed pre-write interruption: the armed wait of the
			// publish stage proves no write started, so the idempotent
			// publish path may re-drive — after its full revalidation. Any
			// other stale wait never re-publishes: a d.Wait alone proves
			// nothing about an unknown receipt.
			return s.republish(ctx, pr, i, d, actual)
		}
		// Everything else falls through to the identity and receipt checks
		// below: an external merge closes per the receipt rules, a tampered
		// candidate returns to the Lead, the resting manual gate rests —
		// never an automatic re-authorization — and the authorized crash
		// window re-drives land only after those checks passed.
	}
	if actual.ID == "" && x.Pending == "publish" {
		// The publish marker predates the write, so the outcome is unknown
		// and one empty lookup proves nothing — the host's list may omit
		// items. The receipt is never replayed: the pass re-reads on the
		// persisted backoff (#1100), and the budget spent it pauses for the
		// human with the host's own manual-open entry. The resume of that
		// pause is read-only — the recovery re-reads the remote, an appeared
		// PR confirms the receipt, a still-absent PR re-enters this same
		// bounded chain on a fresh budget. The system side never publishes
		// from this pause: the issue-keyed lookup cannot prove remote
		// absence, and a push could fast-forward a remote branch someone
		// reset to an ancestor — the human opens the PR on the host instead,
		// so the recovery never overwrites changed remote state and never
		// creates a duplicate beside a PR the filtered lookup missed.
		if waiting(d, s.now()) {
			return nil
		}
		if uncertain {
			// The human verification stop never falls back to the bounded
			// automatic chain behind the human; the receipt stays actionable.
			return nil
		}
		cause := publishReceiptUnconfirmed
		s.auditWriteUnconfirmed(pr, i, d, "publish", cause)
		return s.armWait(ctx, pr, i, d, "publish", cause, proofWritten)
	}
	if actual.ID == "" || actual.Head != x.PR.Head || (x.PR.ID != "" && x.PR.ID != actual.ID) {
		return s.changedCandidate(ctx, pr, i, d, actual)
	}
	if actual.Closed && !actual.Merged && x.Pending != "close" {
		return s.returnToLead(ctx, pr, i, d, "候选 PR 在交付确认期间被外部关闭，退回独立核对。")
	}
	if x.Pending == "" || x.Pending == "checks" || x.Pending == "merge" || x.Pending == "gate" {
		if reconciler, ok := s.hosts[pr.Name].(interface {
			ReconcileMerge(context.Context, string, p.PR) (p.PR, error)
		}); ok && !actual.Merged {
			actual, e = reconciler.ReconcileMerge(ctx, i.ID, x.PR)
			if e != nil {
				if p.IsTransient(e) || errors.Is(e, context.Canceled) {
					wctx, wcancel := liveCancelCtx(ctx)
					defer wcancel()
					return s.armWait(wctx, pr, i, d, stage, Safe(e), proofUnknown)
				}
				if x.PreMerge {
					// The resumed breakpoint's reconciliation read refused
					// deterministically (#688): the fresh bounded cause shows
					// and the breakpoint stays, so the human can resume again —
					// the failure proves no merge was issued.
					laneClear(d)
					d.Wait = nil
					d.Hold = "needs_input"
					d.Detail = "merge: " + Safe(e)
					d.clearResult()
					if saveErr := d.save(ctx, pr, i.ID); saveErr != nil {
						return errors.Join(saveErr, e)
					}
					return e
				}
				return e
			}
		}
		if actual.Merged && actual.ID == x.PR.ID && actual.Head == x.PR.Head {
			if !x.Authorized {
				x.Summary = "External merge: " + x.Summary
			}
			return s.afterMerge(ctx, pr, i, d)
		}
	}
	if !actual.Merged && !actual.Closed && (x.Pending == "" || x.Pending == "publish") {
		if digest(i) != x.Review.Digest {
			return s.returnToLead(ctx, pr, i, d, issueEdited)
		}
	}
	switch x.Pending {
	case "gate":
		if uncertain {
			// A human gate refusal rests until the human acts; a scan never
			// re-enters the automatic gate/approval chain behind it.
			return nil
		}
		if x.Policy != policy(pr) {
			return s.returnToLead(ctx, pr, i, d, deliveryRulesChanged)
		}
		// The pre-approval CI gate re-reads the verdict on its persisted
		// schedule; the pass, the failure and the stale-candidate exits all
		// live in the gate itself. A host that lost its CI gate between
		// restarts leaves the candidate at its approval hold.
		if v, ok := s.hosts[pr.Name].(p.CIVerdict); ok {
			return s.approvalGate(ctx, pr, i, d, v, true)
		}
		return s.awaitApproval(ctx, pr, i, d, true)
	case "checks":
		return s.land(ctx, pr, i, d, true)
	case "review":
		reader, ok := s.hosts[pr.Name].(interface {
			ReviewRecorded(context.Context, p.PR, p.Review) (bool, error)
		})
		if !ok {
			return errors.New("cannot verify pending review")
		}
		found, e := reader.ReviewRecorded(ctx, x.PR, x.Review)
		if e != nil {
			if p.IsTransient(e) || errors.Is(e, context.Canceled) {
				// A lost verification read says nothing about any write: the
				// chain waits on, keeping whatever proof it already carries.
				// A shutdown canceling the very read (#1133) joins it; the
				// persistence survives on a bounded live context.
				wctx, wcancel := liveCancelCtx(ctx)
				defer wcancel()
				return s.armWait(wctx, pr, i, d, "review", Safe(e), proofUnknown)
			}
			return e
		}
		if !found {
			if d.Wait != nil && d.Wait.Kind == "review" && d.Wait.Rewrite {
				// Keep the pre-write proof through review's identity and
				// target reads. It clears and saves the proof before writing.
				return s.review(ctx, pr, i, d, actual, true)
			}
			if d.Wait != nil && d.Wait.Kind == "review" {
				// The write's outcome is unknown and one empty read proves
				// nothing — the host may lag or have dropped the record. The
				// chain keeps reconciling read-only on its schedule; past
				// the window it pauses for a human with the receipt kept.
				return s.armWait(ctx, pr, i, d, "review", "review receipt unconfirmed: the recorded review is not visible", proofUnknown)
			}
			return errors.New("pending review: confirmation missing")
		}
		// The platform read verified the one review write whose receipt was
		// lost (or whose process died before confirmation). Supplement the
		// confirmed audit fact under the same request identity; the event ID
		// is deterministic, so a replay dedupes and the review is never
		// written again.
		s.auditConfirmed(pr, i, d, "review", "审查记录已写入 PR "+x.PR.ID)
		return s.afterReview(ctx, pr, i, d, true)
	case "publish":
		return s.review(ctx, pr, i, d, actual, true)
	case "lane":
		if actual.Merged {
			// A parked candidate whose PR the remote already merged. Like
			// the checks pending, the external merge counts only when the
			// remote truth names the exact recorded PR — ID, branch and
			// head. The verified fact completes the delivery; anything else
			// returns the round and releases its lane position, so an
			// unknown external state can never hold the queue forever.
			if x.PR.ID != "" && actual.ID == x.PR.ID && actual.Branch == x.PR.Branch && actual.Head == x.PR.Head {
				return s.laneResolveDelivered(ctx, pr, i, d, actual)
			}
			cause := p.Diagnostic(fmt.Sprintf("merged PR id %s branch %s head %s", actual.ID, actual.Branch, actual.Head))
			return s.returnToLead(ctx, pr, i, d, "候选 PR 已在外部以其他身份合入（"+cause+"），退回独立核对。")
		}
		// A parked candidate whose merge turn has come: land re-validates
		// everything before one write. No write is in flight for this
		// pending, so re-driving it never repeats a merge.
		return s.land(ctx, pr, i, d, true)
	case "merge", "close":
		if actual.ID == x.PR.ID && actual.Merged {
			if x.Pending == "close" && !i.Closed {
				// The close was issued once and is never issued again. A
				// fresh read decides: closed completes the delivery, an
				// issue still open after the issued close is the explicit
				// human case, and a transient read waits out the backoff.
				fresh, e := s.hosts[pr.Name].Get(ctx, i.ID)
				if e != nil {
					if p.IsTransient(e) {
						return s.armWait(ctx, pr, i, d, "close", Safe(e), proofUnknown)
					}
					return e
				}
				if !fresh.Closed {
					return s.uncertain(pr, i, d, errors.New("close receipt unconfirmed: the issue is still open"))
				}
			}
			return s.afterMerge(ctx, pr, i, d)
		}
		if x.Pending == "merge" {
			if x.PreMerge {
				// The human resumed the pre-merge breakpoint (#688): the reads
				// above reconciled the remote truth read-only, so land
				// re-validates everything and continues the merge — never a
				// fresh Team round over the unchanged candidate. The marker
				// stays: land clears it only at its own write boundary, so a
				// transient preflight failure there keeps the pre-write
				// identity through the automatic backoff instead of leaving
				// a Pending="merge" record that reads as an issued merge.
				return s.land(ctx, pr, i, d, true)
			}
			// The merge receipt is still unconfirmed: never a second blind
			// write. The candidate leaves the queue — an unresolved receipt
			// must not hold later candidates back — while the delivery
			// record keeps the facts to reconcile under a bounded,
			// queryable diagnostic. Each claim re-reads the remote truth
			// once; a later confirmed merge completes this delivery.
			want := "merge receipt unconfirmed: " + p.Diagnostic(fmt.Sprintf("PR %s head %s merged=%v closed=%v", actual.ID, actual.Head, actual.Merged, actual.Closed))
			s.auditWriteUnconfirmed(pr, i, d, "merge", want)
			held := d.Lane != nil
			laneClear(d)
			if uncertain {
				// Keep the human verification diagnostic the notice named;
				// a normal unresolved scan only releases a stale lane slot.
				if held {
					return d.save(ctx, pr, i.ID)
				}
				return nil
			}
			if d.Detail != want || held {
				d.Detail = want
				return d.save(ctx, pr, i.ID)
			}
		}
	}
	if x.Pending == "" && x.Authorized && d.Hold == "approval" && !actual.Merged && !actual.Closed {
		// The crash window between the authorization save and the merge
		// write — the identity and receipt checks above passed, so land
		// re-validates everything in full before one write.
		return s.land(ctx, pr, i, d, true)
	}
	if x.Pending == "" && d.Hold == "approval" && !actual.Merged && !actual.Closed {
		if x.Policy != policy(pr) {
			return s.returnToLead(ctx, pr, i, d, deliveryRulesChanged)
		}
		// The reads confirmed the exact reviewed candidate still rests at
		// its human approval gate: a stale automatic wait must not keep
		// masking the approval the human still owes. It goes, and the gate
		// presents itself again — nothing here ever authorizes the merge.
		if d.Wait != nil {
			d.Wait = nil
			d.Detail = x.Summary
			return d.save(ctx, pr, i.ID)
		}
	}
	return nil
}

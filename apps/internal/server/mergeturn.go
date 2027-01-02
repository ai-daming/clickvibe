package server

// One bounded merge-lane step: dispatching the head candidate's mechanical
// re-verification, and accepting its result back into the normal publish,
// CI, approval and merge chain. Both run under the head issue's keyed
// write authority — the dispatch takes it nonblockingly in queueTurn, the
// Finish path holds it with the project merge guard — and never under the
// server-wide state: lanes of different projects never block each other's
// claims, heartbeats or deliveries, and a busy head yields its lane turn
// instead of blocking any other work.
//
// The acceptance side proves the synthesis itself: the result must echo the
// recorded review untouched, the synthesized commit must have exactly the
// current tip and the carried candidate as its two parents, and its tree
// delta must equal the carried candidate's own patch. The review is never
// rebound onto the synthesized commit — the delivery keeps the original
// round as its review, records the derivation in the queue trace, and the
// synthesized head is published and merged under its own exact identity.
// The task branch is moved by the Server alone, one compare-and-swap from
// the dispatched tip after every proof has passed.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// queueTurn advances one project's lane by at most one bounded step: it
// dispatches the head candidate's mechanical re-verification when the lane
// is free, reclaims a dead verify lease, or reconciles a published head.
// Self-locking: the lane is snapshotted outside any lock, the head's issue
// authority is taken nonblockingly, and the head position is re-read under
// that authority before any recheck or dispatch. A busy head — a Finish, a
// delivery or another writer holding the issue — is never bypassed: the
// lane's order forbids a later candidate from moving ahead of it, so the
// whole turn yields and the next poll retries. The turn holds exactly one
// issue's lock and never waits for another issue's; the network reads of
// the recheck run under the head's issue authority alone. The caller holds
// no lock.
func (s *Server) queueTurn(ctx context.Context, pr p.Project, queueOnly, expiredOnly bool) (res p.Job, err error) {
	lane, err := s.laneScan(ctx, pr)
	if err != nil || len(lane) == 0 {
		return p.Job{}, err
	}
	headID := lane[0].id
	unlock, ok := s.tryLockIssue(ctx, pr.Name, headID)
	if !ok {
		return p.Job{}, nil
	}
	defer unlock()
	// The snapshot predates the authority: the head may have cleared,
	// resolved or been overtaken by nothing — new positions only ever get
	// larger sequences — so re-read the lane and resume only when the
	// locked issue still heads it.
	lane, err = s.laneScan(ctx, pr)
	if err != nil {
		return p.Job{}, err
	}
	if len(lane) == 0 || lane[0].id != headID {
		return p.Job{}, nil
	}
	head := lane[0]
	if head.d.Delivery != nil {
		// Mixed claims leave this to claimProject so it can exclude the
		// resolved issue from selection and receipt recovery in that pass.
		if queueOnly && !expiredOnly {
			_, err := s.resolveHead(ctx, pr, head)
			return p.Job{}, err
		}
		return p.Job{}, nil
	}
	d := head.d
	expiredKey := s.expiredLeases(pr.Name)[head.id]
	if (expiredKey != "") != expiredOnly ||
		(expiredKey != "" && !s.retainedExpired(pr.Name, head.id, expiredKey)) {
		return p.Job{}, nil
	}
	if waiting(&d, s.now()) {
		// The lane's persisted backoff holds: the remote is not read again
		// before the wait is due, and later candidates keep their order
		// behind this position.
		return p.Job{}, nil
	}
	if explicitWaitSpent(&d, s.now()) {
		s.applyLeaseRunToDecision(&d, expiredKey, s.now())
		if err := s.pauseWait(ctx, pr, p.Issue{ID: head.id}, &d, d.Wait); err != nil {
			return p.Job{}, err
		}
		return p.Job{}, s.dropLease(expiredKey)
	}
	slot := head.d.Lane
	if slot.Stage == laneVerify && !expiredOnly {
		return s.queueReclaim(ctx, pr, head)
	}
	h := s.hosts[pr.Name]
	fresh, err := h.Get(ctx, head.id)
	if err != nil {
		if werr := s.laneTransient(ctx, pr, head.id, &d, err); werr != nil {
			return p.Job{}, werr
		}
		return p.Job{}, nil
	}
	defer s.progressOnSave(pr.Name, fresh, &d, d.revision)
	if !admits(pr, fresh) {
		// The following state transition (lane clear or withdrawal) saves
		// the decision; carry the expired round into that same save and
		// drop the lease once the transition has persisted it.
		s.applyLeaseRunToDecision(&d, expiredKey, s.now())
		defer func() {
			if dropErr := s.dropLease(expiredKey); dropErr != nil {
				err = errors.Join(err, dropErr)
			}
		}()
	}
	if fresh.Closed {
		laneClear(&d)
		return p.Job{}, d.save(ctx, pr, head.id)
	}
	// The acceptance basis is the exact version the review judged; an edited
	// issue invalidates the parked candidate outright.
	if digest(fresh) != slot.Digest {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, issueEdited)
	}
	if err := s.eligible(ctx, pr, fresh); err != nil {
		// A typed transient probe failure waits like every other read; a
		// deterministic refusal withdraws visibly.
		if p.IsTransient(err) {
			if werr := s.laneTransient(ctx, pr, head.id, &d, err); werr != nil {
				return p.Job{}, werr
			}
			return p.Job{}, nil
		}
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "项目准入已变化："+Safe(err))
	}
	// A pending body proposal leaves the acceptance basis undecided: the
	// round returns to the Lead instead of dispatching a synthesis the
	// proposal may invalidate.
	if d.Proposal != nil && (d.Proposal.Status == "applying" || liveProposal(&d, fresh)) {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "正文修改提案仍待确认，验收依据未定，候选退回独立处理。")
	}
	// One policy snapshot decides: any delivery-rule change while the
	// candidate waited — the checks, the spec requirement, the target, the
	// manual gate, the protected branches and paths — returns the candidate
	// to a real team round before any dispatch or publish.
	if policy(pr) != slot.Policy {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "项目交付规则已变更，候选脱离队列交回审查。")
	}
	// Human feedback that arrived while the candidate waited is unread: the
	// round returns to the Lead instead of the dispatch silently marking it
	// read. The platform's own notices are not feedback.
	comments, err := teamComments(ctx, h, fresh.ID, d)
	if err != nil {
		if werr := s.laneTransient(ctx, pr, head.id, &d, err); werr != nil {
			return p.Job{}, werr
		}
		return p.Job{}, nil
	}
	if p.FeedbackDigest(humanFeedback(comments)) != slot.FeedbackDigest {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, queueCommentArrived)
	}
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		if werr := s.laneTransient(ctx, pr, head.id, &d, err); werr != nil {
			return p.Job{}, werr
		}
		return p.Job{}, nil
	}
	tip, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+slot.Branch)
	if err != nil {
		return p.Job{}, err
	}
	if err := verifyObject(ctx, pr.Path, tip); err != nil {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选分支不存在或不可解析，无法继续队列合入。")
	}
	// The carried candidate's baseline must still descend from the reviewed
	// baseline and sit in the current target's history: a rewritten state
	// can never be integrated safely.
	if ok, err := isAncestorSHA(ctx, pr, slot.Review.Base, slot.Base); err != nil {
		return p.Job{}, err
	} else if !ok {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "重验基线偏离原始审查基线，退回独立处理。")
	}
	if ok, err := isAncestorSHA(ctx, pr, slot.Base, base); err != nil {
		return p.Job{}, err
	} else if !ok {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选基线已不在当前目标分支历史上，退回独立处理。")
	}
	// One bounded read decides how the remote PR truth resolves the head:
	// merged into the project's target, closed, moved, or standing — every
	// identity judged against the exact PriorPR snapshot the candidate
	// parked with, never against a live base or a moved tip.
	old, err := h.Lookup(ctx, head.id, slot.Branch)
	if err != nil {
		if werr := s.laneTransient(ctx, pr, head.id, &d, err); werr != nil {
			return p.Job{}, werr
		}
		return p.Job{}, nil
	}
	if old.Merged {
		// A claimed merge is a delivery only over the project's exact target
		// and the exact parked candidate: a PR merged into another branch,
		// or with any other head — including one that merely equals an
		// externally moved tip — never closes this candidate. The exact
		// candidate merged into the exact target is decisive, whoever holds
		// the PR record.
		inTarget := false
		if old.Base != "" {
			if old.Base == base {
				inTarget = true
			} else if ok, err := isAncestorSHA(ctx, pr, old.Base, base); err != nil {
				return p.Job{}, err
			} else {
				inTarget = ok
			}
		}
		if !inTarget {
			return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选 PR 的合入记录不指向当前目标分支，无法确认交付，退回独立核对。")
		}
		if old.Head != slot.Head {
			return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选 PR 在队列等待期间被外部以其他提交合入，退回独立核对。")
		}
		return p.Job{}, s.laneResolveDelivered(ctx, pr, fresh, &d, old)
	}
	// A candidate the target already contains was delivered externally;
	// without a merged PR record naming the exact candidate, the local tip
	// alone proves nothing.
	if contained, err := isAncestorSHA(ctx, pr, tip, base); err != nil {
		return p.Job{}, err
	} else if contained {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选分支虽已在目标分支中，但没有可核对的已合入 PR 记录，退回独立核对。")
	}
	// Below the merge resolution, the PR record itself is judged against
	// the exact PriorPR snapshot the candidate parked with: a PR that was
	// established or replaced while the candidate waited is external.
	if slot.PriorPR.ID == "" {
		if old.ID != "" {
			return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选 PR 在队列等待期间被外部建立，退回独立核对。")
		}
	} else if old.ID != slot.PriorPR.ID {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选 PR 在队列等待期间被外部替换，退回独立核对。")
	}
	if old.Closed {
		laneHandoff(&d, "队列等待期间候选 PR 已在外部关闭。")
		laneClear(&d)
		d.Delivery = nil
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is closed. Verify external delivery before continuing."
		return p.Job{}, d.save(ctx, pr, fresh.ID)
	}
	if old.ID != "" && old.Head != slot.PriorPR.Head && (slot.Dispatched || old.Head != slot.Head) {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选 PR 在队列等待期间被外部改动（head 已变化），退回独立处理。")
	}
	if tip != slot.Head {
		// An externally moved branch is an unknown state: the lane refuses
		// to synthesize over it and returns the round with its facts kept.
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "候选分支被外部改动，无法确认队列候选，退回独立处理。")
	}
	// A re-parked synthesis needs a newer target. Repeating it on the
	// same tip would only replace the PR head and restart its CI.
	if slot.Queue != nil && slot.Queue.SynthBase == base {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, "目标分支仍在上次合成的基线，停止重复合成，退回独立核对。")
	}
	// #557 scope guard, rooted at the exact baseline the review judged: a
	// baseline change touching the candidate's own patch is inside the
	// affected scope a mechanical pass cannot judge. The carried patch and
	// the reviewed-baseline range are well-defined without any merge-base.
	affected, err := laneAffectedScope(ctx, pr, slot.Review.Base, slot.Base, tip, base)
	if err != nil {
		return p.Job{}, err
	}
	if len(affected) > 0 {
		reason := "目标分支新改动触及本候选的受影响范围（" + strings.Join(affected, ", ") + "），需独立重审。"
		d.resetQueueFailures()
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, reason)
	}
	// The recorded review history still has to support this candidate: a
	// specialist scope, a pending delivery invitation, an open finding or a
	// design reset recorded after the approval superseded it, and a
	// synthesis may never inherit such a superseded judgment (#566).
	if err := laneReviewBasis(&d); err != nil {
		return p.Job{}, s.queueWithdraw(ctx, pr, fresh, &d, err.Error())
	}
	fresh.CreatedAt = fresh.CreatedAt.UTC()
	// The dispatch gate (#1022): the re-verification will run the checks on
	// the synthesized tree — the carried candidate merged onto the current
	// target — so its proved hard platform facts match the request's
	// declaration here, after the queue head, receipts, reviews, policy and
	// PR truth all stood. A refused dispatch parks the head exactly where
	// it was: no lease, no lane move, and the diagnostic lands on the
	// original issue for page review. The next request re-derives
	// everything, so a new machine or a moved target re-matches without any
	// stored state.
	job := p.Job{
		Claim: token(), Project: pr, Issue: fresh, Branch: slot.Branch, Base: base, Head: tip,
		Digest: slot.Digest, PriorPR: old,
		Queue: &p.QueueVerify{Review: slot.Review, Base: base, CandidateBase: slot.Base},
		Board: s.board,
	}
	// No identity snapshot here (#1086 follow-up): the queue re-verification
	// is a mechanical no-model job — team.QueueVerify integrates, proves and
	// re-checks without starting any Team — so a malformed identity catalog
	// must never hold up merge re-verification. The snapshot stays bound to
	// ordinary team-round claims in the claim path.
	// A real interruption of a dispatched verify job is settled before the
	// platform gate has any say: the expired lease's run folds into the
	// same transition, the interruption is charged exactly once, and a
	// lease that meanwhile got renewed or released stays untouched — the
	// dispatched job may still be running, like a reclaim would judge.
	// No revival can slip between this live check and the dispatch below:
	// a genuine tick that would bring an expired lease back takes the same
	// keyed issue lock this turn already holds, and a lease that is still
	// live renews without that lock but returned above — the bounded
	// synthesis and fact reads below stay inside the same authoritative
	// window without widening the race.
	if slot.Stage == laneVerify {
		// The claim writer synchronizes this liveness verdict with any
		// already-pending renewal on the expired claim: a lease renewing
		// right now is live and the turn yields.
		unlockLease := s.lockLeaseWrite(expiredKey)
		l, ok := s.leaseSnapshot(expiredKey)
		live := ok && !l.Released && s.now().Before(l.Until)
		unlockLease()
		if live {
			return p.Job{}, nil
		}
		s.applyLeaseRunToDecision(&d, expiredKey, s.now())
		paused, err := s.queueCharge(ctx, pr, fresh, &d, "重验任务在 Runner 上中断，未能给出结果。", "")
		if err != nil || paused {
			if paused && err == nil {
				err = s.dropLease(expiredKey)
			}
			return p.Job{}, err
		}
	}
	plat, declared := claimPlatformOf(ctx)
	runner, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	obs := claimObservationOf(ctx)
	reason := s.taskServicesDispatchBlock(ctx, pr)
	if reason == "" {
		reason = platformDispatchBlock(s.claimEnvironment(ctx, pr, head.id, base, tip, true), plat, declared)
	}
	if reason != "" {
		if slot.Stage == laneVerify {
			// The interrupted round was already charged above; persist that
			// transition exactly once, in place, before the platform block
			// parks the head: the slot releases its dead claim back to the
			// waiting lane and the expired lease is dropped with it. The
			// block itself counts no failure and moves nothing.
			d.Lane.Stage, d.Lane.Claim = laneWait, ""
			d.Hold = "queue"
			d.clearResult()
			d.Detail = "已进入合并队列：" + d.Lane.Note
			if err := d.save(ctx, pr, head.id); err != nil {
				return p.Job{}, err
			}
			if err := s.dropLease(expiredKey); err != nil {
				return p.Job{}, err
			}
		}
		s.setWait(pr.Name, head.id, reason)
		return p.Job{}, nil
	}
	s.clearWait(pr.Name, head.id)
	// The environment-gap gate (#1025): a machine whose settled gap still
	// binds to this exact scope — unchanged dispatch baseline, candidate,
	// check configuration and relevant observed environment — is skipped:
	// the lane does not re-dispatch the same incompatible machine. A
	// different machine, a moved target, a changed candidate or check
	// configuration, or a changed relevant observation re-runs the normal
	// formal verification. The gate only postpones a re-claim; every
	// receipt, review and policy reconciliation above already ran, and the
	// failure count still bounds the wait at the pause threshold.
	if reason := envGapDispatchBlock(slot.EnvGaps, pr, base, tip, runner.id, obs); reason != "" {
		if slot.Stage == laneVerify {
			// The interrupted round was already charged above: release the
			// dead claim back to the waiting lane and drop its lease, exactly
			// like the platform block parks the head.
			d.Lane.Stage, d.Lane.Claim = laneWait, ""
			d.Hold = "queue"
			d.clearResult()
			d.Detail = "已进入合并队列：" + d.Lane.Note
			if err := d.save(ctx, pr, head.id); err != nil {
				return p.Job{}, err
			}
			if err := s.dropLease(expiredKey); err != nil {
				return p.Job{}, err
			}
		}
		s.setWait(pr.Name, head.id, reason)
		return p.Job{}, nil
	}
	previous := *slot
	d.Lane.Stage, d.Lane.Claim = laneVerify, job.Claim
	d.Lane.PriorPR, d.Lane.Dispatched = old, true
	if err := d.save(ctx, pr, head.id); err != nil {
		return p.Job{}, err
	}
	if err := s.admitClaim(ctx, job); err != nil {
		*d.Lane = previous
		return p.Job{}, errors.Join(err, d.save(context.WithoutCancel(ctx), pr, head.id))
	}
	return job, nil
}

// laneReviewBasis re-runs the shared readiness rule over the recorded
// history for the exact round the slot stands on: the history's standing
// conclusion must be this very approval. A round whose formal support
// includes a settled design reset or a formal specialist scope carries
// judgments bound to the exact candidate, baseline and issue version they
// judged — a mechanical synthesis can neither re-settle a reset nor
// re-approve a scope, so such rounds return to a real review. Missing
// support is a conservative return, never a merge.
func laneReviewBasis(d *decision) error {
	slot := d.Lane
	if slot == nil || slot.Review.Decision != "approve" {
		return errors.New("队列候选缺少可核对的审批依据，退回独立审查。")
	}
	rec, reasons := p.DeliveryReadiness(d.Rounds, slot.Review.Head, slot.Review.Base, slot.Review.Digest)
	if len(reasons) > 0 {
		return errors.New("队列候选的审批依据已被审查历史取代，退回独立审查：" + Safe(errors.New(strings.Join(reasons, "; "))))
	}
	// The standing conclusion must be this very round: a numbered round is
	// identified by its program-assigned number, an older team's unnumbered
	// echo by the exact candidate, baseline and version it binds.
	if slot.Review.Round > 0 && !sameReview(rec, slot.Review) {
		return errors.New("队列候选的审批依据已被更新的正式审查结论取代，退回独立审查。")
	}
	if slot.Review.Round == 0 && (rec.Head != slot.Review.Head || rec.Base != slot.Review.Base || rec.Digest != slot.Review.Digest) {
		return errors.New("队列候选的审批依据已被更新的正式审查结论取代，退回独立审查。")
	}
	if laneCarriesFormalBasis(d.Rounds) {
		return errors.New("队列候选的审查依据包含设计重置解除或正式专项范围结论，其判断只绑定受审候选本身，机械合成无法继承，退回独立审查。")
	}
	return nil
}

// laneCarriesFormalBasis reports whether the recorded history contains a
// settled design reset or a formal specialist scope. Only the protocol's
// own records decide — a settlement is a formally settleable round stating
// a reset finding resolved or overturned, and a specialist scope is an
// invitation binding specialist assignments or a specialist conclusion; no
// prompt, no lexical parsing of scope text, no language special-cases.
func laneCarriesFormalBasis(rounds []p.Review) bool {
	for i := range rounds {
		r := rounds[i]
		if r.Kind == p.KindSpecialist {
			return true
		}
		if r.Decision == p.DecisionInvite {
			for _, a := range r.Assignments {
				if a.Kind == p.KindSpecialist && strings.TrimSpace(a.Scope) != "" {
					return true
				}
			}
			continue
		}
		if r.Decision == p.DecisionReset || r.Object != "" ||
			p.SettleResetRefusal(r.Kind, r.Object, r.Assigned, r.Scope) != "" {
			continue
		}
		for _, f := range r.Findings {
			if f.Severity == p.SeverityReset && (f.Status == p.StatusResolved || f.Status == p.StatusOverturned) {
				return true
			}
		}
	}
	return false
}

// queueReclaim handles a dispatched verify job whose lease died without a
// result. Each interruption counts as a failure. Below the limit the
// candidate can safely wait for a fresh dispatch because the Runner
// left the reviewed branch untouched.
// Called from queueTurn with the head issue's keyed lock held.
// The claim writer synchronizes the liveness verdict with any
// already-pending renewal on the dispatched claim: a lease renewing right
// now means the dispatched job is still running.
func (s *Server) queueReclaim(ctx context.Context, pr p.Project, head laneRef) (p.Job, error) {
	unlockLease := s.lockLeaseWrite(head.d.Lane.Claim)
	l, ok := s.leaseSnapshot(head.d.Lane.Claim)
	live := ok && !l.Released && s.now().Before(l.Until)
	unlockLease()
	if live {
		return p.Job{}, nil // the dispatched job is still running
	}
	d := head.d
	if ok {
		// The lease expired without a result: the interrupted verification
		// is charged only up to its own expiry line, into the same state
		// transition this reclaim saves below.
		applyLeaseRun(&d, &l, s.now())
	}
	i, err := s.hosts[pr.Name].Get(ctx, head.id)
	if err != nil {
		if p.IsTransient(err) {
			// A lost read never counts as a queue failure: the backoff gates
			// the reclaim until the remote answers again.
			return p.Job{}, s.armWait(ctx, pr, p.Issue{ID: head.id}, &d, "queue", Safe(err), proofUnknown)
		}
		return p.Job{}, err
	}
	defer s.progressOnSave(pr.Name, i, &d, d.revision)
	d.Lane.Stage, d.Lane.Claim = laneWait, ""
	paused, err := s.queueCharge(ctx, pr, i, &d, "重验任务在 Runner 上中断，未能给出结果。", "")
	if err != nil || paused {
		return p.Job{}, err
	}
	d.Hold = "queue"
	d.clearResult()
	d.Detail = "已进入合并队列：" + d.Lane.Note
	return p.Job{}, d.save(ctx, pr, head.id)
}

// queueWait hands a dispatched re-verification slot back to its parked
// wait after a typed transient read failure: the slot is reverted so the
// due pass re-dispatches the synthesis, and the persisted backoff gates
// it. A lost read leaves the failure streak unchanged.
// Caller holds the issue's keyed lock.
func (s *Server) queueWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, cause error) error {
	if slot := d.Lane; slot != nil {
		slot.Stage, slot.Claim = laneWait, ""
	}
	return s.armWait(ctx, pr, i, d, "queue", Safe(cause), proofUnknown)
}

// queueFinish processes a re-verification result. The claim is the lane's
// dispatched job; the Server validates the synthesized candidate against
// the lane position and the current remote truth before it re-enters the
// normal publish and merge chain. Nothing here wakes a model or reuses an
// approval. Caller holds the head issue's keyed lock, so a queue dispatch
// of the same issue cannot race the acceptance. The shared lane stays
// safe without the merge guard here: the head identity is bound to this
// claim, later positions only ever take larger sequences, and the
// lane-touching calls deeper in the chain (the parking and the landing)
// take the guard themselves.
func (s *Server) queueFinish(ctx context.Context, key string, r p.Result, incoming *candidateTransfer, candidate p.Project) error {
	j, err := s.current(key, true)
	if err != nil {
		return err
	}
	pr := j.Project
	qv := j.Queue
	// The lease's project snapshot is the dispatch-time configuration: the
	// rules the server holds right now decide what may publish. A project
	// dropped from the configuration leaves nothing to publish into, and a
	// policy that moved between dispatch and acceptance — with or without
	// a restart — is the same rule change the dispatch refuses.
	cur, ok := s.projects[pr.Name]
	if !ok {
		return fmt.Errorf("queue finish: project %s is no longer configured", pr.Name)
	}
	pr = cur
	h := s.hosts[pr.Name]
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		return err
	}
	var head *laneRef
	for k := range lane {
		if lane[k].id == j.Issue.ID && lane[k].d.Lane != nil && lane[k].d.Lane.Claim == key {
			head = &lane[k]
			break
		}
	}
	if head == nil {
		// The position was resolved under the running job (human cancel or
		// pause): the result must not resurrect it.
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			return err
		}
		return s.release(ctx, key, j.Issue, &d)
	}
	d := head.d
	slot := d.Lane
	i := j.Issue
	fresh, err := h.Get(ctx, i.ID)
	if err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, &d, err), s.release(ctx, key, i, &d))
		}
		return err
	}
	if policy(pr) != policy(j.Project) || policy(pr) != slot.Policy {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "项目交付规则已变更，候选脱离队列交回审查。"), s.release(ctx, key, fresh, &d))
	}
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, &d, err), s.release(ctx, key, i, &d))
		}
		return err
	}
	// A ready result that also carries an environment-gap report is a
	// mixed payload (#1025): the gap rides "wait" only, so it can never
	// buy or color an acceptance — the round settles conservatively like
	// any other non-ready result, and the report stays unproved there.
	if r.Status != "ready" || r.EnvMissing != nil {
		// A proved pre-start environment gap (#1025 wave 2) keeps the queue
		// head and its failure count instead of returning the round: the
		// missing tool is a fact about the machine, not a defect of the
		// synthesized candidate. Anything unproved — an absent report, an
		// invalid one, one that does not bind to this exact lease, check
		// configuration and independently reproduced synthesis tree — keeps
		// the conservative handling below: no model statement and no single
		// error code can buy an exemption, and old results without the
		// field settle exactly as before.
		if gap, proved := s.provedQueueEnvGap(ctx, pr, key, slot, j, r); proved {
			return s.queueEnvGapPark(ctx, pr, key, i, &d, base, gap, qv)
		}
		// A conflict, failed check or refused synthesis belongs to the
		// dispatch baseline. The Runner's diagnostic can contain secrets.
		cause := ""
		if strings.TrimSpace(r.Summary) != "" {
			cause = "队列重验失败：" + p.Diagnostic(r.Summary)
		} else {
			cause = "队列重验失败：未给出原因。"
		}
		if paused, err := s.queueCharge(ctx, pr, fresh, &d, cause, qv.Base); err != nil || paused {
			return errors.Join(err, s.release(ctx, key, fresh, &d))
		}
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, cause), s.release(ctx, key, fresh, &d))
	}
	// The target advanced while the checks ran: this synthesis is stale and
	// the candidate re-queues for a fresh one. The branch still holds the
	// exact reviewed candidate — the Runner moved nothing — so the
	// re-dispatch is safe and no state is fabricated or rebound. The check
	// comes before any acceptance, so a stale result is never judged
	// against a baseline it never ran on.
	if base != qv.Base {
		slot.Stage, slot.Claim = laneWait, ""
		d.resetQueueFailures()
		d.Hold = "queue"
		d.clearResult()
		d.Detail = "已进入合并队列：重验期间目标分支再次推进，将重新合成。"
		s.applyLeaseRunToDecision(&d, key, s.now())
		if err := d.save(ctx, pr, i.ID); err != nil {
			return err
		}
		return s.release(ctx, key, fresh, &d)
	}
	// The result must echo the recorded review byte for byte. A rewritten
	// review would attribute a human judgment to a commit no human saw;
	// the synthesized head is bound by the proofs below instead.
	if r.Head == "" || !sameReview(slot.Review, r.Review) {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "队列重验结果与派发的重验不一致，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	// Provenance proof. The synthesized commit must have exactly the
	// current tip and the carried candidate as its two parents, and its
	// tree delta must equal the reviewed candidate's own patch — measured
	// from the original reviewed baseline to the original reviewed commit,
	// so a carried chain of earlier syntheses can never drift away from
	// what the reviewer judged. A clean git merge that still diverges —
	// renamed paths, line-level merges, deletions, directory conflicts —
	// is refused here; so is any replay on a rewritten baseline.
	parents, err := commitParents(ctx, candidate, r.Head)
	if err != nil {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "队列重验候选不可解析，退回独立处理："+Safe(err)), s.release(ctx, key, fresh, &d))
	}
	if len(parents) != 2 || parents[0] != base || parents[1] != slot.Head {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "队列合成提交的父提交与派发不符，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	reviewed, err := rawTreeDelta(ctx, pr, slot.Review.Base, slot.Review.Head)
	if err != nil {
		return err
	}
	synthed, err := rawTreeDelta(ctx, candidate, base, r.Head)
	if err != nil {
		return err
	}
	if reviewed != synthed {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "队列合成引入了候选补丁之外的树变更，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	// The candidate itself is re-judged against the platform's current
	// rules: eligibility may have moved while the checks ran. A typed
	// transient probe failure waits like every other read; a deterministic
	// refusal withdraws visibly.
	if err := s.eligible(ctx, pr, fresh); err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, &d, err), s.release(ctx, key, i, &d))
		}
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "项目准入已变化："+Safe(err)), s.release(ctx, key, fresh, &d))
	}
	if err := currentHead(ctx, pr, slot.Branch, slot.Head); err != nil {
		// The compare-and-swap precondition is gone: the branch was moved
		// externally while the job ran. Nothing is published over it.
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "任务分支在重验期间被外部改动，退回独立处理："+Safe(err)), s.release(ctx, key, fresh, &d))
	}
	if len(pr.Checks) > 0 && strings.TrimSpace(r.Evidence) == "" {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "队列重验缺少必跑检查证据，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	// The dispatch snapshot is the write's precondition. An unpublished
	// rework can be ahead of the remote PR, so only the observed PR head
	// can establish that it stood still while checks ran.
	actual, err := h.Lookup(ctx, i.ID, slot.Branch)
	if err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, &d, err), s.release(ctx, key, i, &d))
		}
		return err
	}
	if queuePRChanged(actual, j.PriorPR) {
		reason := "候选 PR 在重验期间被外部改动，退回独立核对。"
		if j.PriorPR.ID == "" && actual.ID != "" {
			reason = "候选 PR 在重验期间被外部建立，退回独立核对。"
		}
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, reason), s.release(ctx, key, fresh, &d))
	}
	// A late comment must never be silently overwritten: a candidate that
	// never saw it returns to the Lead with its facts kept. The parked
	// round's verified read state decides — not the dispatch job's copy.
	comments, err := teamComments(ctx, h, i.ID, d)
	if err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, &d, err), s.release(ctx, key, i, &d))
		}
		return err
	}
	if p.FeedbackDigest(humanFeedback(comments)) != slot.FeedbackDigest {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, queueCommentArrived), s.release(ctx, key, fresh, &d))
	}
	// A pending body proposal leaves the acceptance basis undecided: the
	// synthesis waits for its proposer instead of publishing over a basis
	// that may still change under it.
	if d.Proposal != nil && (d.Proposal.Status == "applying" || liveProposal(&d, fresh)) {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "正文修改提案仍待确认，验收依据未定，候选退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	// The acceptance basis is still the reviewed issue version.
	if digest(fresh) != slot.Digest {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, issueEdited), s.release(ctx, key, fresh, &d))
	}
	// The recorded review history must still support this round: a later
	// formal conclusion supersedes the approval the synthesis stands on,
	// and a synthesis may never inherit a superseded judgment (#566).
	if err := laneReviewBasis(&d); err != nil {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, err.Error()), s.release(ctx, key, fresh, &d))
	}
	// Apply the current human gate after proving an unchanged reviewed
	// patch on the new baseline. The staged repository can already read
	// the synthesized head and its parents before the pack is promoted.
	judgment := judgeHumanApproval(ctx, candidate, &d, base, r.Head, slot)
	spec := ""
	if d.Spec != "" && d.SpecDigest == slot.Digest {
		spec = d.Spec
	}
	// The recorded plan is part of the delivery contract: a project that
	// requires one cannot publish a synthesis without the plan bound to the
	// reviewed version, and a plan that meanwhile binds another version is
	// neither dropped nor silently rebound — the round returns.
	if pr.RequireSpec && strings.TrimSpace(spec) == "" {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "项目要求备案交付计划，队列候选缺少绑定受审版本的计划，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	if !pr.RequireSpec && d.Spec != "" && d.SpecDigest != slot.Digest {
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "备案计划已绑定其他工单版本，队列候选不得静默丢弃或重绑，退回独立处理。"), s.release(ctx, key, fresh, &d))
	}
	// The Server installs objects and advances the ref only once every
	// synthesis, review, policy and plan check has passed.
	if err := s.acceptTaskRef(ctx, key, pr, slot.Branch, r.Head, slot.Head, incoming); err != nil {
		if errors.Is(err, ErrStale) || incoming != nil {
			return err
		}
		return errors.Join(s.queueWithdraw(ctx, pr, fresh, &d, "任务分支在重验期间被外部改动，退回独立处理："+Safe(err)), s.release(ctx, key, fresh, &d))
	}
	s.retireDeliveredProgress(ctx, pr, i.ID, r.Head, false)
	x := &delivery{
		Issue:  i.ID,
		Policy: slot.Policy, Review: slot.Review,
		PR:       p.PR{Branch: slot.Branch, Head: r.Head, Base: base},
		PriorPR:  &j.PriorPR,
		Evidence: r.Evidence, Spec: spec, Summary: slot.Summary,
		Pending: "publish", Authorized: !judgment.NeedsApproval, Manual: judgment.NeedsApproval || judgment.Inherited != nil,
		Approval: judgment.Inherited, ApprovalReason: judgment.Reason,
		IssueTitle: slot.Title, IssueBody: slot.Body,
		FeedbackDigest: slot.FeedbackDigest,
	}
	// The derivation names the reviewed origin the chain stands on — through
	// earlier carried syntheses when this is a composite re-verification —
	// and the final synthesized commit the checks just re-ran on.
	origin, originBase := slot.Head, slot.Base
	if slot.Queue != nil {
		origin, originBase = slot.Queue.Origin, slot.Queue.OriginBase
	}
	x.Queue = &queueTrace{Origin: origin, OriginBase: originBase, Synth: r.Head, SynthBase: base}
	if inherited := judgment.Inherited; inherited != nil {
		// The chain carries the authoritative approval provenance — the
		// exact human-approved commit and its baseline — separately from
		// the model-review origin, so every further inherited synthesis
		// stays bound to the same single human decision.
		x.Queue.ApprovalHead, x.Queue.ApprovalBase = inherited.Head, inherited.Base
	}
	d.resetQueueFailures()
	d.Delivery = x
	if judgment.NeedsApproval {
		// The synthesized head waits for a fresh approval outside the lane:
		// a human gate never holds the position.
		laneClear(&d)
	}
	slot.Stage, slot.Claim = lanePublish, ""
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	s.auditApprovalJudgment(pr, fresh, &d, "queue", judgment)
	defer s.release(ctx, key, fresh, &d)
	// The same idempotent publish path the fresh delivery uses: its
	// pre-write waits, its receipt reads and its base-drift parking are
	// identical for a synthesized candidate, so no chain step is duplicated
	// and none is missed. The dispatch is a resumed round: its comments are
	// re-judged before the merge.
	return s.publishCandidate(ctx, pr, fresh, i, &d, true)
}

func queuePRChanged(actual, prior p.PR) bool {
	return actual.ID != prior.ID || actual.Merged || actual.Closed ||
		(prior.ID != "" && actual.Head != prior.Head)
}

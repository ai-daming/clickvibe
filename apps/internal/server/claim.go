package server

import (
	"context"
	"errors"
	"iter"
	"slices"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type claimProgressFormatKey struct{}

// Claim hands out at most one job per call. Lane steps come first — a
// parked head's mechanical re-verification dispatches before any team
// round — and the queue polling shares the claim cursor: the sweep starts
// where the last handed-out job left off and a dispatched lane step
// advances the turn, so a project whose lane continuously holds work
// cannot starve another project's lane or team round. After an ordinary
// team round that priority stands; after a served queue job, the very
// next pass instead walks the projects from the cursor once, checking
// each project's queue before its own ordinary round — a queue that
// re-parks while it runs must not re-preempt the ordinary work of the
// projects it only outranks until its next turn. No project lock guards
// the sweep: scanning reads decision snapshots, and every write — receipt
// recovery, wait arming and the final dispatch — takes the one issue's
// own keyed lock, so an issue busy in a delivery, another claim or an
// independent operation never blocks the rest of the pool.
func (s *Server) Claim(ctx context.Context) (p.Job, error) {
	return s.claim(ctx, p.ClaimAny)
}

func (s *Server) claim(ctx context.Context, op string) (job p.Job, err error) {
	if op != p.ClaimQueue {
		s.observePlatform(ctx)
	}
	// Cancellation can race the disk write, including a queue dispatch.
	defer func() {
		if cause := ctx.Err(); cause != nil {
			err = errors.Join(err, cause, s.discardClaim(job))
			job = p.Job{}
		}
	}()
	names := s.Projects()
	var failures error
	s.cursorMu.Lock()
	start, laneTurn := s.cursor, s.laneTurn
	s.cursorMu.Unlock()

	// Normally scan all queues before any teams. After a queue dispatch,
	// give each project its own queue-then-team turn. A restricted request
	// always needs just one pass, regardless of the previous dispatch.
	passes := []string{p.ClaimQueue, p.ClaimWork}
	if laneTurn || op != p.ClaimAny {
		passes = []string{op}
	}
	// Search the normal tier across the pool before taking any expired lease.
	fallback := map[string]bool{}
	resolved := map[string]map[string]bool{}
	for _, expiredOnly := range []bool{false, true} {
		for _, pass := range passes {
			for offset := range names {
				if err := ctx.Err(); err != nil {
					return p.Job{}, err
				}
				idx := (start + offset) % len(names)
				n := names[idx]
				if expiredOnly && !fallback[n] {
					continue
				}
				var j p.Job
				var e error
				if pass != p.ClaimWork {
					j, e = s.queueTurn(ctx, s.projects[n], op == p.ClaimQueue, expiredOnly)
				}
				if pass != p.ClaimQueue && j.Claim == "" {
					var workErr error
					if resolved[n] == nil {
						resolved[n] = map[string]bool{}
					}
					j, workErr = s.claimProject(ctx, s.projects[n], resolved[n], expiredOnly)
					e = errors.Join(e, workErr)
				}
				if !expiredOnly && j.Claim == "" {
					fallback[n] = len(s.expiredLeases(n)) != 0
				}
				if j.Claim != "" {
					// An unrelated recovery error must never swallow an admitted lease.
					s.cursorMu.Lock()
					s.cursor = (idx + 1) % len(names)
					s.laneTurn = j.Queue != nil
					s.cursorMu.Unlock()
					return j, nil
				}
				if e != nil {
					failures = errors.Join(failures, e)
				}
			}
		}
	}
	return p.Job{}, failures
}

// resolveHead handles a published head without consulting the host list.
// The result tells the ordinary pass which issue it must not revisit.
// Caller holds the head's keyed issue lock; the head argument comes from
// a pre-lock scan snapshot that only chose which lock to take, so the
// record is re-read under the authority and must still be this issue's
// live lane position with a pending delivery — a position overtaken,
// resolved or held before the lock was won is never resolved against.
// The pause and reconciliation saves below rewrite the decision record
// against the revision they re-read.
func (s *Server) resolveHead(ctx context.Context, pr p.Project, head laneRef) (bool, error) {
	d, err := readDecision(ctx, pr, head.id)
	if err != nil {
		return false, err
	}
	if d.Lane == nil || d.Lane.Issue != head.id || d.Delivery == nil ||
		d.Hold == "paused" || d.Hold == "cancelled" || waiting(&d, s.now()) {
		return false, nil
	}
	if explicitWaitSpent(&d, s.now()) {
		return false, s.pauseWait(ctx, pr, p.Issue{ID: head.id}, &d, d.Wait)
	}
	fresh, err := s.hosts[pr.Name].Get(ctx, head.id)
	if err != nil {
		return false, s.laneTransient(ctx, pr, head.id, &d, err)
	}
	var failures error
	s.resolvePending(ctx, pr, fresh, &d, &failures)
	return true, failures
}

// claimProject resolves the project's pending deliveries and prepares one
// normal team round. It runs without the project lock: scans read decision
// snapshots, and every write — the lane-head resolution, receipt recovery,
// wait arming and the final dispatch — takes the one issue's keyed lock,
// so a capped, filtered or stale list can never strand the lane head, a
// busy issue never blocks the rest of the scan, and a slow candidate
// never blocks another project's or another issue's claim. The persisted
// lane head resolves first — through its decision record and one Get,
// whether or not the host's issue list serves it. The issue this
// resolution just handled neither recovers nor re-claims again in the
// same pass: a check failure or an issue edit returned its round to the
// Lead, and the next claim hands it out fresh.
func (s *Server) claimProject(ctx context.Context, pr p.Project, resolved map[string]bool, expiredOnly bool) (p.Job, error) {
	var failures error
	parked := s.expiredLeases(pr.Name)
	if expiredOnly && len(parked) == 0 {
		return p.Job{}, nil
	}
	if !expiredOnly {
		lane, err := s.laneScan(ctx, pr)
		if err != nil {
			return p.Job{}, err
		}
		if len(lane) > 0 && lane[0].d.Delivery != nil {
			if unlock, ok := s.tryLockIssue(ctx, pr.Name, lane[0].id); ok {
				resolved[lane[0].id], failures = s.resolveHead(ctx, pr, lane[0])
				unlock()
			}
		}
	}
	records, err := scanDecisions(ctx, pr, "claim and delivery receipts")
	if err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	if !expiredOnly {
		failures = errors.Join(failures, s.cleanIneligibleLeases(ctx, pr, parked))
	}
	if err := ctx.Err(); err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	// Admission already happened under the candidate's continuous
	// authority inside selectClaim — a returned job with a claim token is
	// fully admitted. The decision records reconcile their write receipts
	// in every pass — including one whose host list failed — so a receipt
	// whose issue has left the list is never starved by other issues'
	// claims. Receipts run before selection so the admission clock never
	// starts while a slow receipt read is running, and the scan after them
	// never revisits a record this pass already resolved.
	if !expiredOnly {
		failures = errors.Join(failures, s.reconcileReceipts(ctx, pr, records, resolved))
	}
	// The runtime model-capability gate (#1085 §4.3.2): when the exact
	// authenticated requester cannot serve this project's current resolved
	// model requirements, no candidate of this project may dispatch to it.
	// The refusal skips only selection — receipts and recovery above still
	// ran — and is not a failure: no wait, no backoff, no lease; the next
	// claim request re-judges against the then-current fleet. Checked once
	// per pass here and revalidated near admission in dispatchCandidate,
	// after prepare's slow remote reads.
	refused, gateErr := s.claimCapabilityGate(ctx, pr.Name)
	if gateErr != nil {
		return p.Job{}, errors.Join(failures, gateErr)
	}
	if refused != nil {
		// The refusal skips selection (#1085), but the queued plain platform
		// handoffs' displayed cause still follows the current target facts
		// (#1199): a gate-refused request must not freeze the page on a
		// stale fleet verdict. The refresh dispatches nothing and grants no
		// eligibility — it only rewrites what the page can already prove.
		return p.Job{}, errors.Join(failures, s.refreshQueuedHandoffDisplays(ctx, pr, records, resolved, parked, expiredOnly))
	}
	job, listErr := s.selectClaim(ctx, pr, records, resolved, &failures, parked, expiredOnly)
	failures = errors.Join(failures, listErr)
	return job, failures
}

// reconcileReceipts advances the decision write receipts of one project —
// including receipts whose issue has left the host list. Each receipt
// takes its own keyed issue lock: a busy receipt is left for the next
// pass, and a receipt whose issue another claim or delivery is handling
// never runs twice. Caller passes the scan snapshot and the pass's
// resolved set.
func (s *Server) reconcileReceipts(ctx context.Context, pr p.Project, records map[string]decision, resolved map[string]bool) error {
	var failures error
	h := s.hosts[pr.Name]
	for _, r := range receiptEntries(records) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if resolved[r.id] {
			continue
		}
		unlock, ok := s.tryLockIssue(ctx, pr.Name, r.id)
		if !ok {
			continue
		}
		resolved[r.id] = true
		d, err := readDecision(ctx, pr, r.id)
		if err != nil {
			unlock()
			failures = errors.Join(failures, err)
			continue
		}
		// The snapshot only chose the lock; the reloaded record decides.
		// A receipt that has already advanced, moved to another issue, or
		// whose record became paused or cancelled no longer applies — and
		// dereferencing its delivery would be wrong. A terminal record still
		// carrying the #1106 TerminalReceipt marker, or only the pre-#1106
		// approval-message residue, stays in: it owes its crash-window
		// receipt exactly once, or converges silently.
		if x := d.Delivery; x == nil || x.Issue != r.id || deliverySettled(&d) || d.Hold == "paused" || d.Hold == "cancelled" {
			unlock()
			continue
		}
		if waiting(&d, s.now()) {
			unlock()
			continue
		}
		if explicitWaitSpent(&d, s.now()) {
			err = s.pauseWait(ctx, pr, p.Issue{ID: r.id}, &d, d.Wait)
			unlock()
			failures = errors.Join(failures, err)
			continue
		}
		// A settled terminal record needs no remote read at all: the terminal
		// save itself proved the merge and the closure, so resolvePending
		// settles the owed receipts and converges the residual approval
		// fields (#1106) without touching GitHub — and the record goes fully
		// silent once nothing is owed.
		if d.Hold == "closed" && d.Delivery != nil && d.Delivery.Pending == "" {
			s.resolvePending(ctx, pr, p.Issue{ID: r.id, Closed: true}, &d, &failures)
			unlock()
			continue
		}
		fresh, gerr := h.Get(ctx, r.id)
		if gerr != nil {
			if p.IsTransient(gerr) || errors.Is(gerr, context.Canceled) {
				// A lost reconciliation read — transient or a shutdown
				// canceling the very read (#1133) — arms the persisted
				// backoff on a bounded live context: the due pass re-reads,
				// never re-writes.
				wctx, wcancel := liveCancelCtx(ctx)
				defer wcancel()
				gerr = s.armWait(wctx, pr, p.Issue{ID: r.id}, &d, waitKind(d.Delivery.Pending), Safe(gerr), proofUnknown)
			}
			unlock()
			failures = errors.Join(failures, gerr)
			continue
		}
		s.resolvePending(ctx, pr, fresh, &d, &failures)
		unlock()
	}
	return failures
}

func claimPages(ctx context.Context, h p.Host, at time.Time, records map[string]decision, now time.Time, trialID string) iter.Seq2[[]p.Issue, error] {
	if pager, ok := h.(p.IssuePager); ok {
		var prior []string
		if !at.IsZero() {
			prior = priorIDs(records, now)
			// The confirmed trial issue (#1028) predates the enrollment
			// boundary by definition: the host's since-filter would never
			// list it, so it rides the Prior channel like any other issue
			// this project explicitly keeps in scope.
			if trialID != "" {
				prior = append(prior, trialID)
			}
		}
		return pager.OpenIssues(ctx, at, prior)
	}
	return func(yield func([]p.Issue, error) bool) {
		items, err := h.List(ctx)
		items = slices.Clone(items)
		slices.SortStableFunc(items, func(a, b p.Issue) int { return a.CreatedAt.Compare(b.CreatedAt) })
		yield(items, err)
	}
}

// selectClaim scans the host's open issues and prepares one ordinary
// candidate. It runs without the project lock: only the chosen candidate's
// keyed issue lock is taken, nonblockingly, so a busy candidate is skipped
// and never blocks the rest of the scan. The batch index is current for
// the pass: each issue is visited at most once, even across page
// boundaries. It returns one fully admitted job: the chosen candidate's
// keyed issue lock is held through the final admission, so a candidate
// whose admission lost drops locally and the scan hands out the next
// ordinary issue in the same pass — one lost candidate never ends the
// scan or starves the pool into the expired tier.
func (s *Server) selectClaim(ctx context.Context, pr p.Project, records map[string]decision, resolved map[string]bool, failures *error, parked map[string]string, expiredOnly bool) (p.Job, error) {
	h := s.hosts[pr.Name]
	at := s.pl(pr.Name).enrolledAt()
	open := map[string]bool{}
	for page, err := range claimPages(ctx, h, at, records, s.now(), pr.TrialIssueID) {
		if err != nil {
			return p.Job{}, err
		}
		// Include later rows of this page, and retain earlier pages. Absence
		// never proves closure: a target may be filtered or on a later page.
		for _, i := range page {
			if i.Closed {
				open[i.ID] = false
			} else {
				open[i.ID] = true
			}
		}
		for _, i := range page {
			if err := ctx.Err(); err != nil {
				return p.Job{}, err
			}
			if resolved[i.ID] {
				continue
			}
			d := records[decisionRef(i.ID)]
			if expiredOnly && parked[i.ID] == "" {
				continue
			}
			// The confirmed trial issue alone may predate the enrollment
			// boundary (#1028); every other historical issue stays out.
			if d.revision == "" && historical(i, at) && i.ID != pr.TrialIssueID {
				continue
			}
			if (parked[i.ID] != "") != expiredOnly {
				continue
			}
			resolved[i.ID] = true
			job, err := s.dispatchCandidate(ctx, pr, i, d, open, at, parked[i.ID], expiredOnly, failures)
			if ctx.Err() != nil {
				return p.Job{}, err
			}
			if err != nil {
				return p.Job{}, err
			}
			if job.Claim != "" {
				return job, nil
			}
		}
	}
	return p.Job{}, nil
}

// dispatchCandidate takes the candidate's keyed issue lock without
// blocking — a candidate another claim, delivery or independent operation
// is holding is skipped whole and stays claimable in a later pass — and
// revalidates under that lock before the final dispatch: the decision is
// reloaded from its record, then the hold and receipt state, admission,
// the retained lease key, the wait state and the fresh host truth are
// rechecked. The scan snapshot only filters; the reloaded record decides.
// The authority stays continuous through the final admission: a prepared
// candidate admits under the lock it still holds, so a competing claim
// can never win between preparation and admission, and a lost candidate
// drops locally without ending the scan.
func (s *Server) dispatchCandidate(ctx context.Context, pr p.Project, i p.Issue, snap decision, open map[string]bool, at time.Time, expiredKey string, expiredOnly bool, failures *error) (p.Job, error) {
	unlock, ok := s.tryLockIssue(ctx, pr.Name, i.ID)
	if !ok {
		return p.Job{}, nil
	}
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil {
		unlock()
		return p.Job{}, err
	}
	if d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") {
		if !expiredOnly && d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval" || d.Wait != nil || d.FinishNotice != "") {
			s.resolvePending(ctx, pr, i, &d, failures)
		}
		unlock()
		return p.Job{}, nil
	}
	if !admits(pr, i) || s.issueLeaseKey(pr.Name, i.ID) != expiredKey ||
		(expiredKey != "" && !s.retainedExpired(pr.Name, i.ID, expiredKey)) {
		unlock()
		return p.Job{}, nil
	}
	// A capability handoff (#1064) prefers the platform that reported the
	// wait: only a Runner whose live capability fact satisfies the wait may
	// claim here. A plain platform handoff is judged instead by its due-pass
	// adjudication below, after the dispatch baseline is read once; this
	// gate never extends to environment-gap waits, which keep their own
	// binding.
	if s.preferNative(ctx, d.Wait) {
		unlock()
		return p.Job{}, nil
	}
	// The claim gate reads the dispatch baseline once per candidate: the
	// environment-gap gate (#1024) judges its record against this same
	// read, and prepare dispatches on it — no second host fetch for the
	// same candidate. A failed read propagates as a transient claim wait.
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		unlock()
		return p.Job{}, err
	}
	// A proved environment gap (#1024) never holds the issue for every
	// machine: on a fresh record it skips only the one machine the record
	// names — by its own affirming observation, or by the environment
	// chain pacing that machine's repetitions — and every other machine,
	// every stale record and every changed configuration dispatches
	// immediately, the live environment wait notwithstanding. An
	// unconfirmed handoff is settled paused and reaches the gate only
	// defensively: while a record is live, only the machine holding the
	// scene may take the issue.
	gapLive := d.Wait != nil && d.Wait.Kind == "env"
	if s.taskEnvGapSkip(ctx, pr, i.ID, &d, base) {
		unlock()
		return p.Job{}, nil
	}
	if waiting(&d, s.now()) && !gapLive {
		unlock()
		return p.Job{}, nil
	}
	// A plain platform handoff (#1062) is adjudicated once per due pass
	// (#1199): the same heartbeat snapshot, the candidate's proved platform
	// conditions and the project's model requirements classify every target
	// Runner. While the target condition is still missing the issue stays
	// queued on its persisted wait — the original platform never reclaims
	// into the idle loop (#1128 core), and no missing-target cause pauses
	// for a human: offline, provably ineligible, fact-thin and eligible-but-
	// busy Runners are automatic waits; only an explicit human pause or
	// cancel ends the handoff early. An online target Runner the snapshot did
	// not prove ineligible may proceed to the ordinary claim with its
	// target-platform request — the heartbeat's full/free split is display
	// evidence only, and the actual claim's slot gate, admission gates and
	// issue lease stay the only authority over the real handout. Capability
	// waits keep their own strict matching (#1064) and external or CI retries
	// their chains.
	if w := d.Wait; w != nil && !gapLive && w.Stage == p.WaitStagePlatform &&
		w.Capability == nil && w.Platform != "" {
		proceed, err := s.adjudicatePlatformHandoff(ctx, pr, i, &d, base, w, open)
		if err != nil || !proceed {
			unlock()
			return p.Job{}, err
		}
	}
	if explicitWaitSpent(&d, s.now()) {
		// Fold the expired lease's round into this pause transition so the
		// pause save and the timing settle together.
		s.applyLeaseRunToDecision(&d, expiredKey, s.now())
		if err := s.pauseWait(ctx, pr, i, &d, d.Wait); err != nil {
			*failures = errors.Join(*failures, err)
		} else {
			*failures = errors.Join(*failures, s.dropLease(expiredKey))
		}
		unlock()
		return p.Job{}, nil
	}
	job, err := s.claimCandidate(ctx, pr, i, d, open, at, expiredKey, base)
	if errors.Is(err, errProgressCapability) {
		unlock()
		return p.Job{}, nil
	}
	s.clearWait(pr.Name, i.ID)
	if err != nil {
		if p.IsTransient(err) {
			if d.Wait != nil && d.Wait.Capability != nil {
				// A pending capability requirement is not a transient project
				// read failure: keep it across the retry schedule so an
				// incompatible Runner can never take over later. The saved
				// wait reason may describe an earlier fleet snapshot, so the
				// persisted cause is this actual claim failure, bounded and
				// redacted — the live registry stays the only dynamic fact
				// source (#1064).
				cp := *d.Wait.Capability
				failure := p.WaitFailure{Stage: p.WaitStagePlatform, Platform: d.Wait.Platform, Capability: &cp, Reason: tailWithin(Safe(err), waitBudget)}
				if e := s.armWaitUntil(ctx, pr, i, &d, "claim", failure, proofUnknown, time.Time{}, false, false); e != nil {
					unlock()
					return p.Job{}, e
				}
				unlock()
				return p.Job{}, nil
			}
			if d.Wait != nil && d.Wait.Capability == nil && d.Wait.Stage == p.WaitStagePlatform && d.Wait.Platform != "" {
				// A transient claim read failure never relabels a persisted
				// platform handoff into a generic claim wait (#1199): the
				// handoff's target and saved summary stay the wait's identity —
				// the summary is the NativeCheck the taking-over Team receives —
				// and the ordinary retry schedule re-drives the same handoff.
				// The lost read is recorded as the bounded cause of this arm.
				s.auditDelivery(pr, i, &d, d.Wait.Kind, attemptWaiting,
					"领取读取暂时失败，按原交接目标重新退避："+p.Diagnostic(Safe(err)))
				failure := p.WaitFailure{Stage: p.WaitStagePlatform, Platform: d.Wait.Platform, Reason: d.Wait.Reason}
				if e := s.armWaitUntil(ctx, pr, i, &d, d.Wait.Kind, failure, proofUnknown, time.Time{}, false, false); e != nil {
					unlock()
					return p.Job{}, e
				}
				unlock()
				return p.Job{}, nil
			}
			if e := s.armWait(ctx, pr, i, &d, "claim", Safe(err), proofUnknown); e != nil {
				unlock()
				return p.Job{}, e
			}
			unlock()
			return p.Job{}, nil
		}
		var blocked *blockedErr
		refs := []string(nil)
		if errors.As(err, &blocked) {
			refs = blocked.refs
		}
		s.setBlockedWait(pr, i.ID, Safe(err), refs)
		if d.Wait != nil && d.Wait.Capability == nil &&
			d.Wait.Stage == p.WaitStagePlatform && d.Wait.Platform != "" {
			// A proved refusal of the target-platform request never dissolves
			// the handoff binding (#1199) and never consumes the ordinary
			// failure budget: the wait keeps its target identity, count and
			// schedule — stage, platform and the saved summary the taking-over
			// Team receives — and the bounded refusal becomes the wait's
			// displayed blocker, so the original platform's later polls can
			// never reclaim the issue into the idle loop (#1128 core) while
			// the target blocks. The next due pass re-drives the same
			// handoff; only an explicit human pause or cancel ends it early,
			// and the real transient, CI and external-service retry chains
			// keep their own budgets.
			w := d.Wait
			refusal := "目标领取请求被拒绝：" + p.Diagnostic(Safe(err))
			// An identical refusal is already the persisted blocker (#1199):
			// only the display note refreshes — the decision is not rewritten,
			// audited or saved again for the same content.
			if w.Load != refusal {
				w.Load = refusal
				d.Detail = s.waitDetailFor(w)
				s.auditDelivery(pr, i, &d, w.Kind, attemptWaiting, d.Detail)
				if e := d.save(ctx, pr, i.ID); e != nil {
					unlock()
					return p.Job{}, e
				}
			}
			unlock()
			return p.Job{}, nil
		}
		if d.Wait != nil && d.Wait.Capability == nil {
			d.Wait = nil
			if e := d.save(ctx, pr, i.ID); e != nil {
				unlock()
				return p.Job{}, e
			}
		}
		unlock()
		if !errors.Is(err, errBlocked) {
			*failures = errors.Join(*failures, err)
		}
		return p.Job{}, nil
	}
	rev := d.revision
	if job.Claim == "" {
		unlock()
		return p.Job{}, nil
	}
	if reason := s.taskServicesDispatchBlock(ctx, pr); reason != "" {
		s.setWait(pr.Name, i.ID, reason)
		unlock()
		return p.Job{}, nil
	}
	// Revalidate the model-capability gate (#1085 §4.3.2) near admission,
	// after prepare's slow host and progress reads: a Runner that went
	// offline, lost its auth or dropped a model while this candidate was
	// being prepared never receives the lease. The same coherent read also
	// compares the candidate's frozen snapshot against the current
	// per-requester configured fold (#1086): a catalog edit between the
	// freeze and admission drops the stale candidate — a fresh claim
	// rebuilds the snapshot — so no job is admitted under models the gate
	// never judged. Nothing was admitted yet, so dropping here creates no
	// lease, arms no retry and counts no failure — the candidate stays
	// claimable in place for the next request.
	fact, stale, gateErr := s.finalClaimGate(ctx, pr.Name, &job)
	runner := claimRunnerOf(ctx)
	refused := gateErr == nil && fact.Required() && !fact.AllowsRunner(runner.id)
	if gateErr != nil {
		*failures = errors.Join(*failures, gateErr)
	}
	if refused || stale || gateErr != nil {
		unlock()
		return p.Job{}, nil
	}
	// The lock is still held: admit under the continuous authority. A lost
	// admission drops the prepared job locally — this claim never created
	// a lease — and the scan continues with the next candidate.
	if err := s.admitPrepared(ctx, job, rev, expiredKey, base); err != nil {
		unlock()
		if errors.Is(err, errClaimLost) {
			return p.Job{}, nil
		}
		return p.Job{}, err
	}
	unlock()
	return job, nil
}

func (s *Server) claimCandidate(ctx context.Context, pr p.Project, i p.Issue, d decision, open map[string]bool, at time.Time, expiredKey, base string) (p.Job, error) {
	// Defer a non-prefetched native read until the fresh check. A listed
	// blocker, on the other hand, rules the row out without any remote call.
	if i.OpenBlockers != nil {
		if err := s.checkBlockers(ctx, pr, i); err != nil {
			return p.Job{}, err
		}
	}
	refs := dependencies(i)
	if err := s.checkDependencies(ctx, pr, refs, open); err != nil {
		return p.Job{}, err
	}
	fresh, err := s.hosts[pr.Name].Get(ctx, i.ID)
	if err != nil {
		return p.Job{}, err
	}
	if fresh.ID != i.ID {
		return p.Job{}, nil
	}
	if !admits(pr, fresh) {
		return p.Job{}, s.dropLease(expiredKey)
	}
	// The confirmed trial issue alone may predate the enrollment boundary
	// (#1028); every other historical issue stays out, before and after the
	// trial closes — the trial authorization never widens.
	if d.revision == "" && historical(fresh, at) && fresh.ID != pr.TrialIssueID {
		return p.Job{}, nil
	}
	// A pending body proposal leaves the acceptance basis undecided (#971):
	// fresh claims and expired-lease takeover alike skip the issue silently —
	// no dispatch, no wait, no blocked notice — so an undecided proposal can
	// no longer loop teams through delivery 422s. The fresh read above is the
	// authoritative version: a failed read surfaces as a transient wait and
	// never resolves the proposal. A proposal whose base no longer matches —
	// the body moved on the platform — is not live and does not block, and
	// "applying" keeps blocking until its write outcome is reconciled.
	if d.Proposal != nil && (d.Proposal.Status == "applying" || liveProposal(&d, fresh)) {
		return p.Job{}, nil
	}
	if updated := dependencies(fresh); !slices.Equal(refs, updated) {
		if err := s.checkDependencies(ctx, pr, updated, open); err != nil {
			return p.Job{}, err
		}
	}
	if err := s.checkBlockers(ctx, pr, fresh); err != nil {
		return p.Job{}, err
	}
	return s.prepare(ctx, pr, fresh, d, base)
}

// admitClaim creates the lease for one handed-out job. Caller holds the
// issue's keyed lock and has validated the dispatch — the scan path
// revalidates through admitPrepared, the queue path through its own
// lane re-verification — so admit only needs the lease table's own
// serialization against a competing admission of the same issue.
func (s *Server) admitClaim(ctx context.Context, j p.Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.admit(ctx, j)
}

// errClaimLost means another claim, renewal or human write took the issue
// between selection and admission: the losing claim never created a lease
// and simply drops its prepared job.
var errClaimLost = errors.New("claim lost the issue to another writer")

// admitPrepared performs the final admission of one prepared candidate
// under the issue authority dispatchCandidate still holds. Nothing runs
// between selection and admission without this claim's lock, so a
// competing claim can never win in between, and a lost candidate drops
// locally without ending the scan. The record is re-read and its
// revision must still match what selection judged, and the lease tier
// is checked exactly at admission: an ordinary admission requires that
// the issue still has no lease at all — a lease another claim created,
// even one that already expired, is never replaced in the ordinary
// tier — while an expired renewal requires the exact retained key to
// still be the issue's lease and still expired. The heartbeat stays
// independent of this check: admit itself refuses a lease that renewed
// between the tier check and the table write with ErrStale. On
// errClaimLost the caller drops the job without any rollback, because
// this claim never created a lease.
func (s *Server) admitPrepared(ctx context.Context, j p.Job, rev, expiredKey, base string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	// A proved environment gap (#1024) never voids another machine's
	// prepared admission: on a fresh record the environment backoff holds
	// only the machine the record names, and that machine never reaches
	// admission while its pacing wait is live. Any other waiting state
	// loses the claim exactly as before.
	if d.revision != rev || d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") || (waiting(&d, s.now()) && !s.taskEnvGapFrees(ctx, j.Project, j.Issue.ID, &d, base)) {
		return errClaimLost
	}
	// Repeat the capability handoff predicate after the slow baseline,
	// progress and host reads, immediately before the lease write: a
	// Runner that went offline or whose live capability changed while the
	// claim was being prepared must not receive the lease.
	if d.Wait != nil && d.Wait.Capability != nil && !s.claimerMeetsCapability(ctx, *d.Wait.Capability, d.Wait.Platform) {
		return errClaimLost
	}
	if s.taskServicesDispatchBlock(ctx, j.Project) != "" {
		return errClaimLost
	}
	if expiredKey == "" {
		// Ordinary tier: the issue must still be lease-free. admit replaces
		// expired leases, so the tier gate has to run before it.
		if k := s.issueLeaseKey(j.Project.Name, j.Issue.ID); k != "" {
			return errClaimLost
		}
	} else if !s.retainedExpired(j.Project.Name, j.Issue.ID, expiredKey) {
		// Expired tier: a lease the tick renewed keeps its Runner, a lease
		// a human revoked or another claim replaced cannot be resurrected.
		return errClaimLost
	}
	if err := s.admitClaim(ctx, j); err != nil {
		if errors.Is(err, ErrStale) {
			// A lease became live between the tier check and the table
			// write: admit wrote nothing and this claim lost the issue.
			return errClaimLost
		}
		return err
	}
	return nil
}

// retainedExpired reports whether the exact lease key is still the issue's
// live entry and still expired — a renewed lease is live, a revoked or
// replaced lease is gone. The claim's own writer synchronizes this check
// with any already-pending renewal on that claim, so a live-but-unwritten
// heartbeat is never misread as expired. Caller holds the issue authority.
func (s *Server) retainedExpired(project, issue, key string) bool {
	unlockLease := s.lockLeaseWrite(key)
	defer unlockLease()
	l, ok := s.leaseSnapshot(key)
	return ok && l.matchesIssue(project, issue) && (l.Released || !s.now().Before(l.Until))
}

// A cancelled dispatch never reached a team. Remove just that lease, with
// no finish announcement or changes to another claim's ownership. The
// caller's context is already cancelled, so the rollback runs under its
// own bounded context with the issue's keyed lock — claim-scoped: it
// never touches a lease another claim owns or a Team has started.
func (s *Server) discardClaim(j p.Job) error {
	if j.Claim == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	unlock, err := s.lockIssue(ctx, j.Project.Name, j.Issue.ID)
	if err != nil {
		return err
	}
	defer unlock()
	// The failed response contains only the execution projection. Recover
	// with the lease's Server-side project and queue data. The ownership
	// change runs under the claim's own writer.
	unlockLease := s.lockLeaseWrite(j.Claim)
	l, ok := s.leaseSnapshot(j.Claim)
	if !ok || l.Started {
		unlockLease()
		return nil
	}
	j = l.Job
	err = s.dropLeaseCommitted(j.Claim)
	unlockLease()
	if j.Queue == nil {
		return err
	}
	// A cancelled dispatch never ran a verification. Restore its parked
	// slot so the next poll does not charge it as a Runner failure.
	d, readErr := readDecision(ctx, j.Project, j.Issue.ID)
	if readErr != nil || d.Lane == nil || d.Lane.Claim != j.Claim {
		return errors.Join(err, readErr)
	}
	d.Lane.Stage, d.Lane.Claim = laneWait, ""
	return errors.Join(err, d.save(ctx, j.Project, j.Issue.ID))
}

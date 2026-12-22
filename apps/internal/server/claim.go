package server

import (
	"context"
	"errors"
	"iter"
	"slices"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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
// projects it only outranks until its next turn. Every project is
// scheduled under its own lock with a try: a project busy in a delivery
// or another claim never blocks the others' scheduling.
func (s *Server) Claim(ctx context.Context) (p.Job, error) {
	return s.claim(ctx, p.ClaimAny)
}

func (s *Server) claim(ctx context.Context, op string) (job p.Job, err error) {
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
				lk := s.pl(n)
				if !lk.TryLock() {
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
				lk.Unlock()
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
func (s *Server) resolveHead(ctx context.Context, pr p.Project, head laneRef) (bool, error) {
	d := &head.d
	if d.Hold == "paused" || d.Hold == "cancelled" || waiting(d, s.now()) {
		return false, nil
	}
	if explicitWaitSpent(d, s.now()) {
		return false, s.pauseWait(ctx, pr, p.Issue{ID: head.id}, d, d.Wait)
	}
	fresh, err := s.hosts[pr.Name].Get(ctx, head.id)
	if err != nil {
		return false, s.laneTransient(ctx, pr, head.id, d, err)
	}
	var failures error
	s.resolvePending(ctx, pr, fresh, d, &failures)
	return true, failures
}

// claimProject resolves the project's pending deliveries and prepares one
// normal team round. The persisted lane head resolves first — through its
// decision record and one Get, whether or not the host's issue list serves
// it — so a capped, filtered or stale list can never strand it behind a
// claimable round. The issue this resolution just handled neither recovers
// nor re-claims again in the same pass: a check failure or an issue edit
// returned its round to the Lead, and the next claim hands it out fresh.
// Caller holds the project lock.
func (s *Server) claimProject(ctx context.Context, pr p.Project, resolved map[string]bool, expiredOnly bool) (p.Job, error) {
	var failures error
	h := s.hosts[pr.Name]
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
			resolved[lane[0].id], failures = s.resolveHead(ctx, pr, lane[0])
		}
	}
	records, err := scanDecisions(ctx, pr, "claim and delivery receipts")
	if err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	if !expiredOnly {
		failures = errors.Join(failures, s.cleanIneligibleLeases(ctx, pr, records, parked))
	}
	job, listErr := s.selectClaim(ctx, pr, records, resolved, &failures, parked, expiredOnly)
	if expiredOnly {
		if job.Claim != "" {
			if err := s.admitClaim(ctx, job); err != nil {
				return p.Job{}, errors.Join(failures, err)
			}
		}
		return job, errors.Join(failures, listErr)
	}
	if err := ctx.Err(); err != nil {
		return p.Job{}, err
	}
	// The decision records reconcile their write receipts in every pass —
	// including one that hands out a job and one whose host list failed —
	// so a receipt whose issue has left the list is never starved by other
	// issues' claims. The scan never touches a record this pass already
	// resolved, and the scan runs before the job returns so a served lease
	// never skips it.
	failures = errors.Join(failures, listErr)
	for _, r := range receiptEntries(records) {
		if ctx.Err() != nil {
			return p.Job{}, ctx.Err()
		}
		if resolved[r.id] {
			continue
		}
		resolved[r.id] = true
		if waiting(&r.d, s.now()) {
			continue
		}
		if explicitWaitSpent(&r.d, s.now()) {
			if werr := s.pauseWait(ctx, pr, p.Issue{ID: r.id}, &r.d, r.d.Wait); werr != nil {
				failures = errors.Join(failures, werr)
			}
			continue
		}
		if r.d.Hold == "closed" && r.d.Delivery != nil && r.d.Delivery.Pending == "" && r.d.FinishNotice != "" {
			// A settled terminal notice needs no remote read: the decision
			// already carries the PR and merged branch, so replaying it is
			// independent of whether the closed issue is still listed.
			s.resolvePending(ctx, pr, p.Issue{ID: r.id, Closed: true}, &r.d, &failures)
			continue
		}
		fresh, gerr := h.Get(ctx, r.id)
		if gerr != nil {
			if p.IsTransient(gerr) {
				if werr := s.armWait(ctx, pr, p.Issue{ID: r.id}, &r.d, waitKind(r.d.Delivery.Pending), Safe(gerr), proofUnknown); werr != nil {
					failures = errors.Join(failures, werr)
				}
				continue
			}
			failures = errors.Join(failures, gerr)
			continue
		}
		s.resolvePending(ctx, pr, fresh, &r.d, &failures)
	}
	// Do not start the TTL while potentially slow receipt reads are running.
	if job.Claim != "" {
		if err := s.admitClaim(ctx, job); err != nil {
			return p.Job{}, errors.Join(failures, err)
		}
	}
	return job, failures
}

func claimPages(ctx context.Context, h p.Host, at time.Time, records map[string]decision, now time.Time) iter.Seq2[[]p.Issue, error] {
	if pager, ok := h.(p.IssuePager); ok {
		var prior []string
		if !at.IsZero() {
			prior = priorIDs(records, now)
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

// selectClaim runs under the project lock. The batch index is current for
// the pass: each issue is visited at most once, even across page boundaries.
func (s *Server) selectClaim(ctx context.Context, pr p.Project, records map[string]decision, resolved map[string]bool, failures *error, parked map[string]string, expiredOnly bool) (p.Job, error) {
	h := s.hosts[pr.Name]
	at := s.pl(pr.Name).enrolledAt()
	open := map[string]bool{}
	for page, err := range claimPages(ctx, h, at, records, s.now()) {
		if err != nil {
			return p.Job{}, err
		}
		// Include later rows of this page, and retain earlier pages. Absence
		// never proves closure: a target may be filtered or on a later page.
		for _, i := range page {
			if !i.Closed {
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
			if d.revision == "" && historical(i, at) {
				continue
			}
			if d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") {
				if !expiredOnly && d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval" || d.Wait != nil || d.FinishNotice != "") {
					resolved[i.ID] = true
					s.resolvePending(ctx, pr, i, &d, failures)
				}
				continue
			}
			if (parked[i.ID] != "") != expiredOnly {
				continue
			}
			resolved[i.ID] = true
			if !admits(pr, i) || s.issueLeaseKey(pr.Name, i.ID) != parked[i.ID] || waiting(&d, s.now()) {
				continue
			}
			if explicitWaitSpent(&d, s.now()) {
				if err := s.pauseWait(ctx, pr, i, &d, d.Wait); err != nil {
					*failures = errors.Join(*failures, err)
				} else {
					*failures = errors.Join(*failures, s.dropLease(parked[i.ID]))
				}
				continue
			}
			s.clearWait(pr.Name, i.ID)
			job, err := s.claimCandidate(ctx, pr, i, d, open, at, parked[i.ID])
			if ctx.Err() != nil {
				return p.Job{}, ctx.Err()
			}
			if err == nil {
				if job.Claim != "" {
					return job, nil
				}
				continue
			}
			if p.IsTransient(err) {
				if e := s.armWait(ctx, pr, i, &d, "claim", Safe(err), proofUnknown); e != nil {
					return p.Job{}, e
				}
				continue
			}
			s.setWait(pr.Name, i.ID, Safe(err))
			if d.Wait != nil {
				d.Wait = nil
				if e := d.save(ctx, pr, i.ID); e != nil {
					return p.Job{}, e
				}
			}
			if !errors.Is(err, errBlocked) {
				*failures = errors.Join(*failures, err)
			}
		}
	}
	return p.Job{}, nil
}

func (s *Server) claimCandidate(ctx context.Context, pr p.Project, i p.Issue, d decision, open map[string]bool, at time.Time, expiredKey string) (p.Job, error) {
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
	if d.revision == "" && historical(fresh, at) {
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
	return s.prepare(ctx, pr, fresh, d)
}

func (s *Server) admitClaim(ctx context.Context, j p.Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.admit(ctx, j)
}

// A cancelled dispatch never reached a team. Remove just that lease, with
// no finish announcement or changes to another claim's ownership.
func (s *Server) discardClaim(j p.Job) error {
	if j.Claim == "" {
		return nil
	}
	lock := s.pl(j.Project.Name)
	lock.Lock()
	defer lock.Unlock()
	s.leases.Lock()
	l := s.active[j.Claim]
	if l == nil || l.Started {
		s.leases.Unlock()
		return nil
	}
	// The failed response contains only the execution projection. Recover
	// with the lease's Server-side project and queue data.
	j = l.Job
	err := s.dropLeaseLocked(j.Claim)
	s.leases.Unlock()
	if j.Queue == nil {
		return err
	}
	// A cancelled dispatch never ran a verification. Restore its parked
	// slot so the next poll does not charge it as a Runner failure.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d, readErr := readDecision(ctx, j.Project, j.Issue.ID)
	if readErr != nil || d.Lane == nil || d.Lane.Claim != j.Claim {
		return errors.Join(err, readErr)
	}
	d.Lane.Stage, d.Lane.Claim = laneWait, ""
	return errors.Join(err, d.save(ctx, j.Project, j.Issue.ID))
}

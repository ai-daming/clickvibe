package server

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// claimProject resolves the project's pending deliveries and prepares one
// normal team round. The persisted lane head resolves first — through its
// decision record and one Get, whether or not the host's issue list serves
// it — so a capped, filtered or stale list can never strand it behind a
// claimable round. The issue this resolution just handled neither recovers
// nor re-claims again in the same pass: a check failure or an issue edit
// returned its round to the Lead, and the next claim hands it out fresh.
// Caller holds the project lock.
func (s *Server) claimProject(ctx context.Context, pr p.Project) (p.Job, error) {
	var failures error
	h := s.hosts[pr.Name]
	resolved := map[string]bool{}
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	if len(lane) > 0 && lane[0].d.Delivery != nil {
		head := lane[0].d
		if head.Hold != "paused" && head.Hold != "cancelled" {
			// The head's Get waits behind the same gates as every other
			// pass: a running backoff reads nothing, a window spent past
			// its due moment stops the line, and a paused record is never
			// auto-recovered. A transient read failure of the due head arms
			// the same persisted backoff instead of surfacing.
			switch {
			case waiting(&head, s.now()):
			case waitSpent(&head, s.now()):
				if werr := s.pauseWait(ctx, pr, p.Issue{ID: lane[0].id}, &head, head.Wait); werr != nil {
					failures = errors.Join(failures, werr)
				}
			default:
				fresh, err := h.Get(ctx, lane[0].id)
				if err != nil {
					if werr := s.laneTransient(ctx, pr, lane[0].id, &head, err); werr != nil {
						failures = errors.Join(failures, werr)
					}
				} else {
					resolved[lane[0].id] = true
					s.resolvePending(ctx, pr, fresh, &head, &failures)
				}
			}
		}
	}
	records, err := scanDecisions(ctx, pr, "claim and delivery receipts")
	if err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	job, listErr := s.selectClaim(ctx, pr, records, resolved, &failures)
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
		if waitSpent(&r.d, s.now()) {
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
func (s *Server) selectClaim(ctx context.Context, pr p.Project, records map[string]decision, resolved map[string]bool, failures *error) (p.Job, error) {
	h := s.hosts[pr.Name]
	at := s.pl(pr.Name).enrolledAt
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
			resolved[i.ID] = true
			d := records[decisionRef(i.ID)]
			if d.revision == "" && historical(i, at) {
				continue
			}
			if d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") {
				if d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval" || d.Wait != nil || d.FinishNotice != "") {
					s.resolvePending(ctx, pr, i, &d, failures)
				}
				continue
			}
			if !admits(pr, i) || s.owner(pr.Name, i.ID) != "" || waiting(&d, s.now()) {
				continue
			}
			if waitSpent(&d, s.now()) {
				if err := s.pauseWait(ctx, pr, i, &d, d.Wait); err != nil {
					*failures = errors.Join(*failures, err)
				}
				continue
			}
			s.clearWait(pr.Name, i.ID)
			job, err := s.claimCandidate(ctx, pr, i, d, open, at)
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

func (s *Server) claimCandidate(ctx context.Context, pr p.Project, i p.Issue, d decision, open map[string]bool, at time.Time) (p.Job, error) {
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
	if fresh.ID != i.ID || !admits(pr, fresh) || (d.revision == "" && historical(fresh, at)) {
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
	return s.admit(j.Project.Name, j, j.Issue.ID)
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
	delete(s.active, j.Claim)
	err := os.Remove(filepath.Join(s.root, "leases", j.Claim+".json"))
	s.leases.Unlock()
	if os.IsNotExist(err) {
		err = nil
	}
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

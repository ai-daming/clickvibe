package server

import (
	"context"
	"errors"
	"slices"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A new source reference can only act on a source handed out with this
// lease. Replay of an already durable event is checked before this gate.
func (s *Server) validateWorkerProgressEvent(key string, target origin, e p.Event) error {
	if e.WorkerSource == nil && e.WorkerDigest == "" {
		return nil
	}
	l, err := s.currentLease(key, false)
	if err != nil {
		return err
	}
	if !l.matchesIssue(target.Project, target.Issue) || e.Session == "" {
		return errors.New("Worker progress event is outside the acting claim")
	}
	if e.WorkerDigest != "" {
		if !workerDone(e) || !workerEventSource(e, e.Agent).Valid() ||
			(e.WorkerDigest != l.Job.Digest && !slices.Contains(l.IssuedDigests, e.WorkerDigest)) {
			return errors.New("Worker handoff digest was not issued to this delegation's claim")
		}
	}
	if e.WorkerSource != nil {
		acting := workerEventSource(e, e.To)
		switch {
		case workerAssign(e):
			if !acting.Valid() {
				return errors.New("Worker continuation needs an acting delegation")
			}
		case workerStop(e), workerAdopt(e):
			if !acting.Valid() && !(e.Delegation == 0 && e.To == e.WorkerSource.Member) {
				return errors.New("Worker operation has an invalid target")
			}
		default:
			return errors.New("Worker source requires an assign, stop or adopt event")
		}
		if !e.WorkerSource.Valid() || e.WorkerSource.Session == e.Session || l.Job.Progress == nil {
			return errors.New("Worker source must name a recovered delegation")
		}
		if _, ok := l.Job.WorkerProgressFor(l.Job.Progress.Version, *e.WorkerSource); !ok {
			return errors.New("Worker source was not recovered by this claim")
		}
	}
	return nil
}

func workerAssign(e p.Event) bool {
	return e.Kind == "assign" && e.Agent == "lead" && e.Role == "lead"
}

func workerStop(e p.Event) bool {
	return e.Kind == "stop" && e.Agent == "lead" && e.Role == "lead"
}

func workerDone(e p.Event) bool {
	return e.Kind == "done" && e.Role == "worker"
}

func workerAnswer(e p.Event) bool {
	return e.Kind == "worker_answer" && e.Role == "worker" && e.Agent != "" && e.To == "lead" && e.Delegation > 0
}

func workerAdopt(e p.Event) bool {
	return e.Kind == "adopt" && e.Agent == "team" && e.Role == "system"
}

func workerEventSource(e p.Event, member string) p.WorkerSource {
	return p.WorkerSource{Session: e.Session, Member: member, Delegation: e.Delegation}
}

func workerHandoffMatches(worker p.ProgressWorker, commits []string) bool {
	if len(commits) == 0 {
		return worker.Start == worker.Head
	}
	// A continuation can hand back its synthesized starting commit when
	// Team captures against the lead base, even without a new Worker commit.
	return commits[len(commits)-1] == worker.Head
}

type workerProgressFacts struct {
	assignment p.Event
	assigned   int
	done       p.Event
	handbacks  int
	adoption   p.Event
	adoptions  int
	withdrawn  bool
	continued  bool
}

func (s *Server) claimWorkerProgress(ctx context.Context, job p.Job) ([]p.WorkerProgressSummary, error) {
	if job.Progress == nil || job.Progress.Start == "" {
		return nil, nil
	}
	meta, err := parseProgressCommit(ctx, job.Project.Path, job.Progress.Version)
	if err != nil {
		return nil, err
	}
	if len(meta.Workers) == 0 {
		return nil, nil
	}

	facts := make(map[p.WorkerSource]*workerProgressFacts, len(meta.Workers))
	indices := make(map[p.WorkerSource]int, len(meta.Workers))
	type sessionMember struct{ session, member string }
	latestAssignment := make(map[sessionMember]int, len(meta.Workers))
	for i, worker := range meta.Workers {
		facts[worker.Source()] = &workerProgressFacts{}
		indices[worker.Source()] = i
		latestAssignment[sessionMember{worker.Session, worker.Member}] = 0
	}
	// With an integrated candidate, a linked adoption may name a delegation
	// outside the Worker table. Keep the structured events needed to match it.
	events, err := s.logsQuery(ctx, p.LogQuery{Project: job.Project.Name, Issue: job.Issue.ID}, func(e p.Event) bool {
		switch {
		case workerAssign(e):
			_, sameMember := latestAssignment[sessionMember{e.Session, e.To}]
			return meta.Candidate != "" || sameMember || e.WorkerSource != nil && facts[*e.WorkerSource] != nil
		case workerStop(e):
			return meta.Candidate != "" || facts[workerEventSource(e, e.To)] != nil || e.WorkerSource != nil && facts[*e.WorkerSource] != nil
		case workerDone(e):
			return meta.Candidate != "" || facts[workerEventSource(e, e.Agent)] != nil
		case workerAnswer(e):
			return true
		case workerAdopt(e):
			acting := workerEventSource(e, e.To)
			return meta.Candidate != "" && e.WorkerSource != nil && facts[*e.WorkerSource] != nil &&
				acting.Valid() && facts[acting] == nil
		default:
			return false
		}
	})
	if err != nil {
		// The Git snapshot is still recoverable. Missing collaboration
		// evidence cannot authorize integration, withdrawal or coverage.
		s.issueArchNote("Worker progress "+job.Project.Name+"#"+job.Issue.ID, err)
		events = nil
	}
	var omitted []p.WorkerSource
	answered := make(map[p.WorkerSource]bool)
	for _, e := range events {
		if workerAnswer(e) {
			answered[workerEventSource(e, e.Agent)] = true
			continue
		}
		if !workerAdopt(e) {
			continue
		}
		acting := workerEventSource(e, e.To)
		f := facts[acting]
		if f == nil {
			f = &workerProgressFacts{}
			facts[acting] = f
			omitted = append(omitted, acting)
		}
		f.adoption = e
		f.adoptions++
	}
	for _, e := range events {
		switch {
		case workerAssign(e):
			member := sessionMember{e.Session, e.To}
			source := workerEventSource(e, e.To)
			if !answered[source] {
				if prior, exists := latestAssignment[member]; exists && e.Delegation > prior {
					latestAssignment[member] = e.Delegation
				}
				if e.WorkerSource != nil {
					if f := facts[*e.WorkerSource]; f != nil {
						f.continued = true
					}
				}
			}
			if f := facts[source]; f != nil {
				f.assignment = e
				f.assigned++
			}
		case workerStop(e):
			if f := facts[workerEventSource(e, e.To)]; f != nil {
				f.withdrawn = true
			}
			if e.WorkerSource != nil {
				if f := facts[*e.WorkerSource]; f != nil {
					f.withdrawn = true
				}
			}
		case workerDone(e):
			if f := facts[workerEventSource(e, e.Agent)]; f != nil {
				f.done = e
				f.handbacks++
			}
		}
	}
	out := make([]p.WorkerProgressSummary, 0, len(meta.Workers))
	for _, worker := range meta.Workers {
		f := facts[worker.Source()]
		item := p.WorkerProgressSummary{Source: worker.Source(), Withdrawn: f.withdrawn}
		if f.assigned == 1 {
			item.Task = p.Diagnostic(f.assignment.Text)
			newerRound := latestAssignment[sessionMember{worker.Session, worker.Member}] > worker.Delegation
			if worker.HandedBack && f.handbacks == 1 && !f.withdrawn && !f.continued && !newerRound &&
				workerHandoffMatches(worker, f.done.Commits) {
				item.ApplicableDigest = f.done.WorkerDigest
			}
		}
		out = append(out, item)
	}
	contains := func(ancestor, head string) bool {
		covered, err := progressCandidateContained(ctx, job.Project, ancestor, head)
		if err != nil {
			s.issueArchNote("Worker continuation "+job.Project.Name+"#"+job.Issue.ID, err)
		}
		return err == nil && covered
	}
	// Both a recorded result and an omitted adoption can cover a chain of
	// resumptions. Check each predecessor against the terminal handback.
	coverPredecessors := func(source p.WorkerSource, head, adoption string) {
		_, recorded := indices[source]
		cover := func(old int, contained bool) {
			item := &out[old]
			if item.Withdrawn || meta.Workers[old].AdoptedBy != "" || item.AdoptedBy != "" ||
				(item.CoveredBy.Valid() && adoption == "") || !contained {
				return
			}
			if recorded {
				item.CoveredBy = source
			} else {
				item.AdoptedBy = adoption
				item.CoveredBy = p.WorkerSource{}
			}
		}
		for round, traversed := source, 0; traversed < len(meta.Workers); traversed++ {
			f := facts[round]
			// Same-session rounds link by member and delegation: ordinary
			// continuations without WorkerSource cover earlier ordinary
			// rounds, and reassignments of a recovered source keep linking
			// to the same origin. Their earlier rounds can also be in the
			// terminal head.
			for prior, worker := range meta.Workers {
				if worker.Session != round.Session || worker.Member != round.Member || worker.Delegation >= round.Delegation {
					continue
				}
				pf := facts[worker.Source()]
				if pf.assigned != 1 || f.assigned != 1 {
					continue
				}
				var linked bool
				if f.assignment.WorkerSource == nil {
					linked = pf.assignment.WorkerSource == nil
				} else {
					linked = pf.assignment.WorkerSource != nil && *pf.assignment.WorkerSource == *f.assignment.WorkerSource
				}
				if !linked {
					continue
				}
				contained := contains(meta.Workers[prior].Head, head)
				if !contained && adoption != "" && f.assignment.WorkerSource == nil {
					contained = contains(meta.Workers[prior].Head, adoption)
				}
				cover(prior, contained)
			}
			if f.assigned != 1 || f.assignment.WorkerSource == nil {
				break
			}
			origin := *f.assignment.WorkerSource
			old, exists := indices[origin]
			if !exists || origin == source || out[old].Withdrawn {
				break
			}
			cover(old, contains(meta.Workers[old].Head, head))
			round = origin
		}
	}
	for i, worker := range meta.Workers {
		applicable := out[i].ApplicableDigest != "" && out[i].ApplicableDigest == job.Digest
		if !out[i].Withdrawn && (worker.AdoptedBy != "" || applicable) {
			coverPredecessors(worker.Source(), worker.Head, worker.AdoptedBy)
		}
	}
	for _, source := range omitted {
		f := facts[source]
		head, adoption := f.omittedAdoption()
		if head == "" {
			continue
		}
		old := indices[*f.adoption.WorkerSource]
		if out[old].Withdrawn || !contains(adoption, meta.Candidate) ||
			!contains(head, adoption) || !contains(meta.Workers[old].Head, head) {
			continue
		}
		// An event may only name actual commit objects. Git ancestry also
		// accepts tag objects, which are not adoption or handback revisions.
		if !workerProgressCommit(ctx, job.Project.Path, head) || !workerProgressCommit(ctx, job.Project.Path, adoption) {
			continue
		}
		coverPredecessors(source, head, adoption)
	}
	return out, nil
}

// An omitted successor has no snapshot Head to match. Its exact acting
// delegation must link the same origin in both assign and adopt, and the
// adoption must name the non-empty result from the formal handback.
func (f *workerProgressFacts) omittedAdoption() (head, adoption string) {
	if f.withdrawn || f.assigned != 1 || f.handbacks != 1 || f.adoptions != 1 ||
		f.assignment.WorkerSource == nil || *f.assignment.WorkerSource != *f.adoption.WorkerSource ||
		len(f.done.Commits) == 0 || !slices.Equal(f.done.Commits, f.adoption.Commits) {
		return "", ""
	}
	head, adoption = f.done.Commits[len(f.done.Commits)-1], f.adoption.Candidate
	if !validCandidateRevision(head) || !validCandidateRevision(adoption) {
		return "", ""
	}
	return head, adoption
}

func workerProgressCommit(ctx context.Context, repo, oid string) bool {
	kind, err := git(ctx, repo, nil, "cat-file", "-t", oid)
	return err == nil && kind == "commit"
}

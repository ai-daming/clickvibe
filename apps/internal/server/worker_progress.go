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
		case workerStop(e), e.Kind == "adopt" && e.Agent == "team" && e.Role == "system":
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
	events, err := s.logsQuery(ctx, p.LogQuery{Project: job.Project.Name, Issue: job.Issue.ID}, func(e p.Event) bool {
		switch {
		case workerAssign(e):
			_, sameMember := latestAssignment[sessionMember{e.Session, e.To}]
			return sameMember || e.WorkerSource != nil && facts[*e.WorkerSource] != nil
		case workerStop(e):
			return facts[workerEventSource(e, e.To)] != nil || e.WorkerSource != nil && facts[*e.WorkerSource] != nil
		case workerDone(e):
			return facts[workerEventSource(e, e.Agent)] != nil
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
	for _, e := range events {
		switch {
		case workerAssign(e):
			member := sessionMember{e.Session, e.To}
			if prior, exists := latestAssignment[member]; exists && e.Delegation > prior {
				latestAssignment[member] = e.Delegation
			}
			if f := facts[workerEventSource(e, e.To)]; f != nil {
				f.assignment = e
				f.assigned++
			}
			if e.WorkerSource != nil {
				if f := facts[*e.WorkerSource]; f != nil {
					f.continued = true
				}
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
			f := facts[workerEventSource(e, e.Agent)]
			f.done = e
			f.handbacks++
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
	// A terminal result can cover a chain of resumptions. Follow confirmed
	// assignments and verify each predecessor head against the terminal Git
	// head. Prefer adopted successors over pending ones.
	for i, worker := range meta.Workers {
		applicable := out[i].ApplicableDigest != "" && out[i].ApplicableDigest == job.Digest
		if out[i].Withdrawn || (worker.AdoptedBy == "" && !applicable) {
			continue
		}
		cover := func(old int) {
			if out[old].Withdrawn || meta.Workers[old].AdoptedBy != "" ||
				(out[old].CoveredBy.Valid() && worker.AdoptedBy == "") {
				return
			}
			covered, err := progressCandidateContained(ctx, job.Project, meta.Workers[old].Head, worker.Head)
			if err != nil {
				s.issueArchNote("Worker continuation "+job.Project.Name+"#"+job.Issue.ID, err)
			} else if covered {
				out[old].CoveredBy = worker.Source()
			}
		}
		for current, traversed := i, 0; traversed < len(meta.Workers); traversed++ {
			round := meta.Workers[current]
			f := facts[round.Source()]
			if f.assigned != 1 || f.assignment.WorkerSource == nil {
				break
			}
			origin := *f.assignment.WorkerSource
			// Reassignments in the same session still link to the recovered
			// origin. Their earlier rounds can also be in the terminal head.
			for prior, worker := range meta.Workers {
				if worker.Session != round.Session || worker.Member != round.Member || worker.Delegation >= round.Delegation {
					continue
				}
				f := facts[worker.Source()]
				if f.assigned == 1 && f.assignment.WorkerSource != nil && *f.assignment.WorkerSource == origin {
					cover(prior)
				}
			}
			old, exists := indices[origin]
			if !exists || old == i || out[old].Withdrawn {
				break
			}
			cover(old)
			current = old
		}
	}
	return out, nil
}

package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func progressAncestor(ctx context.Context, repo, ancestor, head string) bool {
	if ancestor == "" || head == "" {
		return false
	}
	if ancestor == head {
		return true
	}
	_, err := git(ctx, repo, nil, "merge-base", "--is-ancestor", ancestor, head)
	return err == nil
}

// The same Git graph is checked in staging before writing and in the
// project repository when handing progress back to another claimant.
func verifyParallelProgressGraph(ctx context.Context, repo string, meta p.ProgressCommitMeta) error {
	resume := meta.ResumeHead()
	seen := make(map[string]bool)
	requireCommit := func(oid, role string) error {
		if oid == "" || seen[oid] {
			return nil
		}
		kind, err := git(ctx, repo, nil, "cat-file", "-t", oid)
		if err != nil || kind != "commit" {
			return fmt.Errorf("%s is not a commit", role)
		}
		seen[oid] = true
		return nil
	}
	for _, v := range []struct{ oid, role string }{
		{meta.Base, "baseline"}, {meta.Start, "starting point"}, {resume, "resume head"},
	} {
		if err := requireCommit(v.oid, v.role); err != nil {
			return err
		}
	}
	if !progressAncestor(ctx, repo, meta.Base, resume) || !progressAncestor(ctx, repo, meta.Start, resume) {
		return errors.New("resume head does not preserve its baseline and starting commit")
	}
	for _, worker := range meta.Workers {
		for _, v := range []struct{ oid, role string }{
			{worker.Start, "Worker start"}, {worker.Head, "Worker head"}, {worker.AdoptedBy, "adoption revision"},
		} {
			if err := requireCommit(v.oid, v.role); err != nil {
				return err
			}
		}
		if !progressAncestor(ctx, repo, worker.Start, worker.Head) {
			return errors.New("Worker head does not preserve its recorded start")
		}
		if worker.AdoptedBy != "" && (!progressAncestor(ctx, repo, worker.Head, worker.AdoptedBy) ||
			!progressAncestor(ctx, repo, worker.AdoptedBy, meta.Candidate)) {
			return errors.New("Worker adoption is outside the integrated candidate history")
		}
	}
	return verifyNoProgressHistory(ctx, repo, meta.Base, meta.Parents()...)
}

// Examine the new history in one Git traversal. The marker must appear
// in the subject of an empty-tree commit, so mentions in code commit
// bodies and ordinary empty-tree commits remain valid.
func verifyNoProgressHistory(ctx context.Context, repo, base string, heads ...string) error {
	args := []string{"log", "--no-show-signature", "--no-notes", "--format=%T %s", "--grep=^" + p.ProgressMessageType + " "}
	args = append(args, heads...)
	if base != "" {
		args = append(args, "^"+base)
	}
	out, err := git(ctx, repo, nil, append(args, "--")...)
	if err != nil {
		return fmt.Errorf("inspect candidate history: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, p.EmptyTreeOID+" "+p.ProgressMessageType+" ") {
			return errors.New("code history contains an internal development progress commit")
		}
	}
	return nil
}

type progressSource struct {
	session, member string
	delegation      int
}

func sourceOf(worker p.ProgressWorker) progressSource {
	return progressSource{worker.Session, worker.Member, worker.Delegation}
}

func (s *Server) verifyParallelProgressUpdate(ctx context.Context, repo string, j p.Job, previous, next p.ProgressCommitMeta) error {
	resume := next.ResumeHead()
	anchor := j.Head
	if anchor == "" && j.Progress != nil {
		anchor = j.Progress.Candidate
		if anchor == "" {
			anchor = j.Progress.Start
		}
	}
	if anchor == "" {
		anchor = j.Base
	}
	if !progressAncestor(ctx, repo, anchor, resume) {
		return errors.New("resume head does not preserve the claimed starting commit")
	}
	if oldResume := previous.ResumeHead(); oldResume != "" && !progressAncestor(ctx, repo, oldResume, resume) {
		return errors.New("snapshot would discard the confirmed resume head")
	}
	before := make(map[progressSource]p.ProgressWorker, len(previous.Workers))
	after := make(map[progressSource]p.ProgressWorker, len(next.Workers))
	for _, worker := range next.Workers {
		after[sourceOf(worker)] = worker
	}
	for _, worker := range previous.Workers {
		source := sourceOf(worker)
		before[source] = worker
		if _, exists := after[source]; !exists && worker.AdoptedBy == "" && !progressAncestor(ctx, repo, worker.Head, j.Head) {
			return errors.New("snapshot would discard a pending Worker head")
		}
	}

	session := p.RunSession(j.Claim)
	var newSources, handoffs []p.ProgressWorker
	for _, worker := range next.Workers {
		prior, known := before[sourceOf(worker)]
		if !known {
			if worker.Session != session {
				return errors.New("unknown Worker source from an earlier session")
			}
			if !progressAncestor(ctx, repo, anchor, worker.Start) {
				return errors.New("Worker start is outside the claimed history")
			}
			newSources = append(newSources, worker)
		} else {
			if prior.Start != worker.Start || prior.Head != worker.Head &&
				(worker.Session != session || prior.HandedBack || !progressAncestor(ctx, repo, prior.Head, worker.Head)) {
				return errors.New("snapshot changes a confirmed Worker source or discards its head")
			}
			if prior.HandedBack && !worker.HandedBack || prior.AdoptedBy != "" && prior.AdoptedBy != worker.AdoptedBy {
				return errors.New("snapshot reverses a confirmed Worker handoff or adoption")
			}
		}
		if worker.HandedBack && !prior.HandedBack {
			if worker.Session != session {
				return errors.New("Worker handoff was not confirmed in its original session")
			}
			handoffs = append(handoffs, worker)
		}
	}
	return s.verifyWorkerProgressEvidence(ctx, j, session, newSources, handoffs)
}

func (s *Server) verifyWorkerProgressEvidence(ctx context.Context, j p.Job, session string, sources, handoffs []p.ProgressWorker) error {
	if len(sources) == 0 && len(handoffs) == 0 {
		return nil
	}
	events, err := s.LogsQuery(ctx, p.LogQuery{Project: j.Project.Name, Issue: j.Issue.ID, Session: session})
	if err != nil {
		return fmt.Errorf("read Worker source evidence: %w", err)
	}
	type handedBackHead struct {
		source progressSource
		head   string
	}
	assignments := make(map[progressSource]bool)
	returns := make(map[handedBackHead]bool)
	for _, event := range events {
		switch {
		case event.Kind == "assign" && event.Agent == "lead" && event.Role == "lead":
			assignments[progressSource{session, event.To, event.Delegation}] = true
		case event.Kind == "done" && event.Role == "worker":
			var head string
			if n := len(event.Commits); n != 0 {
				head = event.Commits[n-1]
			}
			returns[handedBackHead{progressSource{session, event.Agent, event.Delegation}, head}] = true
		}
	}
	for _, worker := range sources {
		if !assignments[sourceOf(worker)] {
			return errors.New("Worker source has no confirmed delegation in this claim")
		}
	}
	for _, worker := range handoffs {
		head := worker.Head
		if head == worker.Start {
			head = ""
		}
		if !returns[handedBackHead{sourceOf(worker), head}] {
			return errors.New("Worker handoff does not match the recorded result")
		}
	}
	return nil
}

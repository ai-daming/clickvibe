package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The ref transaction was attempted, or succeeded before Finish failed.
// Its HTTP response must not invite a fallback Finish.
type checkpointOutcomeError struct{ cause error }

func (e *checkpointOutcomeError) Error() string { return e.cause.Error() }
func (e *checkpointOutcomeError) Unwrap() error { return e.cause }

// Caller holds the issue lock. The checkpoint authorizes resumption from
// the integrated commit. Review history remains in Rounds and the ready
// receipt is withdrawn, so no approval of the checkpoint is inferred.
func (s *Server) saveCheckpoint(ctx context.Context, key string, pr p.Project, l lease, r p.Result, incoming *candidateTransfer, d *decision) error {
	j := l.Job
	if !p.GitOID(r.Head) || !p.GitOID(r.CheckpointBase) {
		return errors.New("checkpoint: invalid candidate or baseline revision")
	}
	if !strings.HasPrefix(j.Branch, "clickvibe/") || j.Branch == pr.Base || slices.Contains(pr.ProtectedBranches, j.Branch) {
		return errors.New("checkpoint: refusing protected task branch")
	}
	// The checkpoint baseline must be one the Server already has. Only
	// candidate commits are introduced by the bundle, never the authority
	// for their baseline.
	if kind, err := git(ctx, pr.Path, nil, "cat-file", "-t", r.CheckpointBase); err != nil || kind != "commit" {
		return errors.New("checkpoint: baseline commit is absent from the project")
	}
	candidate := pr
	if incoming != nil {
		var err error
		candidate, err = incoming.stage(ctx, pr, j, r.Head)
		if err != nil {
			return fmt.Errorf("checkpoint: %w", err)
		}
	} else if j.Head != r.Head {
		return errors.New("checkpoint: new candidate requires its Git bundle")
	}
	if kind, err := git(ctx, candidate.Path, nil, "cat-file", "-t", r.Head); err != nil || kind != "commit" {
		return errors.New("checkpoint: candidate is not a commit")
	}
	if err := verify(ctx, candidate, r.Head, r.CheckpointBase); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if r.Head == j.Base {
		return errors.New("checkpoint: candidate is the claimed target baseline")
	}
	anchor := j.Head
	if anchor == "" {
		anchor = j.Base
	}
	if _, err := git(ctx, candidate.Path, nil, "merge-base", "--is-ancestor", anchor, r.Head); err != nil {
		return errors.New("checkpoint: candidate does not preserve the claimed starting commit")
	}
	ref := "refs/heads/" + j.Branch
	previous := j.Head
	if l.BranchMissing {
		previous = ""
	}
	// Detect an already moved ref before installing the pack. The Git
	// transaction also compares both refs against their expected values.
	actual, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return fmt.Errorf("checkpoint: read task branch: %w", err)
	}
	if actual != previous {
		return errors.New("checkpoint: task branch changed since claim")
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	if err := incoming.promote(ctx, pr); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	d.Branch = j.Branch
	d.Ready = nil
	if d.Handoff == nil || d.Handoff.Head != r.Head || d.Handoff.Base != r.CheckpointBase {
		d.Handoff = &p.Handoff{
			Reason: "已保存中途退出时的集成候选，供下一轮续接。", Head: r.Head, Base: r.CheckpointBase,
			Summary: p.ExecutionDiagnosticText(r.Summary, key, pr.Path, s.root),
		}
	}
	rev, err := d.writeBlob(ctx, pr)
	if err != nil {
		return fmt.Errorf("checkpoint: write handoff: %w", err)
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	// Both refs become visible together. A failed decision write cannot
	// leave a new task tip paired with an unrelated old handoff.
	zero := strings.Repeat("0", len(rev))
	expected := func(oid string) string {
		if oid == "" {
			return zero
		}
		return oid
	}
	input := fmt.Sprintf("update %s\x00%s\x00%s\x00update %s\x00%s\x00%s\x00",
		ref, r.Head, expected(previous), decisionRef(j.Issue.ID), rev, expected(d.revision))
	if _, err := git(ctx, pr.Path, []byte(input), "update-ref", "--no-deref", "--stdin", "-z"); err != nil {
		// Read both refs under the issue lock. A lost acknowledgement
		// should neither replay the write nor misreport a saved checkpoint.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		saved, readErr := readDecision(readCtx, pr, j.Issue.ID)
		tip, tipErr := git(readCtx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", ref)
		switch {
		case readErr == nil && tipErr == nil && saved.revision == rev && tip == r.Head:
			// The saved state confirms the transaction.
		case readErr == nil && tipErr == nil && saved.revision == d.revision && (tip != r.Head || tip == previous):
			return fmt.Errorf("checkpoint: update task ref and handoff: %w", err)
		default:
			return &checkpointOutcomeError{cause: fmt.Errorf("checkpoint: task ref and handoff update outcome unconfirmed: %w", err)}
		}
	}
	d.revision = rev
	return nil
}

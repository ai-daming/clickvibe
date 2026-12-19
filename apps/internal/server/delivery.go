package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The target may advance between claim and review. Verify ancestry against
// the reviewed commit and compare it to the actual branch before publishing.
// Running project commands must not block heartbeats or other projects.
func (s *Server) Finish(ctx context.Context, key string, r p.Result) error {
	j, err := s.current(key, true)
	if err != nil {
		return err
	}
	if r.Status == "ready" {
		if e := validate(j, r); e != nil {
			return e
		}
		if e := verify(ctx, j.Project, r.Head, r.Review.Base); e != nil {
			return e
		}
		if len(j.Project.Checks) > 0 && strings.TrimSpace(r.Evidence) == "" {
			return errors.New("submission: missing required verification evidence")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err = s.current(key, true); err != nil {
		return err
	}
	pr := j.Project
	i := j.Issue
	h := s.hosts[pr.Name]
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil {
		return err
	}
	if d.Hold != "" {
		return ErrStale
	}
	// While a body write is unresolved the acceptance basis may be changing:
	// a ready candidate must not publish until the result is checked. A
	// failure or progress report may still pass.
	if r.Status == "ready" && d.Proposal != nil && d.Proposal.Status == "applying" {
		return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
	}
	// A late human comment, including one posted directly on the host,
	// must not be silently overwritten by a result that never saw it.
	comments, err := teamComments(ctx, h, i.ID, d)
	if err != nil {
		return err
	}
	latest := p.Transcript(comments)
	if latest != j.Feedback && r.FeedbackDigest != p.FeedbackDigest(latest) {
		return s.release(key, i, &d)
	}
	if r.Status != "ready" {
		switch r.Status {
		case "failed", "needs_input", "no_changes":
		default:
			return errors.New("unknown execution result")
		}
		if r.Status == "needs_input" && d.Proposal != nil && d.Proposal.Status == "" && d.Proposal.Question != "" {
			// The run is ending on the ask that carried the proposal: the
			// needs_input hold now waits on that proposal, so deciding it
			// later releases exactly this wait.
			if _, started, question := s.ownership(pr.Name, i.ID); started && question == d.Proposal.Question {
				d.Proposal.Waiting = true
			}
		}
		d.Hold = "needs_input"
		d.Detail = r.Status + ": " + r.Summary
		if e := d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		return s.release(key, i, &d)
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return e
	}
	if err := s.eligible(ctx, pr, fresh); err != nil {
		_ = s.release(key, fresh, &d)
		return fmt.Errorf("submission: %w", err)
	}
	base, e := h.Base(ctx)
	if e != nil {
		return e
	}
	if err := currentHead(ctx, pr, j.Branch, r.Head); err != nil {
		return err
	}
	if digest(fresh) != j.Digest {
		defer s.release(key, i, &d)
		return returnToLead(ctx, pr, i, &d, issueEdited)
	}
	if base != r.Review.Base {
		defer s.release(key, i, &d)
		return returnToLead(ctx, pr, i, &d, targetMoved)
	}
	needsApproval, e := protected(ctx, pr, base, r.Head)
	if e != nil {
		return e
	}
	old, e := h.Lookup(ctx, i.ID, j.Branch)
	if e != nil {
		return e
	}
	if old.Merged || old.Closed {
		return errors.New("submission: existing PR closed externally")
	}
	if old.ID != j.PriorPR.ID || (old.Head != j.PriorPR.Head && old.Head != r.Head) {
		return errors.New("submission: PR head changed externally")
	}
	if r.Spec != "" {
		// Keep the decision's plan identical to the delivered one and bound
		// to the delivered issue version (j.Digest == digest(fresh) here).
		d.Spec, d.SpecDigest = r.Spec, j.Digest
	}
	d.Delivery = &delivery{Policy: policy(pr), Review: r.Review, PR: p.PR{Branch: j.Branch, Head: r.Head, Base: base}, Evidence: r.Evidence, Spec: r.Spec, Summary: r.Summary, Pending: "publish", Authorized: !needsApproval}
	d.Hold = "needs_input"
	d.Detail = "Checking PR publication"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	defer s.release(key, i, &d)
	published, e := h.Publish(ctx, i, j.Branch, r.Head, base, r.Summary)
	if errors.Is(e, p.ErrBaseChanged) {
		return returnToLead(ctx, pr, i, &d, targetMoved)
	}
	if e != nil {
		actual, readErr := h.Lookup(ctx, i.ID, j.Branch)
		if readErr != nil || actual.ID == "" || actual.Head != r.Head || actual.Merged {
			return s.uncertain(pr, i, &d, e)
		}
		published = actual
	}
	return s.review(ctx, pr, i, &d, published)
}

func validate(j p.Job, r p.Result) error {
	v := r.Review
	if v.Decision != "approve" || v.Digest != j.Digest || v.Base == "" || v.Head != r.Head || strings.TrimSpace(v.Message) == "" {
		return errors.New("submission: need independent approval for exact candidate, base and issue")
	}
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
	d.Hold = "needs_input"
	d.Detail = d.Delivery.Pending + ": " + Safe(cause)
	if e := d.save(context.Background(), pr, i.ID); e != nil {
		return errors.Join(e, cause)
	}
	return fmt.Errorf("delivery %s: %w", d.Delivery.Pending, cause)
}
func (s *Server) review(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR) error {
	x := d.Delivery
	if actual.ID == "" || actual.Head != x.Review.Head || actual.Merged || actual.Closed || actual.Branch != x.PR.Branch {
		return s.uncertain(pr, i, d, errors.New("unexpected published candidate"))
	}
	x.PR = actual
	x.Pending = "review"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	if e := s.hosts[pr.Name].RecordReview(ctx, x.PR, x.Review); e != nil {
		return s.uncertain(pr, i, d, e)
	}
	return s.afterReview(ctx, pr, i, d)
}
func (s *Server) afterReview(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	x.Pending = ""
	d.Hold = "approval"
	d.Detail = x.Summary
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	if !x.Authorized {
		return nil
	}
	return s.land(ctx, pr, i, d)
}

const (
	targetMoved = "目标分支已推进，等待重新集成、测试和评审。"
	issueEdited = "Issue 已更新。请对照最新需求检查任务分支，决定是否调整实现，已有成果可直接送审。"
)

// Keep the task branch, but never reuse approval of an earlier candidate.
func returnToLead(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	d.Delivery = nil
	d.Hold = ""
	d.Detail = reason
	return d.save(ctx, pr, i.ID)
}

func (s *Server) land(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	if d.Proposal != nil && d.Proposal.Status == "applying" {
		return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
	}
	x := d.Delivery
	h := s.hosts[pr.Name]
	if x.Policy != policy(pr) {
		x.Pending = ""
		x.Authorized = false
		d.Hold = "needs_input"
		d.Detail = "项目交付规则已变更，请按新规则重新执行检查和评审。"
		return d.save(ctx, pr, i.ID)
	}
	if !x.Authorized || x.Review.Decision != "approve" {
		return errors.New("missing approval")
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return e
	}
	if digest(fresh) != x.Review.Digest {
		return returnToLead(ctx, pr, i, d, issueEdited)
	}
	if e = s.eligible(ctx, pr, fresh); e != nil {
		return e
	}
	base, e := h.Base(ctx)
	if e != nil {
		return e
	}
	if base != x.Review.Base {
		return returnToLead(ctx, pr, i, d, targetMoved)
	}
	actual, e := h.Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		return e
	}
	if actual.ID != x.PR.ID || actual.Head != x.Review.Head || actual.Branch != x.PR.Branch || actual.Merged || actual.Closed {
		return errors.New("delivery: PR changed or already merged externally")
	}
	if err := currentHead(ctx, pr, x.PR.Branch, x.Review.Head); err != nil {
		return err
	}
	if err := verify(ctx, pr, x.Review.Head, base); err != nil {
		return err
	}
	x.Pending = "merge"
	d.Hold = "needs_input"
	d.Detail = "Checking merge"
	if e = d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	writeErr := h.Merge(ctx, x.PR)
	if errors.Is(writeErr, p.ErrBaseChanged) {
		return returnToLead(ctx, pr, i, d, targetMoved)
	}
	// CIState is only returned before the adapter issues a merge.
	var ci interface{ CIState() string }
	if errors.As(writeErr, &ci) {
		d.Detail = "hosted checks: " + Safe(writeErr)
		x.Pending = ""
		if ci.CIState() == "pending" {
			x.Pending = "checks"
			d.Hold = "blocked"
		} else if ci.CIState() == "failed" {
			return returnToLead(ctx, pr, i, d, d.Detail)
		}
		return d.save(ctx, pr, i.ID)
	}
	actual, e = h.Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil || !actual.Merged || actual.ID != x.PR.ID || actual.Head != x.Review.Head {
		return s.uncertain(pr, i, d, errors.Join(writeErr, e, errors.New("merge not confirmed")))
	}
	return s.afterMerge(ctx, pr, i, d)
}
func (s *Server) afterMerge(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	h := s.hosts[pr.Name]
	x := d.Delivery
	x.PR.Merged = true
	if d.Partial != "" {
		d.Hold = "paused"
		d.Detail = "Partial delivery: " + d.Partial
		x.Pending = ""
		return d.save(ctx, pr, i.ID)
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return s.uncertain(pr, i, d, e)
	}
	if !fresh.Closed {
		if digest(fresh) != x.Review.Digest {
			return s.uncertain(pr, i, d, errors.New("issue changed after merge"))
		}
		x.Pending = "close"
		if e = d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		writeErr := h.Close(ctx, i.ID)
		actual, readErr := h.Get(ctx, i.ID)
		if readErr != nil || !actual.Closed {
			return s.uncertain(pr, i, d, errors.Join(writeErr, readErr, errors.New("issue closure not confirmed")))
		}
	}
	d.Hold = "closed"
	d.Detail = x.Summary
	x.Pending = ""
	return d.save(ctx, pr, i.ID)
}

// Only move past a pending write when the provider confirms its effect.
// An ambiguous response never results in a second blind write.
func (s *Server) recover(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	actual, e := s.hosts[pr.Name].Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		return e
	}
	if actual.Head != x.Review.Head || actual.ID == "" || (x.PR.ID != "" && x.PR.ID != actual.ID) {
		return errors.New("pending write: candidate not confirmed")
	}
	if x.Pending == "" || x.Pending == "checks" || x.Pending == "merge" {
		if reconciler, ok := s.hosts[pr.Name].(interface {
			ReconcileMerge(context.Context, string, p.PR) (p.PR, error)
		}); ok && !actual.Merged {
			actual, e = reconciler.ReconcileMerge(ctx, i.ID, x.PR)
			if e != nil {
				return e
			}
		}
		if actual.Merged && actual.ID == x.PR.ID && actual.Head == x.Review.Head {
			if !x.Authorized {
				x.Summary = "External merge: " + x.Summary
			}
			return s.afterMerge(ctx, pr, i, d)
		}
	}
	if !actual.Merged && !actual.Closed && (x.Pending == "" || x.Pending == "publish") && digest(i) != x.Review.Digest {
		return returnToLead(ctx, pr, i, d, issueEdited)
	}
	switch x.Pending {
	case "checks":
		return s.land(ctx, pr, i, d)
	case "review":
		reader, ok := s.hosts[pr.Name].(interface {
			ReviewRecorded(context.Context, p.PR, p.Review) (bool, error)
		})
		if !ok {
			return errors.New("cannot verify pending review")
		}
		found, e := reader.ReviewRecorded(ctx, x.PR, x.Review)
		if e != nil {
			return e
		}
		if !found {
			return errors.New("pending review: confirmation missing")
		}
		return s.afterReview(ctx, pr, i, d)
	case "publish":
		return s.review(ctx, pr, i, d, actual)
	case "merge", "close":
		if actual.ID == x.PR.ID && actual.Merged {
			if x.Pending == "close" && !i.Closed {
				return errors.New("pending close: verify issue status")
			}
			return s.afterMerge(ctx, pr, i, d)
		}
	}
	return nil
}

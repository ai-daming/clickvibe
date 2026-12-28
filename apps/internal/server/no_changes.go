package server

import (
	"context"
	"errors"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only a versioned conclusion about the original checkout can settle an
// issue. Legacy reports and unfinished candidates retain their recovery path.
func canFinishUnchanged(j p.Job, r p.Result, d *decision) bool {
	return r.Status == "no_changes" && (r.IssueTitle != "" || r.IssueBody != "") && strings.TrimSpace(r.Summary) != "" &&
		j.Head == "" && j.PriorPR.ID == "" && j.Progress == nil && d.Partial == "" && d.Proposal == nil && d.Delivery == nil
}

func (s *Server) unchangedBasis(ctx context.Context, pr p.Project, j p.Job) (bool, error) {
	if policy(j.Project) != policy(pr) {
		return false, nil
	}
	base, err := s.projectBase(ctx, pr)
	if err != nil || base != j.Base {
		return false, err
	}
	old, err := s.hosts[pr.Name].Lookup(ctx, j.Issue.ID, j.Branch)
	return old.ID == "", err
}

// A no-change conclusion closes only the issue. Keep the close receipt
// separate from a merged PR so history never reports a code delivery.
func (s *Server) closeUnchanged(ctx context.Context, pr p.Project, i p.Issue, d *decision, summary string) error {
	d.Wait = nil
	d.Hold = "blocked"
	d.Detail = "正在核对无需改动的工单关闭结果"
	d.Delivery = &delivery{Issue: i.ID, Pending: "close", Summary: p.Diagnostic(summary)}
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	s.auditOpen(pr, i, d, "close", "已核实无需改动，关闭工单")
	h := s.hosts[pr.Name]
	err := h.Close(ctx, i.ID)
	actual, readErr := h.Get(ctx, i.ID)
	if readErr != nil || !actual.Closed {
		cause := Safe(errors.Join(err, readErr, errors.New("issue closure not confirmed")))
		s.auditWriteUnconfirmed(pr, i, d, "close", cause)
		return s.armWait(ctx, pr, i, d, "close", cause, proofWritten)
	}
	return s.confirmUnchanged(ctx, pr, actual, d)
}

// Only read back the earlier write, including after a restart.
func (s *Server) confirmUnchanged(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	if !i.Closed {
		return s.armWait(ctx, pr, i, d, "close", "工单关闭结果尚未确认", proofWritten)
	}
	s.auditConfirmed(pr, i, d, "close", "无需改动，工单已关闭")
	d.Hold = "closed"
	d.Detail = "无需改动，工单已关闭。" + d.Delivery.Summary
	d.Result = &p.ResultFact{Kind: p.ResultNoChanges, Detail: d.Delivery.Summary}
	d.Delivery = nil
	d.Wait = nil
	return d.save(ctx, pr, i.ID)
}

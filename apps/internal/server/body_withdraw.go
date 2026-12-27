package server

import (
	"context"
	"errors"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var errProposalApplying = errors.New("正文修改写入尚未核对完成，无法撤回")

// Only the proposing run can retire its suggestion. Older records without
// a run identity remain available through the existing human decision path.
func (s *Server) pendingProposal(ctx context.Context, key string) (p.Proposal, error) {
	j, err := s.current(key, false)
	if err != nil {
		return p.Proposal{}, err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return p.Proposal{}, err
	}
	if d.Proposal == nil || d.Proposal.Session != p.RunSession(key) {
		return p.Proposal{}, nil
	}
	if d.Proposal.Status != "" {
		return p.Proposal{}, errProposalApplying
	}
	return *itemProposal(&d), nil
}

func (s *Server) withdrawProposal(ctx context.Context, key, id string) error {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	pr := j.Project
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		return err
	}
	if id == "" || d.Proposal == nil || d.Proposal.ID != id || d.Proposal.Session != p.RunSession(key) {
		return errors.New("当前运行没有这份待撤回的正文修改提案")
	}
	if d.Proposal.Status != "" {
		return errProposalApplying
	}
	d.Proposal = nil
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		return err
	}
	s.progressChanged(pr.Name, j.Issue, false)
	s.announce(key, "withdraw-"+id, s.item(pr.Name, j.Issue, d), "Lead 已撤回正文修改提案，工单正文保持不变。")
	return nil
}

package server

import (
	"context"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Two independent merges of the same parents can differ only in commit
// metadata. Start the next review at the PR tip in that case. Never rebind
// the earlier review, and never replace a branch that advanced in between.
func alignMerge(ctx context.Context, pr p.Project, host p.Host, branch, head string, remote p.PR) (string, error) {
	if remote.ID == "" || remote.Branch != branch || remote.Head == head || !p.GitOID(remote.Head) || !p.GitOID(head) || remote.Merged || remote.Closed {
		return head, nil
	}
	identity := func(sha string) (string, error) {
		return git(ctx, pr.Path, nil, "show", "-s", "--format=%T %P", sha, "--")
	}
	local, err := identity(head)
	if err != nil || len(strings.Fields(local)) != 3 {
		return head, err
	}
	if reader, ok := host.(interface {
		FetchCommit(context.Context, string) error
	}); ok {
		if err := reader.FetchCommit(ctx, remote.Head); err != nil {
			return head, err
		}
	}
	other, err := identity(remote.Head)
	if err != nil || other != local {
		return head, err
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "refs/heads/"+branch, remote.Head, head); err != nil {
		return head, err
	}
	return remote.Head, nil
}

func (s *Server) changedCandidate(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR) error {
	cause := p.Diagnostic(fmt.Sprintf("pending write unconfirmed: PR id %s head %s", actual.ID, actual.Head))
	return s.returnToLead(ctx, pr, i, d, "候选 PR 在交付确认期间被外部改动（"+cause+"），退回独立核对。")
}

// Surface only work that the receipt scan can advance. A post-merge
// requirement change cannot be resolved by waiting for a receipt.
func reconcilingDelivery(d *decision, i p.Issue) bool {
	x := d.Delivery
	if d.Hold != "needs_input" || x == nil || x.Issue != i.ID || preMergeHold(d) || d.Proposal != nil {
		return false
	}
	if x.PR.Merged && x.Review.Digest != "" && digest(i) != x.Review.Digest {
		return false
	}
	switch x.Pending {
	case "publish", "review", "merge", "close", "gate", "checks":
		return true
	}
	return false
}

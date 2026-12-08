package github

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

// prMetadataFields is the narrow evidence read backing Lead GitHub metadata
// delivery: PR identity, lifecycle state and title. It deliberately omits
// the body, mergeability and required-check evidence: metadata reads never
// consume required-check queries and never substitute for the delivery body
// read.
const prMetadataFields = "number,url,title,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository"

// GetPRMetadata reads the identity, lifecycle state and title of one known
// PR. It is a pure read: the read-only wrapper may retry transient failures,
// and it never queries required-check rollup data.
func (c *Client) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	p, err := c.viewPR(ctx, repo, number, prMetadataFields)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if p.crossRepository() {
		return merge.PullRequest{}, fmt.Errorf("PR #%d head belongs to a different repository", number)
	}
	pr := p.toPR()
	switch pr.State {
	case "open", "closed", "merged":
		return pr, nil
	default:
		return merge.PullRequest{}, fmt.Errorf("PR #%d has invalid lifecycle state", number)
	}
}

// UpdateIssueBody sets the issue body with one single-shot PATCH. The caller
// owns reconciliation: an uncertain outcome is reconciled by an
// authoritative read before any replay.
func (c *Client) UpdateIssueBody(ctx context.Context, repo config.Repo, number int, body string) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("update issue body: invalid GitHub repository identity")
	}
	if number <= 0 {
		return fmt.Errorf("update issue body requires a positive issue number")
	}
	if _, err := c.api(ctx, repo, issueEndpoint(repo, number), "--method", "PATCH", "-f", "body="+body); err != nil {
		return fmt.Errorf("update issue %s#%d body: %w", repo.Repo, number, err)
	}
	return nil
}

// UpdatePRTitle sets the PR title with one single-shot gh pr edit. The
// caller owns reconciliation and read-back.
func (c *Client) UpdatePRTitle(ctx context.Context, repo config.Repo, number int, title string) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("update PR title: invalid GitHub repository identity")
	}
	if number <= 0 {
		return fmt.Errorf("update PR title requires a PR number")
	}
	if _, err := c.run(ctx, repo, "pr", "edit", strconv.Itoa(number), "--repo", repoSlug(repo), "--title="+title); err != nil {
		return fmt.Errorf("update PR #%d title: %w", number, err)
	}
	return nil
}

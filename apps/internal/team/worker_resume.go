package team

import (
	"context"
	"fmt"
	"strings"
)

// Reopen the member's own clone. Never reset or replace private edits.
// A reply may carry forward only an unchanged, still applicable delivery.
func (t *team) resumeCheckout(ctx context.Context, m *member, base string, prior workResult) (head string, reusable bool, err error) {
	readHead := func() (string, error) {
		raw, e := privateGit(ctx, m.wt, "", "rev-parse", "--verify", "HEAD^{commit}")
		if e != nil {
			return "", e
		}
		sha := strings.TrimSpace(raw)
		if !fullGitSHA(sha) {
			return "", fmt.Errorf("invalid worker HEAD")
		}
		return sha, nil
	}
	head, err = readHead()
	if err != nil {
		return "", false, err
	}
	status, err := privateGit(ctx, m.wt, "", "status", "--porcelain")
	if err != nil {
		return "", false, err
	}
	// The captured head stays bound to the result even after adoption
	// clears the list of commits still waiting for integration.
	if prior.head != "" && prior.head != head {
		if _, err := privateGit(ctx, m.wt, "", "merge-base", "--is-ancestor", prior.head, head); err != nil {
			return "", false, fmt.Errorf("prior worker commit %s no longer verified in checkout: %w", short(prior.head), err)
		}
	}
	reusable = strings.TrimSpace(status) == "" && head == prior.head && (base == prior.base || prior.adopted)
	if base != prior.base && head != base {
		// Shared clones see the project's objects. Git refuses a merge that
		// would overwrite local work. Keep the checkout for reconciliation.
		if _, err := privateGit(ctx, m.wt, "", "merge", "--no-overwrite-ignore", "--ff", "--no-edit", base); err != nil {
			return "", false, fmt.Errorf("preserved checkout, cannot merge current base %s: %w", short(base), err)
		}
		head, err = readHead()
		if err != nil {
			return "", false, err
		}
	}
	return head, reusable, nil
}

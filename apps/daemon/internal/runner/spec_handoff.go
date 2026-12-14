package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (engine *Engine) taskSpecContext(ctx context.Context, task *store.Task, current issue.Issue, base string) (string, error) {
	job, err := engine.Store.ReadSpec(ctx, task.IssueKey)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read task spec: %w", err)
	}
	return specHandoff(job, current, base)
}

func specHandoff(job store.SpecJob, current issue.Issue, base string) (string, error) {
	if job.Status != store.SpecAdmitted {
		return "", errors.New("read task spec: analysis not admitted")
	}
	result := job.Result
	if result.Status == "" {
		return "", nil
	}
	if result.Status != store.SpecReady || job.CreateOnly || result.IssueDigest == "" || result.BaseSHA == "" || result.Specification == "" {
		return "", errors.New("read task spec: incomplete admission snapshot")
	}
	if result.IssueDigest != store.SpecIssueDigest(current.Title, current.Body) {
		return "\n\nThe prior Spec was superseded by an Issue edit. Use the current Issue body, recheck affected scope, implementation and verification before continuing, and ask if a business decision is missing. Do not rely on prior approval for changed requirements.\n", nil
	}
	var index struct {
		Evidence []struct {
			Path string `json:"path"`
			Fact string `json:"fact"`
		} `json:"evidence"`
	}
	if len(result.Details) > 0 {
		if err := json.Unmarshal(result.Details, &index); err != nil {
			return "", fmt.Errorf("read spec evidence: %w", err)
		}
	}
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "\n\n## Read-only Spec (generation %d, input %d, Issue %s, source %s)\nThe Issue body is the acceptance contract. This evidence explains it, never authorizes an edit or enlarges scope. Only pass relevant evidence to each worker.\n%s\n", job.Generation, job.InputRevision, result.IssueDigest, result.BaseSHA, result.Specification)
	for _, item := range index.Evidence {
		fmt.Fprintf(&prompt, "- %s: %s\n", item.Path, item.Fact)
	}
	if base != result.BaseSHA {
		fmt.Fprintf(&prompt, "Current base %s differs from the Spec source. Recheck affected evidence against the current checkout.\n", base)
	}
	return prompt.String(), nil
}

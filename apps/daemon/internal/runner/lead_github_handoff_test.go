package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type leadGitHubHandoffHost struct {
	*strictPRHost
	issueBody  string
	issueEdits int
	titleEdits int
}

func (h *leadGitHubHandoffHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	issue, err := h.strictPRHost.GetIssue(ctx, repo, key)
	issue.Body = h.issueBody
	return issue, err
}

func (h *leadGitHubHandoffHost) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.strictPRHost.GetPR(ctx, repo, number)
}

func (h *leadGitHubHandoffHost) UpdateIssueBody(_ context.Context, repo config.Repo, number int, body string) error {
	if repo.Repo != "testorg/project" || number != 1 {
		return fmt.Errorf("unexpected Issue body edit: %s#%d", repo.Repo, number)
	}
	h.issueEdits++
	h.issueBody = body
	return nil
}

func (h *leadGitHubHandoffHost) UpdatePRTitle(_ context.Context, repo config.Repo, number int, title string) error {
	if repo.Repo != "testorg/project" || number != h.pr.Number {
		return fmt.Errorf("unexpected PR title edit: %s#%d", repo.Repo, number)
	}
	h.titleEdits++
	h.pr.Title = title
	return nil
}

func TestLeadOwnsMetadataHandoffAfterReviewWait(t *testing.T) {
	const oldBody = "## Goal\n\nHighlight non-default targets."
	const newBody = "## Goal\n\nHighlight explicit targets, even if they equal the default."
	const oldTitle = "Update docs"
	const newTitle = "Highlight explicit targets"
	const claimUpdated = "I think the issue text and pull request title are already updated."
	const authorizeUpdate = "Please update the issue text and pull request title to match the explicit-target rule."
	const prBody = "Document the verified explicit-target behavior"
	const titleOnlyReply = "Please shorten the PR title and keep the acceptance rules."
	const shortTitle = "Display explicit targets"

	f := newStrictFixture(t, "manual")
	host := &leadGitHubHandoffHost{strictPRHost: f.host, issueBody: oldBody}
	f.engine.GitHub = host
	f.engine.Guard = merge.New(host)

	var authorizationID int64
	var candidate string
	var calls []string
	f.engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		switch req.Role.Backend {
		case "codex":
			f.leadCalls++
			calls = append(calls, "lead")
			switch f.leadCalls {
			case 1:
				if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("explicit targets\n"), 0600); err != nil {
					return Result{}, err
				}
				return jsonLeadVerdict(map[string]any{"status": "done", "summary": "Integrated working candidate", "pr_body": prBody})
			case 2:
				if !strings.Contains(req.Prompt, claimUpdated) || !strings.Contains(req.Prompt, oldBody) {
					return Result{}, fmt.Errorf("Lead did not receive the human reply and current Issue text")
				}
				return jsonLeadVerdict(map[string]any{
					"status":  "answer",
					"summary": "The Issue and PR still show the prior text. The recorded blocker remains open.",
				})
			case 3:
				if !strings.Contains(req.Prompt, authorizeUpdate) || authorizationID == 0 ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Task attention for this human reply: %d.", authorizationID)) ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Current GitHub PR title (read back): %q.", oldTitle)) {
					return Result{}, fmt.Errorf("Lead did not receive the authorized change")
				}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Synchronize the confirmed acceptance and title", "pr_body": prBody,
					"github_edits": map[string]any{
						"attention_id": authorizationID,
						"issue_body":   map[string]string{"expected": oldBody, "desired": newBody},
						"pr_title":     map[string]string{"expected": oldTitle, "desired": newTitle},
					},
				})
			case 4:
				if !strings.Contains(req.Prompt, titleOnlyReply) {
					return Result{}, fmt.Errorf("Lead did not receive title-only feedback")
				}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Shorten the title",
					"github_edits": map[string]any{
						"attention_id": authorizationID,
						"pr_title":     map[string]string{"expected": newTitle, "desired": shortTitle},
					},
				})
			}
		case "claude":
			f.reviews++
			calls = append(calls, "reviewer")
			head := f.git(req.WorkDir, "rev-parse", "HEAD")
			if f.reviews == 1 {
				candidate = head
				return jsonLeadVerdict(map[string]any{
					"decision": "WAIT", "baseline": head, "summary": "Old acceptance rule",
					"decisionBrief": "Synchronize the Issue contract and PR title.",
				})
			}
			if head != candidate || !strings.Contains(req.Prompt, newBody) ||
				!strings.Contains(req.Prompt, "PR Title: "+newTitle) ||
				host.issueEdits != 1 || host.titleEdits != 1 {
				return Result{}, fmt.Errorf("Reviewer was called without the confirmed metadata on the original candidate")
			}
			return jsonLeadVerdict(map[string]any{
				"decision": "APPROVE", "baseline": head, "breakerState": "NORMAL",
				"scopeAudit": "COMPLETE", "summary": "Current contract matches the reviewed candidate",
			})
		}
		return Result{}, fmt.Errorf("unexpected role or turn: %s", req.Role.Backend)
	})

	if task := f.dispatch(); task.State != store.NeedsInput {
		t.Fatalf("first review did not pause: %s", task.State)
	}
	f.hitl("reply", claimUpdated)
	if task := f.dispatch(); task.State != store.NeedsInput || f.leadCalls != 2 || f.reviews != 1 ||
		host.issueEdits != 0 || host.titleEdits != 0 {
		t.Fatalf("unconfirmed claim restarted review or wrote metadata: state=%s calls=%v writes=%d/%d",
			task.State, calls, host.issueEdits, host.titleEdits)
	}
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	authorizationID = attention.ID
	f.hitl("reply", authorizeUpdate)
	if task := f.dispatch(); task.State != store.ReadyToMerge ||
		f.leadCalls != 3 || f.reviews != 2 || host.published != 1 ||
		host.issueBody != newBody || host.pr.Title != newTitle || host.merged != 0 {
		t.Fatalf("authorized handoff did not reach independent approval: state=%s effect=%q cause=%q calls=%v published=%d writes=%d/%d",
			task.State, task.PendingEffect, task.ReconcileReason, calls, host.published, host.issueEdits, host.titleEdits)
	}
	attention, err = f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	authorizationID = attention.ID
	f.hitl("reply", titleOnlyReply)
	if task := f.dispatch(); task.State != store.ReadyToMerge || f.leadCalls != 4 || f.reviews != 2 ||
		host.pr.Title != shortTitle || host.titleEdits != 2 || host.bodyEdits != 0 || host.merged != 0 {
		t.Fatalf("title-only feedback did not retain the verified candidate: state=%s cause=%q calls=%v edits=%d/%d",
			task.State, task.ReconcileReason, calls, host.titleEdits, host.bodyEdits)
	}
}

func jsonLeadVerdict(verdict map[string]any) (Result, error) {
	encoded, err := json.Marshal(verdict)
	return Result{Text: string(encoded)}, err
}

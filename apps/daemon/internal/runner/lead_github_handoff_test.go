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
	issueBody      string
	issueEdits     int
	titleEdits     int
	issueReadbacks int
	titleReadbacks int
}

func (h *leadGitHubHandoffHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	issue, err := h.strictPRHost.GetIssue(ctx, repo, key)
	issue.Body = h.issueBody
	if h.issueEdits > h.issueReadbacks {
		h.issueReadbacks++
	}
	return issue, err
}

func (h *leadGitHubHandoffHost) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	if h.titleEdits > h.titleReadbacks {
		h.titleReadbacks++
	}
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

type metadataHandoffWorktrees struct {
	WorktreeManager
	pushes int
}

func (w *metadataHandoffWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, head string) error {
	w.pushes++
	return w.WorktreeManager.PushSHA(ctx, repo, ws, head)
}

func TestLeadOwnsMetadataHandoffAfterReviewWait(t *testing.T) {
	for _, carried := range []bool{false, true} {
		t.Run(fmt.Sprintf("carried=%t", carried), func(t *testing.T) {
			testLeadMetadataHandoff(t, carried)
		})
	}
}

func testLeadMetadataHandoff(t *testing.T, carried bool) {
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
	worktrees := &metadataHandoffWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = worktrees

	var authorizationID, authorizationTurn int64
	var candidate, commitCount string
	var calls []string
	f.engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		switch req.Role.Backend {
		case "codex":
			f.leadCalls++
			calls = append(calls, "lead")
			turn := f.leadCalls
			if carried && turn == 4 {
				if !strings.Contains(req.Prompt, "之后用短句汇报。") {
					return Result{}, fmt.Errorf("Lead did not receive the communication preference")
				}
				return jsonLeadVerdict(map[string]any{"status": "answer", "summary": "I’ll use short updates."})
			}
			if carried && turn > 4 {
				turn -= 2
			}
			switch turn {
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
				if (!carried || f.leadCalls == 3) && (!strings.Contains(req.Prompt, authorizeUpdate) || authorizationID == 0 ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Task attention for this human reply: %d.", authorizationID)) ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Current GitHub PR title (read back): %q.", oldTitle))) {
					return Result{}, fmt.Errorf("Lead did not receive the authorized change")
				}
				if carried && f.leadCalls == 3 {
					return jsonLeadVerdict(map[string]any{
						"status": "answer", "summary": "I understand the two requested edits.",
						"github_authorization": []string{"issue_body", "pr_title"},
					})
				}
				reference := map[string]any{"attention_id": authorizationID}
				if carried {
					if !strings.Contains(req.Prompt, "继续吧。") ||
						!strings.Contains(req.Prompt, fmt.Sprintf("Accepted GitHub authorization turn %d", authorizationTurn)) {
						return Result{}, fmt.Errorf("Lead did not receive the continuation and the earlier authorization")
					}
					reference = map[string]any{"authorization_turn_id": authorizationTurn}
				}
				reference["issue_body"] = map[string]string{"expected": oldBody, "desired": newBody}
				reference["pr_title"] = map[string]string{"expected": oldTitle, "desired": newTitle}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Synchronize the confirmed acceptance and title", "pr_body": prBody,
					"github_edits": reference,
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
				commitCount = f.git(req.WorkDir, "rev-list", "--count", head)
				return jsonLeadVerdict(map[string]any{
					"decision": "WAIT", "baseline": head, "summary": "Old acceptance rule",
					"decisionBrief": "Synchronize the Issue contract and PR title.",
				})
			}
			if head != candidate || !strings.Contains(req.Prompt, newBody) ||
				!strings.Contains(req.Prompt, "PR Title: "+newTitle) ||
				host.issueEdits != 1 || host.titleEdits != 1 || host.issueReadbacks != 1 || host.titleReadbacks != 1 ||
				worktrees.pushes != 1 || f.git(req.WorkDir, "rev-list", "--count", head) != commitCount {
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
	leadCalls := 3
	if carried {
		if task := f.dispatch(); task.State != store.NeedsInput || f.reviews != 1 || host.issueEdits != 0 || host.titleEdits != 0 {
			t.Fatalf("authorization reply changed delivery before continuation: %s", task.State)
		}
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			turns, err := tx.RecentActorTurns(f.taskID, store.LeadActorID(f.taskID))
			if err == nil {
				authorizationTurn = turns[0].ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.hitl("reply", "之后用短句汇报。")
		if task := f.dispatch(); task.State != store.NeedsInput || f.reviews != 1 || host.issueEdits != 0 || host.titleEdits != 0 {
			t.Fatalf("preference reply changed delivery: %s", task.State)
		}
		f.hitl("reply", "继续吧。")
		leadCalls += 2
	}
	if task := f.dispatch(); task.State != store.ReadyToMerge ||
		f.leadCalls != leadCalls || f.reviews != 2 || host.published != 1 ||
		host.issueBody != newBody || host.pr.Title != newTitle || host.merged != 0 {
		t.Fatalf("authorized handoff did not reach independent approval: state=%s effect=%q cause=%q calls=%v published=%d writes=%d/%d",
			task.State, task.PendingEffect, task.ReconcileReason, calls, host.published, host.issueEdits, host.titleEdits)
	}
	events, _, _, err := f.db.Events(f.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	openAttentions := 0
	for _, event := range events {
		if event.Type != "attention.changed" {
			continue
		}
		var attention store.Attention
		if err := json.Unmarshal(event.Payload, &attention); err != nil {
			t.Fatal(err)
		}
		if attention.Status == "open" {
			openAttentions++
		}
	}
	if openAttentions != 2 {
		t.Fatalf("opened %d attentions, want initial WAIT and fresh approval only", openAttentions)
	}
	t.Logf("candidate %s: issue writes/read-backs %d/%d, title writes/read-backs %d/%d, reviews %d, total pushes %d, new candidate commits 0, opened attentions %d",
		candidate, host.issueEdits, host.issueReadbacks, host.titleEdits, host.titleReadbacks, f.reviews, worktrees.pushes, openAttentions)
	if carried {
		return
	}
	attention, err = f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	authorizationID = attention.ID
	f.hitl("reply", titleOnlyReply)
	if task := f.dispatch(); task.State != store.ReadyToMerge || f.leadCalls != leadCalls+1 || f.reviews != 2 ||
		host.pr.Title != shortTitle || host.titleEdits != 2 || host.bodyEdits != 0 || host.merged != 0 {
		t.Fatalf("title-only feedback did not retain the verified candidate: state=%s cause=%q calls=%v edits=%d/%d",
			task.State, task.ReconcileReason, calls, host.titleEdits, host.bodyEdits)
	}
}

func jsonLeadVerdict(verdict map[string]any) (Result, error) {
	encoded, err := json.Marshal(verdict)
	return Result{Text: string(encoded)}, err
}

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/budget"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	roleLead   = "lead"
	roleReview = "reviewer"
	roleMerge  = "merge"
)

type leadResult struct {
	Status   string   `json:"status"`
	Summary  string   `json:"summary"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// lead is the single execution phase for store.Running tasks. The Lead agent
// receives the latest issue body, steering, human reply and (on rework) the
// prior review report, delegates substantive code changes to cv-worker
// processes, and must terminate with one unambiguous JSON verdict.
func (e *Engine) lead(ctx context.Context, task *store.Task, repo config.Repo) error {
	issue, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return fmt.Errorf("read issue: %w", err)
	}
	if issue.IsPullRequest || issue.State != "open" {
		return e.update(ctx, task, func(t *store.Task) { t.State = store.Cancelled })
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	if task.Branch == "" {
		if err := e.update(ctx, task, func(t *store.Task) { t.Branch = ws.Branch }); err != nil {
			return err
		}
	} else if ws.Branch != task.Branch {
		return errors.New("Lead worktree does not match the recorded issue branch")
	}
	if err := e.setupWorktree(ctx, task, repo, ws); err != nil || task.State != store.Running {
		return err
	}
	runs, err := e.Store.Runs(ctx, task.ID, false)
	if err != nil {
		return err
	}
	prior, resumes := leadHistory(runs, *task, repo.Roles.Lead.Backend)
	record := store.Run{Role: roleLead, Label: "lead", Attempt: 1}
	if prior != nil {
		if repo.MaxLeadResumes > 0 && resumes >= repo.MaxLeadResumes {
			budget.Trip(ctx, budget.ErrLeadResumes)
			return budget.ErrLeadResumes
		}
		record.SessionID, record.ResumedFrom, record.Attempt = prior.SessionID, &prior.ID, prior.Attempt+1
	} else if task.LeadSessionID != "" {
		if err := e.update(ctx, task, func(t *store.Task) { t.LeadSessionID = "" }); err != nil {
			return err
		}
	}
	before, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	var verdict leadResult
	var head string
	err = e.runAgent(ctx, task, record, AgentRequest{
		Role: repo.Roles.Lead, WorkDir: ws.Dir,
		SessionID: record.SessionID, Resume: prior != nil,
		SessionDir: filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber)),
		Prompt:     leadPrompt(repo, issue, ws.BaseSHA, task.Steering, task.ReplyText, task.ReviewReport, prior != nil),
	}, func(run store.Run) (map[string]string, func() error, error) {
		if e.LeadEnvironment == nil {
			return nil, nil, nil
		}
		return e.LeadEnvironment(ctx, *task, repo, ws, run)
	}, func(result Result, run *store.Run) error {
		var err error
		verdict, err = parseLeadResult(result.Text)
		if err != nil {
			return err
		}
		if verdict.Status == "needs_input" {
			run.Summary = safeAttentionReport(verdict.Question)
			return nil
		}
		run.Summary = safeAttentionReport(verdict.Summary)
		head, err = e.Worktrees.Commit(ctx, ws)
		if err != nil {
			return err
		}
		run.ChangedFiles, err = e.Worktrees.LeadChangedFiles(ctx, ws, before, head)
		return err
	})
	if err != nil {
		return err
	}
	if verdict.Status == "needs_input" {
		question := verdict.Question
		for _, option := range verdict.Options {
			question += "\n- " + option
		}
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", safeAttentionReport(question), func(t *store.Task) {
			t.ResumeState = store.Running
			t.ReconcileAction = ""
		})
	}
	if task.PRNumber > 0 && task.ReviewReport != "" {
		if previous, err := review.Parse(task.ReviewReport); err == nil && previous.Baseline == head {
			return e.afterPush(ctx, task, repo, head)
		}
	}
	if err := e.update(ctx, task, func(t *store.Task) {
		t.ResumeState, t.ReconcileReason, t.ReconcileAction = "", "", ""
		t.PendingEffect = "push:" + head
	}); err != nil {
		return err
	}
	if err := e.Worktrees.PushSHA(ctx, repo, ws, head); err != nil {
		return err
	}
	return e.afterPush(ctx, task, repo, head)
}

func leadHistory(runs []store.Run, task store.Task, backend string) (prior *store.Run, resumes int) {
	for i := range runs {
		run := &runs[i]
		if run.Role != roleLead || run.Label != "lead" || run.PromptPath == "" {
			continue
		}
		if run.ResumedFrom != nil && !run.StartedAt.Before(task.BudgetStartedAt) {
			resumes++
		}
		if run.Backend != backend {
			prior = nil
		} else if run.SessionID != "" {
			prior = run
		}
	}
	return prior, resumes
}

func (w *Worktrees) LeadChangedFiles(ctx context.Context, ws Workspace, before, after string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", before, after, "--")
	cmd.Dir, cmd.Env = ws.Dir, w.operationEnv(nil)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list Lead changes: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// parseLeadResult requires exactly one JSON object with an unambiguous
// status verdict; prose, multiple objects or unknown statuses are rejected.
func parseLeadResult(text string) (leadResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return leadResult{}, errors.New("lead returned no result")
	}
	if strings.HasPrefix(text, "```") {
		fence, body, ok := strings.Cut(text, "\n")
		if !ok || (fence != "```" && fence != "```json") || !strings.HasSuffix(body, "\n```") {
			return leadResult{}, errors.New("Lead result has an invalid JSON code fence")
		}
		text = strings.TrimSuffix(body, "\n```")
	}
	var res leadResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return leadResult{}, fmt.Errorf("lead result is not a single JSON object: %w", err)
	}
	switch res.Status {
	case "ready":
		if strings.TrimSpace(res.Summary) == "" || strings.TrimSpace(res.Question) != "" {
			return leadResult{}, errors.New("Lead status ready requires a summary and no open question")
		}
	case "needs_input":
		if strings.TrimSpace(res.Question) == "" {
			return leadResult{}, errors.New(`lead status "needs_input" requires a non-empty question`)
		}
	default:
		return leadResult{}, fmt.Errorf("lead returned an unknown status %q", res.Status)
	}
	return res, nil
}

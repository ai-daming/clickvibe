package runner

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// leadPrompt is the whole contract for the Lead phase: decide, delegate
// substantive code to cv-worker workers, test, finalize, and return exactly
// one unambiguous JSON verdict. The daemon owns all remote writes.
func leadPrompt(repo config.Repo, issue discovery.Issue, base string, steering []string, reply, priorReview string, resumed bool) string {
	resume := ""
	if resumed {
		resume = `You are resuming your own earlier session on this issue. Your previous context,
including any worker sessions you started, is still available; prefer "cv-worker resume"
over restarting work from scratch.`
	}
	review := ""
	if priorReview != "" {
		review = "Prior review evidence: address actionable code findings. The daemon rechecks GitHub checks and mergeability.\n" + priorReview + "\n"
	}
	return fmt.Sprintf(`You are the Lead agent for GitHub issue #%d in %s (base branch %s).
You are the single owner of this issue end to end.

Your responsibilities, in order:
1. Read the repository and resolve the implementation plan yourself. Default to doing the
   work; ask a question only for a material business decision that cannot be inferred.
2. Delegate substantive coding — new features, multi-file changes, bug fixes, unit tests —
   to the cheaper model through cv-worker. Write task briefs outside the Git worktree.
   Use cv-worker start --label <label> --task-file <brief> --files <comma-separated-paths>
   for disjoint parallel work and cv-worker wait <run_id...> for compact results.
   For synchronous work, use cv-worker run with the same flags. Use status to inspect
   live work, logs <run_id> for bounded failure evidence (optionally --type tool_error,result),
   and resume --session <id>
   --prompt <fix> to repair in the existing Worker session. Use stop <run_id> to end
   work you no longer need. Only make truly trivial edits yourself.
3. Review the full branch diff against base SHA %s. Worker changes can already be
   committed on the branch. Run the relevant local checks and fix failures
   (again via cv-worker when the fix is substantive).
4. Leave the verified changes in the worktree. The daemon stages and commits any remaining
   edits and owns all GitHub writes. There is no separate staging or commit assignment for a Worker.

%s
%s
Before finishing, every worker you started must be finished or explicitly stopped via
"cv-worker stop" or "cv-worker wait". You must not leave workers running.

When done, output exactly one JSON object and nothing else:
{"status":"ready","summary":"<concise summary of the change, tests run, and worker outcomes>"}
If — and only if — a material decision must be made by a human, output instead:
{"status":"needs_input","question":"<the specific question>","options":["<possible answer>"]}
No Markdown fences, no extra prose, exactly one JSON object.

%s`, issue.Number, repo.Repo, repo.BaseBranch, base, resume, review,
		requirements(issue, steering, reply))
}

type reviewRunEvidence struct {
	ID          int64  `json:"id"`
	ParentRunID *int64 `json:"parent_run_id,omitempty"`
	ResumedFrom *int64 `json:"resumed_from,omitempty"`
	Role        string `json:"role"`
	Model       string `json:"model"`
	Status      string `json:"status"`
}

func reviewerPrompt(skill string, issue discovery.Issue, pr merge.PullRequest, runs []reviewRunEvidence, task store.Task, diff string) string {
	checks, _ := json.Marshal(pr.Checks)
	execution, _ := json.Marshal(runs)
	return fmt.Sprintf(`Read the repository and follow the ClickVibe PR review protocol below.
Produce its two-layer Chinese report and structured verdict. The daemon owns the PR and merge.
The daemon fetched the attached live GitHub snapshot for this exact base and HEAD. Use it
for the remote metadata and CI portions of the protocol. Assess the diff and run local
read-only checks as appropriate. Return the report here; the daemon persists it.
For the code review, assess the exact candidate and report actual test evidence, failures and gaps.
Use the daemon run records for execution evidence. When a criterion describes a result of
this review or a later transition, mark it pending post-review verification. Do not require
this review's own verdict or a later state as evidence before returning the verdict.
Return one JSON object, with no Markdown fences:
{"passed":false,"baseline":"<head SHA>","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"...","decisionBrief":"...","findings":[],"structuredFindings":[{"severity":"CRITICAL","summary":"..."}]}
A passing verdict cannot contain blocking findings, an incomplete scope audit, or a tripped breaker.

%s

Linked issue #%d: %s
Issue body: %s
Human response for this task: %s
Current steering: %s
GitHub PR #%d: %s
Frozen base SHA: %s
Frozen head SHA: %s
GitHub snapshot: state=%s, mergeable=%s, mergeStateStatus=%s, isDraft=%t, requiredChecksGreen=%t, requiredChecksPending=%t
statusCheckRollup: %s
Daemon run records before this review: %s
Prior review evidence (empty for first review): %s

Exact committed diff:
%s`, skill, issue.Number, issue.Title, issue.Body, task.ReplyText, strings.Join(task.Steering, "\n"),
		pr.Number, pr.URL, pr.BaseSHA, pr.HeadSHA, pr.State, pr.Mergeable, pr.MergeStatus, pr.IsDraft,
		pr.ChecksGreen, pr.ChecksPending, checks, execution, task.ReviewReport, diff)
}

func requirements(issue discovery.Issue, steering []string, reply string) string {
	return fmt.Sprintf("\nIssue #%d: %s\n%s\n\nHuman answer:\n%s\n\nSteering:\n%s",
		issue.Number, issue.Title, issue.Body, reply, strings.Join(steering, "\n"))
}

func buildPRBody(task *store.Task) string {
	// Link the original issue without repeating its body or private
	// Control-API steering in GitHub.
	return fmt.Sprintf("Closes #%d\n\nAutomated delivery by ClickVibe.", task.IssueNumber)
}

func safeAttentionReport(report string) string {
	report = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(report))
	const limit = 2000
	runes := []rune(report)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return report
}

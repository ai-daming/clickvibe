package runner

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func evaluatePrompt(repo config.Repo, issue discovery.Issue, steering []string, reply string) string {
	return fmt.Sprintf(`Investigate %s (base %s) in read-only mode and plan the work for GitHub issue #%d.
Default to execution. Ask a question only for a material business decision that cannot
be inferred from the issue, reply, or repository. Resolve ordinary technical details yourself.
Each subtask may change at most 2 files and 400 lines. Identify dependencies via subtask IDs.
Independent subtasks should work on disjoint files. Simple issues need just one subtask.
Return one JSON object, without Markdown:
{"waves":[{"id":"w1s1","summary":"scope of the change","files":["path/file"],"depends_on":[]}]}
If genuinely blocked, return {"needs_input":{"question":"...","options":["..."]}}.
%s`, repo.Repo, repo.BaseBranch, issue.Number, requirements(issue, steering, reply))
}

func workerPrompt(issue discovery.Issue, sub Subtask, steering []string, reply string) string {
	return fmt.Sprintf(`Implement subtask %s in this isolated worktree.
Task: %s
Intended files: %s
Change at most two files and 400 lines. Run the relevant local checks.
The daemon owns branch pushes, GitHub comments, PR creation, and merges.
Summarize changes and the checks actually run.
%s`, sub.ID, sub.Summary, strings.Join(sub.Files, ", "), requirements(issue, steering, reply))
}

func hotFixPrompt(issue discovery.Issue, report string, steering []string, reply string) string {
	return fmt.Sprintf(`Address the blocking review findings at the current worktree HEAD.
Keep the fix within two files and 400 changed lines. Run relevant local checks.
The daemon owns GitHub changes outside the worktree. Summarize your patch and checks.
Prior review: %s
%s`, report, requirements(issue, steering, reply))
}

func reviewerPrompt(skill string, issue discovery.Issue, base, head, diff, prior string) string {
	return fmt.Sprintf(`Read the repository and follow the ClickVibe PR review protocol below.
Produce its two-layer Chinese report and structured verdict. The daemon owns the PR and merge.
The daemon supplies GitHub CI evidence and checks the current remote HEAD again before merging.
For the code review, assess the exact candidate and report actual test evidence, failures and gaps.
Return one JSON object, with no Markdown fences:
{"passed":false,"baseline":"<head SHA>","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"...","decisionBrief":"...","findings":[],"structuredFindings":[{"severity":"CRITICAL","summary":"..."}]}
A passing verdict cannot contain blocking findings, an incomplete scope audit, or a tripped breaker.

%s

Issue #%d: %s
Issue body: %s
Frozen base SHA: %s
Frozen head SHA: %s
Prior review evidence (empty for first review): %s

Exact committed diff:
%s`, skill, issue.Number, issue.Title, issue.Body, base, head, prior, diff)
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

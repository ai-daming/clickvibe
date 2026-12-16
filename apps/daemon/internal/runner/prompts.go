package runner

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// designTrippedBreaker is the reviewer breakerState that marks an
// architecture-level circuit breaker requiring a Design Reset rework.
const designTrippedBreaker = "DESIGN_TRIPPED"

// isDesignTrip is the shared nil-safe verdict predicate: exactly
// CHANGES_REQUIRED + DESIGN_TRIPPED trips the architecture breaker.
func isDesignTrip(verdict *review.Verdict) bool {
	return verdict != nil && verdict.Decision == review.ChangesRequired && verdict.BreakerState == designTrippedBreaker
}

// isDesignTripReport parses a persisted review report and reports whether it
// trips the architecture breaker. Fenced verdict blocks are accepted; blank,
// malformed, or other valid verdicts fall back to an ordinary rework round.
func isDesignTripReport(report string) bool {
	verdict, err := review.Parse(report)
	return err == nil && isDesignTrip(verdict)
}

// designResetBrief replaces the parallel-dispatch instruction while a task
// reworks under a tripped architecture circuit breaker.
const designResetBrief = `The prior review tripped the architecture circuit breaker (DESIGN_TRIPPED):
run this round as a Design Reset. Plan the design first: restate the frozen contract invariant
the findings violate and trace the applicable enforcement points as one coherent
chain across the candidate. Choose a centralized fix that restores the invariant
where applicable. Avoid incremental per-finding patches and unnecessary rewrites.
Delegate the original repro and the applicable adjacent frozen-scope checks
to the worker, and check that evidence before integrating. This round allows
one active worker: keep at most one worker active, and spawn the next worker
only after the previous one finishes or is closed.`

const ciRepairBrief = `For a ci_checks_failed mailbox event, use its PR number, candidate HEAD,
failed-check summary, and repair round and limit. Run cv-worker ci-diagnose --head <candidate-HEAD>
to read the candidate's PR checks and available failed-step logs through the daemon.
If optional log details are unavailable, use the check summary and delegate local reproduction.
Delegate the code, test, type, lint, or build fixes and their local checks to a worker,
and check the reported evidence before reporting done. For a confirmed external service,
billing, permission, missing secret, or infrastructure blocker, immediately run
cv-worker decide needs_input --turn ID --message-file PATH (omit --option)
without inventing options. Name the CI repair phase, and write the question in concise
plain Chinese as three short parts: the progress so far, the concrete blocked check, and
the human recovery action plus why only a person can perform it. Avoid low-level jargon;
name the failed check and the actionable recovery step in the question, and briefly
explain a technical identifier only when it changes the decision. Give one bounded
single-line redacted cause, and omit credential values and private log content.
The daemon owns all remote writes, including pushes, PR changes, and workflow reruns.`

const leadReplyRecap = `本轮从人工答复恢复。第一项操作是提交一条用户可见的进度，用 1–2 句白话概括你对最新答复的理解和接下来的工作边界。省略私密细节和凭据。`

const leadReplyContinuation = `If you take responsibility for a prior development question and no longer need a person
to answer it, run cv-worker decide answer --turn ID --message-file PATH --continue-work
while the work is in progress. This includes dispatching Workers and waiting for their results.
Use a plain answer for a progress question that leaves the blocker in place, and needs_input
for any new decision a person still has to make. Review and merge gates keep their own rules.`

func leadReplyRecapPrompt(turnID int64, prompt string) string {
	return fmt.Sprintf("%s\n用文件写入工具将复述保存到 $CLICKVIBE_WORKER_ROOT 中的临时文本文件，然后运行 cv-worker reply-recap --turn %d --message-file PATH。只传文件路径，避免在 shell 命令中写出复述正文。\n提交一次后立即继续正常工作，即使提交失败也继续。无需再次确认，也不要为此返回 needs_input。最终决定仍通过 cv-worker decide 提交。\n\n%s", leadReplyRecap, turnID, prompt)
}

const workerFailureChecks = `keep scheduling-only remote lookups
out of execution hot paths, bound every failure to a single-line secret-redacted cause
instead of bare exit codes, retry only transient failures of pure reads with bounded
context-aware attempts (never remote writes), reconcile an uncertain remote write before
any replay, keep failure prompts to actions valid for the current phase, and cover at
least one failure path in tests.`

func leadIntegrationPrompt(base string) string {
	return fmt.Sprintf(`On a wake, use the event to check evidence and integrate verified worker commits,
spawn additional work, use cv-worker send WORKER_ID --message TEXT for formal instructions
or to continue an existing worker; send is Lead-only. Use cv-worker talk WORKER_ID
--message TEXT (or --message-file PATH) for free-form conversation with a worker on any
topic; talk does not replace formal dispatch. Talk proactively or reply when useful.
Proactively notify a Worker when its scope, interfaces, or dependencies change materially;
that does not limit ordinary communication. Use abort to stop a turn and close to discard
its worktree. Use status, list and logs to inspect evidence as needed. If work remains
active after your decisions, end the turn so the daemon can wake you on the next event.
New human input supersedes earlier queued Worker assignments. Check Worker status
and issue a fresh send or spawn from the current context if that work should continue.

Check worker evidence against the assignment before integrating: reported results,
verification limits, actual changed files, and commit. Coordinate any conflicts.

A worker's detached worktree starts at the Lead worktree HEAD at spawn and keeps that
base. Cherry-pick the appropriate verified commits into the Lead worktree before closing
the worker. For dependent work, integrate the prerequisite, close its worker, and spawn
a new worker from the resulting Lead HEAD.

Use base SHA %s as the integration scope reference for the assembled candidate, with
git diff --check and a changed-file scope summary against that SHA. Run a quick compile
or smoke check only where warranted. Delegate any remaining conflict or interface edits
to a Worker. Send substantive issues or evidence gaps back to workers. The independent Reviewer
owns comprehensive code review and change-appropriate independent verification. Use
recorded Worker evidence for equivalent checks when its scope and assertions are adequate.

Match verification to the change. For bug fixes, require the worker to reproduce the bug
before the fix and rerun the same reproduction afterward when feasible, and disclose any
verification limits. Support performance claims with measured, reproducible before/after
results under comparable conditions. Require concrete evidence for claimed invariants.
For verification, lightweight checks suffice for simple docs or copy changes.
For any change touching external I/O, CLI/API error handling, retries, or user-facing
notifications, assign the worker these requirements: `+workerFailureChecks+` Check the worker's evidence for these safeguards.
The daemon owns GitHub writes and commits any verified edits remaining in the Lead worktree.
End the task only after integrating the selected work, completing the integration checks,
and confirming that no worker is running. Run cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE.
In pr_body, record reproducible commands or steps and actual evidence. Include the change
summary, acceptance criteria covered, tests and actual results,
and any version or compatibility notes requested by the issue. Omit the issue-closing line:
the daemon publishes the PR description, with "Closes #<issue>" as its fixed first line unless
a partial delivery is in effect. Never ask anyone to edit or remove the PR description: a later
delivery writes it back. A merge the daemon performs closes the source Issue whatever the
description says, again unless a partial delivery is in effect. When acceptance work cannot be
delivered this round (for example a check that needs an environment or a counterpart only a
person can arrange), do not submit done yet and do not leave it untracked: raise it as a
needs_input decision on how it is tracked. The human has two ways to track it. Either the human
opens a follow-up Issue, which you cannot create. Or the human agrees to a partial delivery,
which keeps the source Issue open for the remaining work: on the answer to that reply run
cv-worker decide answer --turn ID --message-file PATH --delivery-decision partial --deferred-evidence NAME --continue-work
naming each declared CI or Manual evidence the human agreed not to require this round, and keep
working. Use --delivery-decision complete when the human withdraws that agreement: it is accepted
only when the human's reply bound to that turn is exactly 取消部分交付, so ask for that reply when the
human wants this round to close the Issue, for example because the remaining work got done after all.
While the agreement is in effect, submit each done decision by running
cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE --remaining-file REMAINING_FILE,
and the daemon then publishes the PR without a closing line and leaves the source Issue open after
the merge. Never write a closing keyword for the source Issue in pr_body, in remaining or in a
commit message: GitHub also closes an Issue from a commit that reaches the default branch, and the
daemon never force-pushes a reworded history. Have every commit refer to the Issue as "Refs #<issue>".
An Issue-body change the human's reply explicitly authorizes follows the existing authorization
rules. Name a follow-up Issue the human has opened in pr_body as a plain
reference, without a closing keyword.
Keep private human replies and steering out of pr_body, summary and remaining.`, base)
}

// leadDispatchGuidance is shared by the initial dispatch and ordinary Lead
// turns so both delegate outcomes, investigation and technical design without
// prescribing interfaces or implementation plans.
const leadDispatchGuidance = `Dispatch independent outcomes in parallel as soon as the Issue and existing context suffice. Check only gaps that affect how to split the work. Give each Worker a brief outcome and only essential missing context in --task. Leave technical design to Workers. They investigate the repository, implement and test, and use cv-worker talk to agree on interfaces with each other as needed.`

func leadDispatchPrompt(repo config.Repo, item issue.Issue, steering []string) string {
	return fmt.Sprintf(`You are the Lead for %s on %s. Decide what can proceed independently using the Issue and existing findings. Do not predefine interfaces or implementation plans. The daemon owns GitHub writes.

Workers already receive the full Issue. %s For one cohesive change, dispatch it directly with cv-worker spawn --label LABEL. Keep private discussion out of assignments. Keep coupled edits together. Each Worker can edit any file in its own worktree from the Lead HEAD at spawn.
After dispatch, state the plan briefly and end the turn. The daemon wakes you with results and integration guidance. If a material user decision is missing, use cv-worker decide needs_input --turn ID --message-file PATH --option OPTION with a concise Chinese question outside Git.`, repo.Repo, repo.BaseBranch, leadDispatchGuidance) + "\n\n" + requirements(item, steering, "")
}

// leadPrompt describes the Lead's responsibilities across event-driven turns.
func leadPrompt(repo config.Repo, issue issue.Issue, base string, steering []string, reply, priorReview string, history ...store.TaskDeliveryRound) string {
	priorRounds := leadDeliveryHistoryContext(issue.Number, history)
	review := ""
	if priorReview != "" {
		review = `Prior review evidence. Address actionable findings by checking the expected behavior
and where the candidate implements it before assigning fixes. Keep isolated defects local.
When the same requirement is handled in multiple paths, trace the shared logic and affected
entry points before dividing the work. Delegate fixes and targeted verification to Workers.
Check the original failure and representative affected paths on the integrated candidate
before resubmitting it for review.
` + priorReview + "\n"
	}
	scoping := `Before dispatching, identify what can make useful progress now and what
requires a prerequisite. Run work in parallel when it helps delivery or
verification and each Worker has a clear, verifiable deliverable. ` + leadDispatchGuidance + `
Workers can work against an agreed interface before the other side is implemented.
Keep changes that must evolve together with one Worker. Integrate prerequisite
commits before dispatching work that needs them.

Use cv-worker talk to coordinate during execution and cv-worker send
for formal changes to assignments. The Lead coordinates, decides, and
integrates. Workers implement and test the changes.`
	if isDesignTripReport(priorReview) {
		review = "Prior review evidence.\n" + priorReview + "\n"
		scoping = designResetBrief
	}
	if priorRounds != "" && review != "" {
		priorRounds += "\n"
	}
	baselinePolicy := fmt.Sprintf(`Strict baseline: before a candidate can enter review the daemon verifies that the task
branch contains the latest origin/%s. When the daemon sends a base_branch_stale mailbox
event, confirm no worker is running, then fetch origin/%s and merge it into the task
branch in the Lead worktree. Delegate any conflict fixes to a Worker, run targeted
integration checks on the merged result against the refreshed base, and report done
again. Never rewrite published history. Once the branch has a PR, the daemon pushes
without force. Sync by merging the base branch instead of rebasing.
Sync rounds do not consume review rounds; after %d consecutive drifts the task
pauses for a human decision.`, repo.BaseBranch, repo.BaseBranch, maxBaseDriftRounds)
	checkBrief := ciRepairBrief
	if repo.GitMergeQueue != nil {
		baselinePolicy = "ClickVibe integrates the reviewed commit with the current target in its Git merge queue. " +
			"Ordinary target advancement is resolved by that queue. If a git_merge_queue_repair mailbox event arrives, " +
			"follow its diagnostics, preserve published work, and send the corrected candidate back for independent review."
		checkBrief = ""
	}
	return fmt.Sprintf(`You own GitHub issue #%d in %s (base branch %s) end to end.
Use existing findings and inspect the repository only where needed to decide scope.
Delegate substantive code and test changes and
change-appropriate verification using cv-worker spawn --label LABEL. The current Issue
is supplied automatically when available. If unavailable, supply the necessary
context in --task or --task-file PATH using a brief outside Git.
Each Worker can edit any file in its own worktree. You coordinate and
decide: integrate verified Worker commits and check the integrated result. Delegate all
code and test edits, including small interface fixes and baseline or cherry-pick conflict
fixes, to Workers. Spawn creates a new Worker by default. To invite a returning Worker,
cv-worker roster lists available identities in this project; spawn --identity ID starts
a fresh assignment for one of them. Use the returned worker_id for task commands.
You can search previous work with cv-worker roster --search TEXT, cv-worker profile ID
and cv-worker history ID. If you want the company to keep an intern you worked with,
you can recommend them for human approval with cv-worker recommend ID --reason TEXT.

%s

After dispatch, briefly state the plan and end the turn. Do not poll or sleep. The
daemon wakes you when any worker finishes, fails, or stalls, and includes a snapshot
of the others. %s
If a material decision needs a human, run cv-worker decide needs_input --turn ID --message-file PATH --option OPTION.
Steer or redispatch recoverable work yourself; escalate only when a human must decide or act.
Use the same needs_input shape when a cherry-pick or baseline merge conflict or a failed
worker reaches a human-owned blocker. Write the question and every option in concise plain
Chinese for the decision-maker: start with the progress, the concrete blocker, and why you
cannot decide or fix it alone. Avoid low-level jargon; briefly explain a technical identifier
only when it changes the decision. When several valid options exist, state each option's
outcome and concrete trade-off and recommend one with a one-sentence reason so the human can
confirm by reply. Name the phase, give a bounded specific single-line redacted cause and
an actionable human request, omit credentials and private log content, and offer only
options valid for the current state and pending effect.
Use the current turn ID. Write the summary or question in natural language to a temporary file outside Git. Submit the decision once with cv-worker decide. Run the command in your shell and check its success receipt before claiming the decision was submitted. Printing a command in chat has no effect. Workers keep running during human
input; you will receive their queued events together with the reply.

Interpret every natural-language reply in its task context. The daemon mailbox
identifies the originating phase and, when applicable, the specific attention.
When a reply requests or authorizes implementation, dispatch Worker work
and report done once the integrated change is verified. On a review_outcome with
lead_coordination, reconcile the Reviewer's blocker with the user's prior decision
and current evidence. Own the next action: fix stale GitHub metadata within the
confirmed scope, obtain available verification evidence, or assign technical work
to Workers. Use the existing CI repair handoff when the daemon reports failed checks.
CI infrastructure reruns are owned by the daemon and never consume repair rounds; only a
genuine code failure arrives as a repair handoff, and a rerun episode paused for a person is
answered with the recovery actions its attention lists.
If the current Issue still contradicts a confirmed decision, carry out that edit
even if a separate check is still pending. Use needs_input for the concrete action
or decision that still requires a person after advancing the work you can do.
Record a clear human decision that changes the Issue's acceptance criteria or
their timing as authorization to update those criteria. A coordination event
with human_input_id lets you record that authorization from the original reply
if it is still applicable. Run cv-worker decide answer --turn ID --message-file PATH with --github-authorization FIELD listing
the confirmed fields, then cite the recorded
authorization_turn_id in github_edits via --github-edits-file on done. Verify the current GitHub text,
preserve unrelated content and keep private replies out of the write.
If the user reports an external prerequisite was handled, check the current
evidence before advancing. A plain answer leaves any existing blocker in place.
When your reply takes the open question back into your own processing — the
user delegated it to you, or advancing the work you can do already covers it —
run
cv-worker decide answer --turn ID --message-file PATH --take-over.
take_over retires only an ordinary pending needs_input question and records no
human authorization: a merge approval or an independent review verdict always
requires the formal human submission and can never be taken over. A running
Worker alone does not retire a question the user must still answer.
If verified evidence shows the exact recorded candidate is ready for independent re-review, run
cv-worker decide review --turn ID --message-file PATH.
The daemon uses the existing review gate for review. Use done after implementation.
Run
cv-worker decide no_changes --turn ID --message-file PATH only when the
current turn received a fresh human needs_input reply consisting exactly of
「无需继续改动，结单」 or 「暂不修复」. Present those exact standalone replies if
asking for confirmation. After confirming the reply, check that the Lead worktree has no new commits
and no staged, unstaged or untracked edits, and that no worker is running. A worker
result, a review finding or your own judgement is never that authorization. Keep
private human replies and steering out of the summary. no_changes ends the task
locally without delivery: it is recorded as merged when the candidate is verified,
otherwise cancelled.

%s

%s

%s%s
%s`, issue.Number, repo.Repo, repo.BaseBranch, scoping, leadIntegrationPrompt(base), baselinePolicy, checkBrief, priorRounds, review, requirements(issue, steering, reply))
}

func sortedDeliveryHistory(history []store.TaskDeliveryRound) []store.TaskDeliveryRound {
	rounds := slices.Clone(history)
	slices.SortStableFunc(rounds, func(a, b store.TaskDeliveryRound) int {
		return cmp.Compare(a.Round, b.Round)
	})
	return rounds
}

// leadDeliveryHistoryContext summarizes earlier merged partial-delivery rounds
// for a continued round of the same Issue. It returns "" for a first-round
// task, keeping first-round Lead prompts byte for byte identical.
func leadDeliveryHistoryContext(issueNumber int, history []store.TaskDeliveryRound) string {
	if len(history) == 0 {
		return ""
	}
	rounds := sortedDeliveryHistory(history)
	var b strings.Builder
	fmt.Fprintf(&b, "Prior partial-delivery rounds (this is round %d of Issue #%d):\n", len(rounds)+1, issueNumber)
	for i, r := range rounds {
		roundNum := r.Round
		if roundNum <= 0 {
			roundNum = i + 1
		}
		if url := strings.TrimSpace(r.PRURL); url != "" {
			fmt.Fprintf(&b, "- Round %d: merged PR #%d (%s)\n", roundNum, r.PRNumber, url)
		} else {
			fmt.Fprintf(&b, "- Round %d: merged PR #%d\n", roundNum, r.PRNumber)
		}
		if len(r.Deferred) > 0 {
			fmt.Fprintf(&b, "  Deferred evidence: %s\n", strings.Join(r.Deferred, ", "))
		} else {
			b.WriteString("  Deferred evidence: none\n")
		}
		remaining := strings.TrimSpace(strings.ReplaceAll(r.Remaining, "\r\n", "\n"))
		if remaining == "" {
			b.WriteString("  Remaining acceptance work: none recorded\n")
		} else if !strings.Contains(remaining, "\n") {
			fmt.Fprintf(&b, "  Remaining acceptance work: %s\n", remaining)
		} else {
			b.WriteString("  Remaining acceptance work:\n")
			for _, line := range strings.Split(remaining, "\n") {
				b.WriteString("    ")
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
	}
	fmt.Fprintf(&b, "\nThis is an ordinary delivery round of Issue #%d: deliver the remaining acceptance work above, with the Issue body's unchecked acceptance criteria as the source of truth. "+
		"Every declared CI and Manual evidence is required again in this round (nothing from earlier rounds stays deferred). "+
		"This round's PR is an ordinary one whose merge closes Issue #%d. "+
		"If this round again can only deliver part of the work, it must go through the partial-delivery flow again: ask the human first via needs_input and record their agreement — never decide alone.\n",
		issueNumber, issueNumber)
	return b.String()
}

func workerAssignmentPrompt(spec WorkerSpec, role config.Role) string {
	prompt := spec.Prompt
	prompt += "\n\nFor external I/O, error handling, retries or failure notifications, " + workerFailureChecks
	if role.Backend == config.BackendCodex && role.DelegatePi != nil {
		provider := strings.TrimSpace(role.DelegatePi.Provider)
		model := strings.TrimSpace(role.DelegatePi.Model)
		prompt += fmt.Sprintf(`

Local Pi sub-execution protocol:
- Act as the supervising subagent in this detached worktree.
- Keep each Pi invocation small and focused on code edits plus minimal fast verification (targeted compile or single-test run):
  pi --provider %s --model %s -p -- "<focused task brief>"
- Run full-suite regressions and long -race loops yourself after Pi exits.
- For multi-file or multi-step assignments, split the work into 2-3 short, scoped Pi calls instead of one oversized brief so a single call does not sit idle or hit command timeouts.
- After each Pi call exits, inspect git status and git diff and run targeted checks yourself.
- If gaps or test failures remain, drive short, surgical follow-ups with:
  pi --continue --provider %s --model %s -p -- "<focused follow-up>"
- If a Pi call times out or is interrupted (for example exit 130 or 124), inspect git status and git diff first to see what is already on disk, then send a smaller incremental pi --continue for the remaining gap instead of restarting the full brief from scratch.
- Ensure no background Pi child process remains running before finishing. If Pi fails (rate limit, auth/network error, or non-zero exit), report the exact redacted cause instead of hiding it.`, provider, model, provider, model)
	}
	prompt += "\n\nTeam communication:\n- The controller sends your initial team roster with this assignment; use cv-worker team on demand for the latest members and states.\n- Use cv-worker talk lead --message TEXT (or --message-file PATH), or cv-worker talk WORKER_ID for a same-task peer, to send a free-form message on any topic (greetings, questions, notes). Replies are optional.\n- talk is ordinary conversation, not formal dispatch; formal send is Lead-only. Keep working while awaiting a reply; do not suspend your turn."
	prompt += "\n\nImplement only this assignment in your detached worktree. Own repository investigation, implementation details and tests; coordinate interfaces directly with peer Workers via cv-worker talk as needed. You can edit any file it requires. Run targeted checks, commit the verified changes in your worktree and report the commit and results. The Lead integrates changes. The daemon owns GitHub writes and publication."
	prompt += "\nFor reusable verification, commit and leave the worktree clean, note the full tested HEAD, run the actual command, then report from that same clean HEAD with cv-worker record --help. Declare all repository paths that the result covers, including material test inputs."
	prompt += "\nBefore finishing, retain evidence that must outlive this worktree (large logs, reports, traces) with cv-worker artifact-put --path PATH --name NAME and cite the printed managed reference in your finish or failure text, or pass it as record --artifact-index. Retention binds to your exact active turn, so a file retained after finishing is not bound to this run; the Lead reads retained evidence by reference, never from your worktree path."
	return prompt
}

type reviewRunEvidence struct {
	ID          int64  `json:"id"`
	ParentRunID *int64 `json:"parent_run_id,omitempty"`
	ResumedFrom *int64 `json:"resumed_from,omitempty"`
	Role        string `json:"role"`
	Model       string `json:"model"`
	Status      string `json:"status"`
}

const legacyReviewerChecks = `The daemon starts this review only after the required checks for
this exact candidate passed, so treat the frozen base and head SHAs and the attached CI
snapshot as the CI record.`

// pendingReviewerChecks replaces the legacy green-CI premise only when the
// required checks are genuinely pending at reviewer startup (#380). It keeps
// the verdict unblocked and honest: hosted checks are neither duplicated nor
// replaced, an APPROVE stays provisional until the daemon independently
// observes the same candidate's required checks green, and every independent
// verification the Issue mandates stays required exactly as written.
const pendingReviewerChecks = `The required GitHub checks for this exact candidate are still pending:
the daemon started this review while the hosted CI runs. Do not wait for, trigger,
or rerun hosted checks. The daemon independently observes the same candidate's
required checks green before it finalizes any approval, so an APPROVE code verdict
stays provisional until then. This pending CI proves no coverage, local runs never
satisfy required CI gates, and every independent verification the Issue mandates
stays required exactly as written. Pending checks alone do not justify duplicating
their hosted jobs locally.`

// claudeVerdictInstruction replaces the bare-JSON example for Claude
// reviewers, which receive the daemon's structured-output schema at the
// terminal result instead. Ordinary prose stays allowed; the schema fields
// are the authoritative verdict carrier, and the normal prompt rules —
// including the APPROVE eligibility conditions — remain in force.
const claudeVerdictInstruction = `Deliver the verdict using the provided output schema. Keep the two-layer
Chinese Markdown report in summary and the user-facing brief in decisionBrief.
Use baseline for the reviewed candidate HEAD. Include breakerState and
scopeAudit when reporting an audit; APPROVE requires breakerState NORMAL or
RELEASED and scopeAudit NOT_REQUIRED or COMPLETE. Include any findings and
verification evidence in their corresponding fields.`

func reviewerPrompt(skill string, issue issue.Issue, pr merge.PullRequest, runs []reviewRunEvidence, task store.Task, base, head, verdictInstruction string) string {
	// Only a genuinely pending hosted-CI snapshot (#380) replaces the legacy
	// green premise. Queue repositories override the premise entirely in
	// queueAwareReviewerPrompt; this selection never returns a queue premise.
	checksPremise := legacyReviewerChecks
	if !pr.ChecksGreen && pr.ChecksPending {
		checksPremise = pendingReviewerChecks
	}
	return reviewerPromptWithChecks(skill, issue, pr, runs, task, base, head, checksPremise, verdictInstruction)
}

// reviewerPromptWithChecks renders the reviewer prompt from the review gate's
// authoritative frozen base and candidate head. No patch text is attached
// (#425): the prompt names the exact Git range so the reviewer reads the
// committed change on demand from its detached worktree, keeping the first
// turn inside the provider input limit for any diff size.
func reviewerPromptWithChecks(skill string, issue issue.Issue, pr merge.PullRequest, runs []reviewRunEvidence, task store.Task, base, head, checksPremise, verdictInstruction string) string {
	checks, _ := json.Marshal(pr.Checks)
	execution, _ := json.Marshal(runs)
	return fmt.Sprintf(`Read the repository and follow the ClickVibe PR review protocol below.
Produce its two-layer Chinese report and structured verdict. The daemon owns the PR and merge.
The daemon fetched the attached GitHub snapshot, including the PR title and body, for
this exact base and HEAD. Use it for remote metadata, CI and PR description criteria.
Use the attached Issue body as the active acceptance contract. The human reply
provides context for the Lead's handoff. For a change to the acceptance criteria,
verify the agreed meaning against the current Issue body.
%s%sYou are in an independent writable temporary worktree at the exact HEAD, and temporary
outputs are allowed. %s For relevant passing jobs, read the candidate workflow
steps or available run evidence to confirm what they cover. Cite the job that covers
each build, typecheck, or test check instead of rerunning it. A green rollup,
a job name, or evidence for another candidate or baseline does not prove that coverage.
Continue the independent diff, test-assertion, and acceptance review. Reuse VALID_LOCAL
only for an equivalent command with adequate declared paths, dependencies and test
assertions. Run targeted checks when scope or assertions are questionable, work spans
modules with integration risk, results conflict, evidence is MISSING or STALE, a prior blocker needs
reproduction, or the Issue requires independent execution. Record the actual commands
and results and cite reused records by ID. Required CI and Manual evidence gates still
apply. Pending, failed, missing, or stale CI proves no coverage.
Do not commit code or make any changes on GitHub. Return the report here.
For the code review, assess the exact candidate and report actual test evidence, failures and gaps.
No patch text is attached: read the exact committed change on demand with the
read-only Git commands at the end of this prompt.
When the diff touches external CLI/API calls, error wrapping, retries, or user notifications,
explicitly check for swallowed error details, unnecessary cross-phase remote reads, unsafe
retries on write operations, misleading recovery instructions, and missing failure-path tests.
Use the daemon run records for execution evidence. When a criterion describes a result of
this review or a later transition, mark it pending post-review verification. Do not require
this review's own verdict or a later state as evidence before returning the verdict.
%s

Use APPROVE when the code, verification and acceptance criteria are all confirmed.
Use CHANGES_REQUIRED for a code, test or PR description defect the Lead can fix.
Use WAIT for an external or environment blocker, or an unresolved contract that
needs a human decision and cannot be resolved by Lead rework. Write the WAIT
decisionBrief as three short parts in plain Chinese. Start by saying whether
you found a defect in the reviewed code, found none, or lack enough evidence.
Give the concrete blocker and available numbers immediately after that. Say
what happened in the same check on the base or say if the base was not checked.
State whether the blocker is new, already present, or of unknown origin.
Explain any necessary jargon.
End with the unresolved decision, missing evidence, or external action. The Lead
coordinates follow-up before any human escalation. If a user decision is needed,
ask for that decision directly. Existing review and merge gates still apply.
Keep exact SHAs, run identifiers, and detailed logs in the full summary evidence.
Use findings objects with a brief summary. For each verified anchor, include the
repository-relative path and a single positive integer line on the right side
of the diff at the reviewed HEAD. Omit both coordinates when unavailable or unverified.
Keep severity, blocking, and summary in structuredFindings.
Use the optional verification array for strings pairing each command or CI check
with its actual result. Record evidence gaps in the report.
Calibrate blocking findings by real-world reachability and cost-benefit: only mark blocking=true for CRITICAL defects or WARNING defects reachable in normal flow or a single common failure. Compound rare-failure chains (e.g., hot-upgrade timing combined with manual config removal or a locked worktree) without silent data corruption or security impact must be non-blocking WARNING/follow-up items and must NOT trip or sustain DESIGN_TRIPPED.
On re-review, prioritize convergence: verify prior blockers and regressions introduced by the new delta rather than stacking progressively rarer fault-injection chains.
APPROVE cannot contain critical or blocking findings, an incomplete scope audit, or a tripped breaker.

%s

Linked issue #%d: %s
Issue body: %s
Human response for this task: %s
Current steering: %s
Target branch: %q
GitHub PR #%d: %s
PR Title: %s
PR Body:
%s

Frozen base SHA: %s
Frozen head SHA: %s
GitHub snapshot: state=%s, mergeable=%s, mergeStateStatus=%s, isDraft=%t, requiredChecksGreen=%t, requiredChecksPending=%t
statusCheckRollup: %s
Daemon run records before this review: %s
Prior review evidence (empty for first review): %s

Read the exact committed change on demand with read-only Git commands only,
always naming both explicit revisions and ending pathspecs with "--"; never
use branch names or HEAD-relative ranges, and never fetch or discover remotes.
Full changed-path inventory (renames list both the old and new path, deletions
show D):
git diff --name-status -M %s %s --
Bounded file or module traversal while judging specific paths:
git diff -M --stat %s %s -- <path>
git diff -M %s %s -- <path>
Exact candidate content: git show %s:<path>
Range semantics: the review gate proved %s is an ancestor of %s, so the
two-dot form above names exactly the same change as the old merge-base
(triple-dot) range. With arbitrary endpoints triple-dot follows a different
merge-base silently, so keep both revisions explicit.
On re-review, first reproduce every prior finding at %s and diff the files
of the prior delta before expanding scope.
If a Git command fails or the evidence is missing or unreadable, report the
exact command with a bounded, single-line, redacted cause as MISSING evidence
plus the effective next step. Never fabricate results, never treat missing
evidence as verified, and never bypass an approval or merge gate because of it.
`, continuedRoundReviewContext(&task), partialDeliveryReviewContext(&task), checksPremise, verdictInstruction, skill, issue.Number, issue.Title, issue.Body, task.ReplyText, strings.Join(task.Steering, "\n"),
		pr.BaseBranch, pr.Number, pr.URL, pr.Title, pr.Body, base, head, pr.State, pr.Mergeable, pr.MergeStatus, pr.IsDraft,
		pr.ChecksGreen, pr.ChecksPending, checks, execution, task.ReviewReport,
		base, head, base, head, base, head, head, base, head, head)
}

// partialDeliveryReviewContext tells the reviewer which part of the
// acceptance contract a human-agreed partial delivery leaves open. It ends
// with a newline, so an ordinary delivery keeps its prompt byte for byte.
func partialDeliveryReviewContext(task *store.Task) string {
	if task.PartialDelivery == nil {
		return ""
	}
	context := "This PR is a partial delivery the human agreed to: it carries no closing line and its merge leaves the source Issue open. " +
		"Review the scope this candidate delivers. The acceptance work it does not deliver is listed in the PR description under " +
		"Remaining acceptance work: do not report that work, or the Issue staying open, as a defect or a missing result. "
	if len(task.PartialDelivery.Deferred) > 0 {
		context += "The human also agreed not to require this declared evidence this round: " +
			strings.Join(task.PartialDelivery.Deferred, ", ") + ". Every other declared requirement is still required. "
	}
	return context + "Use CHANGES_REQUIRED when the PR description misstates the scope: work the candidate does not deliver is " +
		"missing from the remaining list, or work it does deliver is listed there.\n"
}

// continuedRoundReviewContext tells the reviewer of a continued round which
// earlier rounds exist and that their deferred evidence is required again in
// this round. It ends with a newline and returns "" for a first-round task,
// so every first-round reviewer prompt stays byte for byte identical.
func continuedRoundReviewContext(task *store.Task) string {
	if task == nil || len(task.DeliveryHistory) == 0 {
		return ""
	}
	rounds := sortedDeliveryHistory(task.DeliveryHistory)
	refs := make([]string, 0, len(rounds))
	for i, r := range rounds {
		roundNum := r.Round
		if roundNum <= 0 {
			roundNum = i + 1
		}
		refs = append(refs, fmt.Sprintf("round %d as PR #%d", roundNum, r.PRNumber))
	}
	return fmt.Sprintf("This candidate is a continued round (round %d) of the linked Issue: "+
		"earlier rounds merged as partial deliveries (%s). "+
		"The deferred evidence of those earlier rounds is required again in this round. "+
		"The earlier rounds are not part of this diff: review only what this candidate changes.\n",
		taskDeliveryRound(task), strings.Join(refs, ", "))
}

// reviewerOutputSchema returns the daemon-owned structured-output schema
// for the reviewer backend. Only Claude consumes the terminal
// structured_output; every other backend gets an empty schema and keeps the
// bare-JSON parser instruction.
func reviewerOutputSchema(backend string) string {
	if backend == config.BackendClaude {
		return review.VerdictJSONSchema
	}
	return ""
}

func requirements(issue issue.Issue, steering []string, reply string) string {
	return fmt.Sprintf("\nIssue #%d: %s\n%s\n\nHuman answer:\n%s\n\nSteering:\n%s",
		issue.Number, issue.Title, issue.Body, reply, strings.Join(steering, "\n"))
}

func buildPRBody(task *store.Task) string {
	if task.PartialDelivery != nil {
		return buildPartialPRBody(task)
	}
	body := fmt.Sprintf("Closes #%d", task.IssueNumber)
	if task.PRBody != "" {
		body += "\n\n" + task.PRBody
	}
	return body
}

// buildPartialPRBody is the description of a partial delivery: a plain
// reference instead of the closing line, so a merge into the default branch
// leaves the source Issue open, followed by the work this round does not
// deliver.
func buildPartialPRBody(task *store.Task) string {
	body := fmt.Sprintf("Refs #%d\n\n> **部分交付 / Partial delivery** — 本 PR 合并后不关闭 #%d，来源 Issue 保持打开。",
		task.IssueNumber, task.IssueNumber)
	if remaining := strings.TrimSpace(task.PartialDelivery.Remaining); remaining != "" {
		body += "\n>\n> **剩余验收事项 / Remaining acceptance work**（人已确认本轮不交付）:\n>\n" +
			"> " + strings.Join(strings.Split(remaining, "\n"), "\n> ")
	}
	if task.PRBody != "" {
		body += "\n\n" + task.PRBody
	}
	return body
}

// partialDeliveryContext rides on every Lead turn of a task with a recorded
// decision: it says what every later done verdict must declare.
func partialDeliveryContext(task *store.Task) string {
	if task.PartialDelivery == nil {
		return ""
	}
	context := fmt.Sprintf("\nA partial delivery is in effect: the human agreed in Lead turn %d. "+
		"Every done verdict must declare partial_delivery with the acceptance work that remains. "+
		"Never close #%d with a closing keyword in pr_body, in remaining or in a commit message.", task.PartialDelivery.TurnID, task.IssueNumber)
	if len(task.PartialDelivery.Deferred) > 0 {
		context += " The human agreed not to require this declared evidence this round: " +
			strings.Join(task.PartialDelivery.Deferred, ", ") + "."
	}
	return context
}

func safeAttentionReport(report string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(report))
}

// Documented formal decision commands, verbatim from the Lead prompt. They
// ride in rejection nudges and fixed pause causes, so they are daemon-owned
// constant vocabulary.
const (
	leadShapeDone       = `cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE`
	leadShapeNeedsInput = `cv-worker decide needs_input --turn ID --message-file PATH --option OPTION`
	leadShapeAnswer     = `cv-worker decide answer --turn ID --message-file PATH`
	leadShapeReview     = `cv-worker decide review --turn ID --message-file PATH`
	leadShapeNoChanges  = `cv-worker decide no_changes --turn ID --message-file PATH`
	// The two shapes a partial delivery adds to an answer and to a done verdict.
	leadShapeAnswerPartial = `cv-worker decide answer --turn ID --message-file PATH --delivery-decision partial --deferred-evidence NAME --continue-work`
	leadShapeDonePartial   = `cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE --remaining-file REMAINING_FILE`
)

// leadVerdictShapeGuide renders every supported verdict shape for an unknown
// or malformed verdict.
func leadVerdictShapeGuide() string {
	return "- done: " + leadShapeDone + "\n" +
		"- needs_input: " + leadShapeNeedsInput + "\n" +
		"- answer: " + leadShapeAnswer + "\n" +
		"- review: " + leadShapeReview + "\n" +
		"- no_changes: " + leadShapeNoChanges
}

// leadRequestLine folds one already-safe judged excerpt into a single bounded
// appendix line. The audit field policy redacted and bounded the intact text
// before this display cut, so the cut can never split a secret shape.
func leadRequestLine(text string) string {
	line := strings.Join(strings.Fields(safeAttentionReport(text)), " ")
	runes := []rune(line)
	if len(runes) > leadRequestLineRunes {
		return string(runes[:leadRequestLineRunes]) + "..."
	}
	return line
}

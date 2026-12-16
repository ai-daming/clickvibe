package runner

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestSafeAttentionReportPreservesFullContentAndStripsControlChars(t *testing.T) {
	tail := "FINAL_ACTIONABLE_REASON"
	long := "  " + strings.Repeat("证据", 1500) + "\x00\x07\n\t" + tail + "  " // > 3000 runes

	got := safeAttentionReport(long)
	if strings.ContainsAny(got, "\x00\x07") {
		t.Fatalf("control chars were not stripped: %q", got)
	}
	if !strings.HasSuffix(got, "\n\t"+tail) {
		t.Fatalf("long attention report was truncated or malformed; tail=%q", got[len(got)-40:])
	}
}

func TestLeadPromptDocumentsNoChangesClosure(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 7, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		`cv-worker decide no_changes --turn ID --message-file PATH`,
		"「无需继续改动，结单」 or 「暂不修复」",
		"current turn received a fresh human needs_input reply",
		"no new commits",
		"staged, unstaged or untracked edits",
		"no worker is running",
		"A worker result, a review finding or your own judgement is never that authorization",
		"Keep private human replies and steering out of the summary",
		"The daemon uses the existing review gate for review. Use done after implementation.",
		"recorded as merged",
		"otherwise cancelled",
		// The established verdicts stay documented.
		`cv-worker decide done --turn ID --message-file PATH`,
		`cv-worker decide needs_input --turn ID --message-file PATH`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing no_changes guidance %q", want)
		}
	}
}

// A Lead that is only told to omit the closing line cannot know who writes
// it or who closes the Issue, and asks a person to delete it by hand. Work
// the merge would bury in a closed Issue is raised once, before done, and
// only work nothing else in the pipeline can settle; the human then tracks it
// in a follow-up Issue or agrees to a partial delivery that keeps the source
// Issue open.
func TestLeadPromptStatesWhoClosesTheSourceIssue(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 7, Title: "Fixture", Body: "Fix it.", State: "open"}
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		// An ordinary delivery keeps its closing line and its closure; only a
		// partial delivery is exempt from each.
		`Omit the issue-closing line: the daemon publishes the PR description, with "Closes #<issue>" as its fixed first line unless a partial delivery is in effect`,
		"Never ask anyone to edit or remove the PR description: a later delivery writes it back",
		"A merge the daemon performs closes the source Issue whatever the description says, again unless a partial delivery is in effect",
		// The question is bounded to work nothing in the pipeline can settle,
		// and asked before done.
		"When acceptance work cannot be delivered this round (for example a check that needs an environment or a counterpart only a person can arrange), do not submit done yet and do not leave it untracked",
		"raise it as a needs_input decision on how it is tracked",
		// The human picks how the work is tracked.
		"The human has two ways to track it. Either the human opens a follow-up Issue, which you cannot create",
		// A partial delivery is recorded only on the answer to the human's own
		// reply, with the evidence the human agreed to defer, and can be withdrawn.
		"Or the human agrees to a partial delivery, which keeps the source Issue open for the remaining work: on the answer to that reply run",
		`cv-worker decide answer --turn ID --message-file PATH --delivery-decision partial --deferred-evidence NAME --continue-work`,
		"naming each declared CI or Manual evidence the human agreed not to require this round",
		// The human's agreement already lets the work go on: recording it
		// must not park the task on its question again.
		"and keep working",
		// A withdrawal lets the next merge close the Issue again: it stands on
		// the human's exact words, never on a reading of another reply.
		`Use --delivery-decision complete when the human withdraws that agreement`,
		"only when the human's reply bound to that turn is exactly 取消部分交付",
		// Every later done declares the work that remains; the daemon then
		// publishes and merges without closing the Issue.
		"While the agreement is in effect, submit each done decision by running",
		`cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE --remaining-file REMAINING_FILE`,
		"the daemon then publishes the PR without a closing line and leaves the source Issue open after the merge",
		// GitHub also closes an Issue from a commit message, and a published
		// history is never rewritten.
		"Never write a closing keyword for the source Issue in pr_body, in remaining or in a commit message",
		"the daemon never force-pushes a reworded history",
		`Have every commit refer to the Issue as "Refs #<issue>"`,
		// The Issue-body change keeps the existing authorization rules, and only
		// a follow-up Issue the human opened is named, without closing it.
		"An Issue-body change the human's reply explicitly authorizes follows the existing authorization rules",
		"Name a follow-up Issue the human has opened in pr_body as a plain reference, without a closing keyword",
		"Keep private human replies and steering out of pr_body, summary and remaining",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing guidance on the closing line and the source Issue %q", want)
		}
	}
	// The two partial-delivery shapes are daemon-owned vocabulary: the
	// rejection nudges quote exactly what the prompt documents.
	for _, shape := range []string{leadShapeAnswerPartial, leadShapeDonePartial} {
		if !strings.Contains(prompt, shape) {
			t.Fatalf("lead prompt does not document the verdict shape %s", shape)
		}
	}
}

func TestReviewerPromptUsesCIEvidenceInsteadOfBlanketReruns(t *testing.T) {
	pr := merge.PullRequest{
		HeadSHA: "head-sha", BaseSHA: "base-sha", ChecksGreen: true,
		Checks: []merge.CheckEvidence{{Name: "apps-daemon", Status: "COMPLETED", Conclusion: "SUCCESS"}},
	}
	issue := discovery.Issue{Repo: "test/prompts", Number: 7, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(reviewerPrompt("skill", issue, pr, nil, store.Task{}, "base-sha", "head-sha", legacyVerdictInstruction)), " ")
	for _, want := range []string{
		// The frozen candidate binding and its rendered passing job stay attached.
		"Frozen base SHA: base-sha",
		"Frozen head SHA: head-sha",
		`"name":"apps-daemon"`,
		// CI evidence policy: reuse covered checks, verify remaining gaps in scope,
		// and keep required CI gates authoritative over local runs.
		"instead of rerunning it",
		"Run targeted checks when scope or assertions are questionable",
		"Reuse VALID_LOCAL only for an equivalent command",
		"Required CI and Manual evidence gates still apply.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("reviewer prompt is missing CI evidence guidance %q", want)
		}
	}
	if strings.Contains(prompt, "tests directly") || strings.Contains(prompt, "Run the repository's build") {
		t.Fatal("reviewer prompt reintroduced the blanket build/typecheck/test rerun directive")
	}
}

// Issue #425: the reviewer prompt carries the review gate's authoritative
// frozen base and candidate head and no patch text: the reviewer reads the
// committed change on demand through the fixed explicit Git range.
func TestReviewerPromptUsesGateRangeInsteadOfAttachedDiff(t *testing.T) {
	const patchLine = "@@ -1,2 +1,900 @@ unique removed hunk content"
	pr := merge.PullRequest{Number: 42, HeadSHA: "snapshot-head", BaseSHA: "snapshot-base",
		ChecksGreen: true, Checks: []merge.CheckEvidence{{Name: "apps-daemon", Status: "COMPLETED", Conclusion: "SUCCESS"}}}
	prompt := reviewerPrompt("skill", discovery.Issue{Number: 7}, pr, nil, store.Task{}, "frozen-base", "frozen-head", legacyVerdictInstruction)
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt = strings.Join(strings.Fields(prompt), " ")
	for _, want := range []string{
		// The gate's frozen endpoints are authoritative over the PR snapshot SHAs.
		"Frozen base SHA: frozen-base",
		"Frozen head SHA: frozen-head",
		// Full inventory plus bounded traversal, explicit revisions and "--".
		"git diff --name-status -M frozen-base frozen-head --",
		"git diff -M --stat frozen-base frozen-head -- <path>",
		"git diff -M frozen-base frozen-head -- <path>",
		"git show frozen-head:<path>",
		// Renames and deletions stay covered by the inventory command.
		"renames list both the old and new path, deletions",
		// Two-dot versus the old triple-dot semantics is explained.
		"the two-dot form above names exactly the same change as the",
		"old merge-base (triple-dot) range",
		// Re-review starts from the prior findings.
		"On re-review, first reproduce every prior finding at frozen-head",
		// Missing or unreadable Git evidence stays bounded and redacted.
		"bounded, single-line, redacted cause as MISSING evidence",
		"never bypass an approval or merge gate",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("reviewer prompt is missing Git range guidance %q", want)
		}
	}
	for _, stale := range []string{
		"Exact committed diff:", // the eager full-patch attachment (#425)
		"snapshot-base",         // PR snapshot SHAs never replace the frozen gate values
		"snapshot-head",
		patchLine, // no raw patch text may ride along
	} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("reviewer prompt kept stale diff attachment %q", stale)
		}
	}
}

func TestReviewerPromptExampleParsesAuditEvidence(t *testing.T) {
	skill, err := review.LoadSkill("")
	if err != nil {
		t.Fatal(err)
	}
	prompt := reviewerPrompt(skill, discovery.Issue{}, merge.PullRequest{}, nil, store.Task{}, "base-sha", "head-sha", legacyVerdictInstruction)
	_, example, found := strings.Cut(prompt, "Return one JSON object, with no Markdown fences:\n")
	if !found {
		t.Fatal("reviewer prompt omitted the JSON verdict example")
	}
	example, _, _ = strings.Cut(example, "\n")
	got, err := review.Parse(example)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Findings) != 1 || len(got.FindingLocations) != 1 ||
		got.FindingLocations[0].Path == "" || got.FindingLocations[0].Line <= 0 {
		t.Fatalf("example is missing a finding with a path and line: %+v", got)
	}
	if len(got.Verification) == 0 || strings.TrimSpace(got.Verification[0]) == "" {
		t.Fatalf("example is missing verification evidence: %+v", got)
	}
	for _, want := range []string{
		"right side of the diff at the reviewed HEAD",
		"Omit both coordinates when unavailable or unverified.",
		"each command or CI check with its actual result",
	} {
		if !strings.Contains(strings.Join(strings.Fields(prompt), " "), want) {
			t.Errorf("reviewer prompt is missing %q", want)
		}
	}
}

func TestLeadPromptRequiresEmpiricalVerification(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 8, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		"Match verification to the change",
		"reproduce the bug before the fix",
		"rerun the same reproduction afterward",
		"when feasible",
		"disclose any verification limits",
		"measured, reproducible before/after results under comparable conditions",
		"concrete evidence for claimed invariants",
		"lightweight checks suffice for simple docs or copy changes",
		"In pr_body, record reproducible commands or steps and actual evidence",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing empirical verification guidance %q", want)
		}
	}
}

// Issue #326: the Lead delegates substantive changes, checks worker evidence on
// a bounded scope, and leaves comprehensive review to the independent Reviewer.
func TestLeadPromptDelegatesChangesAndChecksWorkerEvidence(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "release/326"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 326, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		"Delegate substantive code and test changes",
		"Check worker evidence",
		"Use base SHA base-sha as the integration scope reference",
		"git diff --check",
		"scope summary",
		"quick compile or smoke check",
		"independent Reviewer owns comprehensive code review and change-appropriate independent verification",
		"actual changed files, and commit",
		"Coordinate any conflicts",
		"Cherry-pick the appropriate verified commits into the Lead worktree before closing the worker",
		"cherry-pick or baseline merge conflict or a failed worker reaches a human-owned blocker",
		"single-line redacted cause",
		"actionable human request",
		"offer only options valid for the current state",
		`cv-worker decide needs_input --turn ID --message-file PATH --option OPTION`,
		`cv-worker decide done --turn ID --message-file PATH --pr-body-file PR_FILE`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing delegation guidance %q", want)
		}
	}
	evidence := strings.Index(prompt, "Check worker evidence")
	changes := strings.Index(prompt, "actual changed files")
	pick := strings.Index(prompt, "Cherry-pick the appropriate verified commits")
	if evidence < 0 || changes < 0 || pick < 0 || evidence > pick || changes > pick {
		t.Fatal("worker evidence and actual change checks must precede cherry-pick")
	}
	for _, stale := range []string{
		"Review the complete candidate", // obsolete Lead-side full-candidate review
		"Review the worker changes",     // obsolete direct order; Lead checks worker evidence instead
		"rerun the relevant checks",     // replaced by targeted integration checks after baseline sync
		"CLICKVIBE_BROWSER_QA",
		"Playwright",
		"out_of_scope_files",
		"--files",
		"distinct write scope",
		"file ownership",
	} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("lead prompt kept obsolete guidance %q", stale)
		}
	}
}

// Issue #326: strict baseline keeps the origin sync explicit with targeted
// checks, a bounded drift cap, and no history rewrite.
func TestLeadPromptBaselineSyncAnchors(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "release/326"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 326, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		"latest origin/release/326",
		"base_branch_stale mailbox event, confirm no worker is running",
		"fetch origin/release/326",
		"merge it into the task branch in the Lead worktree",
		"Delegate any conflict fixes to a Worker",
		"run targeted integration checks on the merged result against the refreshed base",
		"report done again",
		"Sync rounds do not consume review rounds",
		fmt.Sprintf("after %d consecutive drifts", maxBaseDriftRounds),
		"Never rewrite published history",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing baseline sync guidance %q", want)
		}
	}
}

// Issue #326: a Design Reset round still delegates, including the repro, and
// retains the single active worker cap.
func TestLeadPromptDesignResetDelegatesRepro(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 326, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", designResetReport)), " ")
	for _, want := range []string{
		"frozen contract invariant",
		"Delegate the original repro and the applicable adjacent frozen-scope checks to the worker",
		"one active worker",
		"own worktree",
		"Coordinate any conflicts",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("design reset prompt is missing %q", want)
		}
	}
	for _, stale := range []string{"out_of_scope_files", "--files"} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("design reset prompt kept obsolete file assignment guidance %q", stale)
		}
	}
	if strings.Contains(prompt, "Verify the original repro") {
		t.Fatal("design reset prompt still tells Lead to verify the original repro directly")
	}
}

// Both the initial dispatch and ordinary scoping keep delegation
// outcome-oriented and leave investigation, technical design and peer
// interface coordination to Workers.
func TestLeadDispatchDelegatesIndependentlyUsefulOutcomes(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 9, Title: "Fixture", Body: "Fix it.", State: "open"}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }

	for name, prompt := range map[string]string{
		"initial": norm(leadDispatchPrompt(repo, issue, nil)),
		"normal":  norm(leadPrompt(repo, issue, "base-sha", nil, "", "")),
	} {
		for _, want := range []string{
			"Dispatch independent outcomes in parallel",
			"Check only gaps that affect how to split the work",
			"brief outcome",
			"essential missing context",
			"Leave technical design to Workers",
			"cv-worker spawn --label LABEL",
			"agree on interfaces with each other",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("%s Lead prompt is missing %q: %s", name, want, prompt)
			}
		}
		if name == "initial" && !strings.Contains(prompt, "For one cohesive change") {
			t.Fatalf("initial Lead prompt is missing %q: %s", "For one cohesive change", prompt)
		}
		if name == "normal" && !strings.Contains(prompt, "If unavailable") {
			t.Fatalf("normal Lead prompt is missing %q: %s", "If unavailable", prompt)
		}
	}

	worker := norm(workerAssignmentPrompt(WorkerSpec{Label: "outcome", Prompt: "Implement the outcome."}, config.Role{Backend: config.BackendPi, Model: "test"}))
	for _, want := range []string{
		"implementation details and tests",
		"coordinate interfaces directly with peer Workers",
		"cv-worker talk",
	} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker prompt is missing ownership guidance %q: %s", want, worker)
		}
	}
	if got := strings.Count(worker, "Implement only this assignment in your detached worktree."); got != 1 {
		t.Fatalf("worker prompt implementation scope appears %d times, want 1", got)
	}
}

// Issue #413: Lead delegates all edits and uses talk for free-form peer
// conversation distinct from formal send dispatch.
func TestLeadPromptDocumentsTalkAndDelegatedEdits(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 413, Title: "Fixture", Body: "Fix it.", State: "open"}
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		"Delegate all code and test edits, including small interface fixes and baseline or cherry-pick conflict fixes, to Workers",
		"integrate verified Worker commits and check the integrated result",
		"send is Lead-only",
		"cv-worker talk WORKER_ID --message TEXT (or --message-file PATH)",
		"free-form conversation with a worker on any topic",
		"Talk proactively or reply when useful",
		"Proactively notify a Worker when its scope, interfaces, or dependencies change materially",
		"does not limit ordinary communication",
		"talk does not replace formal dispatch",
		"edit any file in its own worktree",
		"agree on interfaces with each other",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing talk guidance %q", want)
		}
	}
	if strings.Contains(prompt, "Make only targeted conflict or interface fixes") {
		t.Fatal("lead prompt kept the Lead-side code edit exception")
	}
	for _, stale := range []string{"--files", "disjoint paths", "file ownership"} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("lead prompt kept obsolete file assignment guidance %q", stale)
		}
	}
}

// Issue #413: Workers see the controller roster, can query it on demand, and
// can talk to the Lead or a same-task peer mid-turn without suspending work.
func TestWorkerAssignmentPromptDocumentsTeamAndTalk(t *testing.T) {
	spec := WorkerSpec{Label: "talk", Prompt: "Implement the assignment."}
	prompt := workerAssignmentPrompt(spec, config.Role{Backend: config.BackendPi, Model: "test"})
	for _, want := range []string{
		"The controller sends your initial team roster with this assignment",
		"cv-worker team on demand",
		"cv-worker talk lead --message TEXT (or --message-file PATH)",
		"or cv-worker talk WORKER_ID for a same-task peer",
		"free-form message on any topic (greetings, questions, notes)",
		"Replies are optional",
		"Keep working while awaiting a reply",
		"do not suspend your turn",
		"talk is ordinary conversation, not formal dispatch",
		"formal send is Lead-only",
		"coordinate interfaces",
		"edit any file",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("worker prompt is missing team or talk guidance %q", want)
		}
	}
	for _, stale := range []string{"Assigned file boundaries", "out_of_scope_files", "--files"} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("worker prompt kept obsolete file assignment guidance %q", stale)
		}
	}
}

// Issue #418: an ordinary material decision speaks plain Chinese to the
// decision-maker, leads with progress/blocker/why-human, explains technical
// identifiers only when they change the decision, and states each option's
// outcome and trade-off with one explicit recommendation. Recoverable work
// stays with the Lead instead of being escalated.
func TestLeadPromptNeedsInputPlainChineseDecisionContract(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 418, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		// The existing wire shape stays documented unchanged.
		`cv-worker decide needs_input --turn ID --message-file PATH --option OPTION`,
		// Plain-language, decision-oriented question contract.
		"Write the question and every option in concise plain Chinese",
		"start with the progress, the concrete blocker, and why you cannot decide or fix it alone",
		"Avoid low-level jargon",
		"briefly explain a technical identifier only when it changes the decision",
		// Options carry outcomes, trade-offs, and one explicit recommendation.
		"state each option's outcome and concrete trade-off",
		"recommend one with a one-sentence reason so the human can confirm by reply",
		// Recoverable work stays with the Lead instead of the human.
		"Steer or redispatch recoverable work yourself; escalate only when a human must decide or act",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing plain-Chinese needs_input guidance %q", want)
		}
	}
}

// Issue #418: needs_input triggered by a human-owned blocker (cherry-pick or
// baseline merge conflict, failed worker) still names the phase, keeps one
// bounded redacted cause without credentials or private log content, gives an
// actionable human request, and offers only options valid for the current
// state and pending effect.
func TestLeadPromptNeedsInputHumanOwnedFailureContract(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 418, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		"cherry-pick or baseline merge conflict or a failed worker reaches a human-owned blocker",
		"Name the phase",
		"a bounded specific single-line redacted cause",
		"specific single-line redacted cause",
		"an actionable human request",
		"omit credentials and private log content",
		"offer only options valid for the current state and pending effect",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing human-owned failure needs_input guidance %q", want)
		}
	}
}

// Issue #418: a confirmed external CI blocker escalates immediately with the
// existing options:[] no-option behavior and no invented options; the question
// is concise plain Chinese naming the failed check and the human recovery
// step, with one bounded redacted cause and the remote-write safeguard kept.
func TestCiRepairBriefExternalBlockerNeedsInputContract(t *testing.T) {
	// The brief is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(ciRepairBrief), " ")
	for _, want := range []string{
		// Immediate escalation keeps the existing no-option behavior: confirmed
		// external blockers go out with empty options.
		"immediately run",
		`cv-worker decide needs_input --turn ID --message-file PATH`,
		`omit --option`,
		"without inventing options",
		// The escalation names the CI repair phase and speaks without
		// low-level jargon so a non-expert can act on it.
		"Name the CI repair phase",
		"Avoid low-level jargon",
		// The question is plain Chinese naming the check, the human recovery
		// step, and why only a person can perform it.
		"concise plain Chinese",
		"the progress so far, the concrete blocked check, and the human recovery action plus why only a person can perform it",
		"name the failed check and the actionable recovery step in the question",
		"briefly explain a technical identifier only when it changes the decision",
		// Redaction and remote-write safeguards stay intact.
		"single-line redacted cause",
		"omit credential values and private log content",
		"The daemon owns all remote writes",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("ci repair brief is missing external blocker needs_input guidance %q", want)
		}
	}
}

// Issue #418: for the usual repo config (no Git merge queue) the rendered
// Lead prompt itself carries the ciRepairBrief escalation wording, so the
// production inclusion path is covered, not just the standalone constant.
// #435: the Claude verdict instruction names the provided output schema
// without prohibiting ordinary prose, and the non-queue path still selects
// the pending-CI premise when required checks are genuinely pending.
func TestQueueAwareReviewerPromptClaudePremiseAndSchema(t *testing.T) {
	issue := discovery.Issue{Repo: "test/prompts", Number: 435, Title: "Fixture", Body: "Fix it.", State: "open"}
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main",
		Roles: config.Roles{Reviewer: config.Role{Backend: config.BackendClaude, Model: "claude"}}}
	pending := merge.PullRequest{HeadSHA: "head-sha", ChecksGreen: false, ChecksPending: true,
		Checks: []merge.CheckEvidence{{Name: "apps-daemon", Status: "IN_PROGRESS"}}}
	green := merge.PullRequest{HeadSHA: "head-sha", ChecksGreen: true,
		Checks: []merge.CheckEvidence{{Name: "apps-daemon", Status: "COMPLETED", Conclusion: "SUCCESS"}}}

	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	// Ordinary non-queue repo with pending required checks: pending premise
	// plus the structured Claude instruction, never the legacy JSON example.
	prompt := norm(queueAwareReviewerPrompt(repo, "skill", issue, pending, nil, store.Task{}, "head-sha", "base-sha"))
	for _, want := range []string{
		"The required GitHub checks for this exact candidate are still pending",
		"Deliver the verdict using the provided output schema",
		"Include breakerState and scopeAudit when reporting an audit",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("Claude pending prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, "Return one JSON object") {
		t.Fatal("Claude prompt kept the legacy bare-JSON instruction")
	}
	// Legacy green route keeps the Claude schema instruction too.
	legacy := norm(queueAwareReviewerPrompt(repo, "skill", issue, green, nil, store.Task{}, "head-sha", "base-sha"))
	if !strings.Contains(legacy, "Deliver the verdict using the provided output schema") ||
		strings.Contains(legacy, "The required GitHub checks") || strings.Contains(legacy, "Return one JSON object") {
		t.Fatalf("legacy Claude route lost the schema instruction or gained a wrong premise: %s", legacy)
	}

	// Other backends keep the same CI premise and use the review command.
	piRepo := repo
	piRepo.Roles.Reviewer = config.Role{Backend: config.BackendPi, Model: "test-model"}
	piPending := norm(queueAwareReviewerPrompt(piRepo, "skill", issue, pending, nil, store.Task{}, "head-sha", "base-sha"))
	for _, want := range []string{
		"The required GitHub checks for this exact candidate are still pending",
		"Submit the formal decision using the review command",
	} {
		if !strings.Contains(piPending, want) {
			t.Fatalf("legacy pending reviewer prompt is missing %q", want)
		}
	}
	if strings.Contains(piPending, "provided output schema") || strings.Contains(piPending, "Return one JSON object") {
		t.Fatal("legacy backend prompt wrongly received the Claude schema instruction")
	}

	// Native Git merge queue: the queue premise stays and Claude keeps the
	// structured instruction; the pending premise never appears.
	queueRepo := repo
	queueRepo.GitMergeQueue = &config.GitMergeQueue{}
	queuePrompt := norm(queueAwareReviewerPrompt(queueRepo, "skill", issue, pending, nil, store.Task{}, "head-sha", "base-sha"))
	for _, want := range []string{
		"This repository uses the native Git merge queue",
		"Deliver the verdict using the provided output schema",
	} {
		if !strings.Contains(queuePrompt, want) {
			t.Fatalf("queue Claude prompt is missing %q", want)
		}
	}
	if strings.Contains(queuePrompt, "The required GitHub checks") {
		t.Fatal("queue prompt wrongly carried the pending-CI premise")
	}
	queuePi := piRepo
	queuePi.GitMergeQueue = &config.GitMergeQueue{}
	queuePiPrompt := norm(queueAwareReviewerPrompt(queuePi, "skill", issue, green, nil, store.Task{}, "head-sha", "base-sha"))
	if !strings.Contains(queuePiPrompt, "This repository uses the native Git merge queue") ||
		!strings.Contains(queuePiPrompt, "Submit the formal decision using the review command") || strings.Contains(queuePiPrompt, "Return one JSON object") {
		t.Fatalf("queue Pi prompt lost its premise or formatting guidance: %s", queuePiPrompt)
	}
}

func TestLeadPromptIncludesCiRepairExternalBlockerWording(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 418, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		// Phase naming and plain-Chinese structure survive rendering.
		"Name the CI repair phase",
		"Avoid low-level jargon",
		"the progress so far, the concrete blocked check, and the human recovery action plus why only a person can perform it",
		"name the failed check and the actionable recovery step in the question",
		// The escalation command keeps empty options for confirmed blockers.
		`cv-worker decide needs_input --turn ID --message-file PATH`,
		`omit --option`,
		"without inventing options",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("rendered lead prompt is missing ci repair needs_input guidance %q", want)
		}
	}
}

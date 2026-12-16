package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func fixedFirstRoundFixtures() (config.Repo, issue.Issue, merge.PullRequest, store.Task, store.Task) {
	repo := config.Repo{Repo: "example/project", BaseBranch: "main"}
	iss := issue.Issue{
		Repo:   repo.Repo,
		Number: 42,
		Title:  "Support multi-round partial delivery",
		Body:   "## Acceptance Criteria\n- [x] Core API\n- [ ] Real-tenant verification\n\n## Verification\n- CI: build\n- Manual: real-tenant | ./verify.sh\n",
		State:  "open",
	}
	pr := merge.PullRequest{
		Number:      101,
		URL:         "https://github.com/example/project/pull/101",
		Title:       "Deliver core API",
		Body:        "Summary of changes",
		BaseBranch:  "main",
		HeadSHA:     "head-sha-42",
		BaseSHA:     "base-sha-42",
		State:       "OPEN",
		Mergeable:   "MERGEABLE",
		MergeStatus: "CLEAN",
		ChecksGreen: true,
		Checks:      []merge.CheckEvidence{{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"}},
	}
	ordinary := store.Task{
		ID:          "task-42",
		Repo:        repo.Repo,
		IssueNumber: 42,
		Steering:    []string{"Keep diffs small."},
		ReplyText:   "Proceed with core API first.",
	}
	partial := ordinary
	partial.PartialDelivery = &store.TaskPartialDelivery{
		TurnID:    7,
		Deferred:  []string{"real-tenant"},
		Remaining: "- [ ] Real-tenant verification",
	}
	return repo, iss, pr, ordinary, partial
}

// First-round Lead and Reviewer prompts must remain byte-for-byte identical
// to before continued-round context was added. The digests below are captured
// for fixedFirstRoundFixtures; the Lead digests were refreshed after refining
// the shared dispatch guidance.
func TestFirstRoundPromptsByteIdentical(t *testing.T) {
	const (
		wantLeadNoReview   = "84dac411305241bed7f2d86b0b53b94f01b186bd1c07eb384859b12714e64aca"
		wantLeadWithReview = "887392cb33301f1d94b4baa124bfe681c46a085751bdeb98cabaf7ca7b40f9ac"
		wantRevOrdinary    = "056aaffcf7acb2c20d70a65c925f14ba8d0568892b44c54e2424e3a1df473d7b"
		wantRevPartial     = "912d521dd3ad8c57491cd02599458ccd0900f2d9e0898963898b3d1e506c4583"
	)
	repo, iss, pr, ordinary, partial := fixedFirstRoundFixtures()

	if got := sha256Hex(leadPrompt(repo, iss, "base-sha-42", ordinary.Steering, ordinary.ReplyText, "")); got != wantLeadNoReview {
		t.Errorf("first-round leadPrompt (no prior review) sha256 = %s, want %s", got, wantLeadNoReview)
	}
	if got := sha256Hex(leadPrompt(repo, iss, "base-sha-42", ordinary.Steering, ordinary.ReplyText, `{"decision":"CHANGES_REQUIRED","summary":"fix edge case"}`)); got != wantLeadWithReview {
		t.Errorf("first-round leadPrompt (with prior review) sha256 = %s, want %s", got, wantLeadWithReview)
	}
	if got := sha256Hex(reviewerPrompt("review-skill", iss, pr, nil, ordinary, "base-sha-42", "head-sha-42", legacyVerdictInstruction)); got != wantRevOrdinary {
		t.Errorf("first-round ordinary reviewerPrompt sha256 = %s, want %s", got, wantRevOrdinary)
	}
	if got := sha256Hex(reviewerPrompt("review-skill", iss, pr, nil, partial, "base-sha-42", "head-sha-42", legacyVerdictInstruction)); got != wantRevPartial {
		t.Errorf("first-round partial reviewerPrompt sha256 = %s, want %s", got, wantRevPartial)
	}
	if leadDeliveryHistoryContext(iss.Number, nil) != "" {
		t.Errorf("leadDeliveryHistoryContext(nil) must be empty")
	}
	if continuedRoundReviewContext(&ordinary) != "" || continuedRoundReviewContext(&partial) != "" {
		t.Errorf("continuedRoundReviewContext must be empty for first-round tasks")
	}
}

// A continued round's Lead prompt renders each finished round oldest first
// with its PR number and URL, deferred evidence names, and remaining work,
// followed by the ordinary-round rules.
func TestLeadPromptContinuedRoundHistoryAndRules(t *testing.T) {
	repo, iss, _, ordinary, _ := fixedFirstRoundFixtures()
	mergedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	history := []store.TaskDeliveryRound{
		{
			Round:     1,
			PRNumber:  101,
			PRURL:     "https://github.com/example/project/pull/101",
			Deferred:  []string{"real-tenant", "e2e"},
			Remaining: "- [ ] Real-tenant verification\n- [ ] E2E smoke check",
			MergedAt:  mergedAt,
		},
		{
			Round:     2,
			PRNumber:  118,
			PRURL:     "https://github.com/example/project/pull/118",
			Deferred:  []string{"real-tenant"},
			Remaining: "- [ ] Real-tenant verification",
			MergedAt:  mergedAt.Add(24 * time.Hour),
		},
	}

	prompt := leadPrompt(repo, iss, "base-sha-42", ordinary.Steering, ordinary.ReplyText, "", history...)

	// Every element must appear in order: header -> round 1 -> round 2 -> rules.
	ordered := []string{
		"Prior partial-delivery rounds (this is round 3 of Issue #42):",
		"- Round 1: merged PR #101 (https://github.com/example/project/pull/101)",
		"Deferred evidence: real-tenant, e2e",
		"- [ ] Real-tenant verification",
		"- [ ] E2E smoke check",
		"- Round 2: merged PR #118 (https://github.com/example/project/pull/118)",
		"Deferred evidence: real-tenant",
		"Remaining acceptance work: - [ ] Real-tenant verification",
		"This is an ordinary delivery round of Issue #42: deliver the remaining acceptance work above, with the Issue body's unchecked acceptance criteria as the source of truth.",
		"Every declared CI and Manual evidence is required again in this round (nothing from earlier rounds stays deferred).",
		"This round's PR is an ordinary one whose merge closes Issue #42.",
		"If this round again can only deliver part of the work, it must go through the partial-delivery flow again: ask the human first via needs_input and record their agreement — never decide alone.",
	}
	cursor := 0
	for _, want := range ordered {
		idx := strings.Index(prompt[cursor:], want)
		if idx < 0 {
			t.Fatalf("leadPrompt missing expected substring %q after offset %d:\n%s", want, cursor, prompt)
		}
		cursor += idx + len(want)
	}

	// Out-of-order history still renders oldest first (round 1 before round 2).
	reversed := []store.TaskDeliveryRound{history[1], history[0]}
	if got := leadPrompt(repo, iss, "base-sha-42", ordinary.Steering, ordinary.ReplyText, "", reversed...); got != prompt {
		t.Fatalf("leadPrompt did not sort delivery history oldest first")
	}

	// resumeLeadPrompt also carries the task's delivery history.
	resumedTask := ordinary
	resumedTask.Title = iss.Title
	resumedTask.DeliveryHistory = history
	resumed := resumeLeadPrompt(repo, resumedTask, "base-sha-42")
	for _, want := range []string{
		"Prior partial-delivery rounds (this is round 3 of Issue #42):",
		"PR #101 (https://github.com/example/project/pull/101)",
		"PR #118 (https://github.com/example/project/pull/118)",
	} {
		if !strings.Contains(resumed, want) {
			t.Errorf("resumeLeadPrompt missing %q", want)
		}
	}

	// A round that deferred nothing renders explicitly as none.
	noDeferred := leadDeliveryHistoryContext(42, []store.TaskDeliveryRound{{
		Round:     1,
		PRNumber:  99,
		PRURL:     "https://github.com/example/project/pull/99",
		Remaining: "Finish docs",
	}})
	if !strings.Contains(noDeferred, "Deferred evidence: none\n") {
		t.Errorf("expected explicit 'Deferred evidence: none', got:\n%s", noDeferred)
	}
}

// A continued round's Reviewer prompt names the round and earlier PRs,
// states that earlier deferred evidence is required again, and notes that
// earlier rounds are not part of this diff.
func TestReviewerPromptContinuedRoundContext(t *testing.T) {
	repo, iss, pr, ordinary, _ := fixedFirstRoundFixtures()
	continued := ordinary
	continued.DeliveryHistory = []store.TaskDeliveryRound{
		{Round: 1, PRNumber: 101, PRURL: "https://github.com/example/project/pull/101", Deferred: []string{"real-tenant"}, Remaining: "- [ ] Real-tenant verification"},
		{Round: 2, PRNumber: 118, PRURL: "https://github.com/example/project/pull/118", Remaining: "- [ ] Final check"},
	}

	plain := reviewerPrompt("review-skill", iss, pr, nil, ordinary, "base-sha-42", "head-sha-42", legacyVerdictInstruction)
	prompt := reviewerPrompt("review-skill", iss, pr, nil, continued, "base-sha-42", "head-sha-42", legacyVerdictInstruction)

	for _, want := range []string{
		"This candidate is a continued round (round 3) of the linked Issue:",
		"earlier rounds merged as partial deliveries (round 1 as PR #101, round 2 as PR #118).",
		"The deferred evidence of those earlier rounds is required again in this round.",
		"The earlier rounds are not part of this diff: review only what this candidate changes.",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("continued reviewerPrompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "This PR is a partial delivery the human agreed to") {
		t.Errorf("ordinary continued round must not include current-round partial-delivery note")
	}
	if got := strings.Replace(prompt, continuedRoundReviewContext(&continued), "", 1); got != plain {
		t.Errorf("continued reviewerPrompt differs from first-round prompt by more than continuedRoundReviewContext")
	}

	// Queue-repo reviewer prompt also receives the continued-round context.
	queueRepo := repo
	queueRepo.GitMergeQueue = &config.GitMergeQueue{Remote: "origin", CheckCommand: "go test ./..."}
	queuePrompt := queueAwareReviewerPrompt(queueRepo, "review-skill", iss, pr, nil, continued, "head-sha-42", "base-sha-42")
	if !strings.Contains(queuePrompt, "continued round (round 3)") || !strings.Contains(queuePrompt, "PR #101") || !strings.Contains(queuePrompt, "PR #118") {
		t.Errorf("queueAwareReviewerPrompt missing continued-round note:\n%s", queuePrompt)
	}

	// If a continued round later records its own new partial-delivery agreement,
	// both notes appear cleanly without interfering with one another.
	continuedPartial := continued
	continuedPartial.PartialDelivery = &store.TaskPartialDelivery{TurnID: 15, Deferred: []string{"real-tenant"}}
	bothPrompt := reviewerPrompt("review-skill", iss, pr, nil, continuedPartial, "base-sha-42", "head-sha-42", legacyVerdictInstruction)
	if !strings.Contains(bothPrompt, continuedRoundReviewContext(&continuedPartial)) ||
		!strings.Contains(bothPrompt, partialDeliveryReviewContext(&continuedPartial)) {
		t.Errorf("continued partial-delivery reviewerPrompt must carry both notes:\n%s", bothPrompt)
	}
}

// Per-turn partialDeliveryContext reflects only the current round's recorded
// agreement: a continued task with history carries no "partial delivery is in
// effect" text until a new agreement is recorded in this round.
func TestContinuedRoundPerTurnPartialDeliveryContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	db, task, _, _ := newDetachedStore(t)

	err := db.Change(ctx, func(tx *store.Tx) error {
		cur, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		cur.State = store.Merged
		cur.PRNumber = 101
		cur.PRURL = "https://github.com/example/project/pull/101"
		cur.PartialDelivery = &store.TaskPartialDelivery{
			TurnID:    7,
			Deferred:  []string{"real-tenant"},
			Remaining: "- [ ] Real-tenant verification",
		}
		return tx.SaveTask(&cur)
	})
	if err != nil {
		t.Fatal(err)
	}

	continued, err := db.ContinuePartialDeliveryRound(ctx, task.ID)
	if err != nil {
		t.Fatalf("ContinuePartialDeliveryRound: %v", err)
	}
	if len(continued.DeliveryHistory) != 1 || continued.PartialDelivery != nil {
		t.Fatalf("continued task = %+v, want 1 history entry and nil PartialDelivery", continued)
	}
	if got := partialDeliveryContext(&continued); got != "" {
		t.Fatalf("continued round without current agreement must have empty partialDeliveryContext, got %q", got)
	}

	// Once the human agrees to a new partial delivery in the current round,
	// per-turn context reflects only that new agreement.
	recordDeliveryDecision(&continued, &leadDeliveryDecision{
		TurnID:   22,
		Partial:  true,
		Deferred: []string{"e2e"},
	})
	got := partialDeliveryContext(&continued)
	for _, want := range []string{
		"A partial delivery is in effect: the human agreed in Lead turn 22.",
		"The human agreed not to require this declared evidence this round: e2e.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("new agreement partialDeliveryContext missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "real-tenant") {
		t.Errorf("current round partialDeliveryContext leaked earlier round deferred evidence:\n%s", got)
	}
}

// Historical prompt used for byte stability checks.
const legacyVerdictInstruction = `Return one JSON object, with no Markdown fences:
{"decision":"CHANGES_REQUIRED","baseline":"<head SHA>","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"...","decisionBrief":"...","findings":[{"summary":"...","path":"internal/example.go","line":42}],"structuredFindings":[{"severity":"CRITICAL","blocking":true,"summary":"..."}],"verification":["go test ./internal/example — failed"]}`

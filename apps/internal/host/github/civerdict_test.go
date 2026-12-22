package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// civRules arms the reads CIVerdict performs: the identity-verified pr
// view of the exact candidate, the base branch's own `protected` boolean
// (the non-admin discriminator between not-protected and protected), the
// PR-scoped requiredness rollup (GraphQL isRequired) a BLOCKED state
// triggers, and the base branch required-check reads for requirements
// absent from the rollup — branch rules first (rulesets), classic branch
// protection only when the branch read said protected. ruleJSON arms the
// rules response; protectionJSON arms the protection response, where ""
// answers the 404 of an unprotected (or unreadable) branch and the branch
// read reports protected:false — for a protected-but-unreadable branch use
// civProtectedUnreadable.
func civRules(state, mergeState, mergeable, rollup string) []fakeRule {
	return civRulesFull(state, mergeState, mergeable, rollup, "[]", "", "")
}

func civRulesFull(state, mergeState, mergeable, rollup, ruleJSON, protectionJSON, gqlNodes string) []fakeRule {
	return append(civRestRules(state, mergeState, mergeable, rollup, ruleJSON, protectionJSON),
		civGraphQLRule(gqlNodes)...)
}

func civRestRules(state, mergeState, mergeable, rollup, ruleJSON, protectionJSON string) []fakeRule {
	protectionOut, protectionEx, protectionErr := "", "0", ""
	branchJSON := `{"protected":false}`
	if protectionJSON == "" {
		protectionErr = "gh: Not Found (HTTP 404)\\n"
		protectionEx = "1"
	} else {
		protectionOut = protectionJSON + "\\n"
		branchJSON = `{"protected":true}`
	}
	return []fakeRule{
		{"pr view 12 --repo acme/demo --json number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository*", "0",
			fmt.Sprintf(`{"number":12,"headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","state":"%s","mergeStateStatus":"%s","mergeable":"%s","isDraft":false,"statusCheckRollup":[%s],"baseRefOid":"bbb000","isCrossRepository":false}`, state, mergeState, mergeable, rollup) + "\\n", ""},
		{"api repos/acme/demo/branches/main", "0", branchJSON + "\\n", ""},
		{"api repos/acme/demo/rules/branches/main", "0", ruleJSON + "\\n", ""},
		{"api repos/acme/demo/branches/main/protection/required_status_checks", protectionEx, protectionOut, protectionErr},
	}
}

// civProtectedUnreadable arms a protected branch whose required-check read
// 404s: the real ambiguity an ordinary credential cannot enumerate out of.
func civProtectedUnreadable(state, mergeState, mergeable, rollup, ruleJSON, gqlNodes string) []fakeRule {
	rules := civRestRules(state, mergeState, mergeable, rollup, ruleJSON, "")
	rules[1][2] = `{"protected":true}` + "\\n"
	return append(rules, civGraphQLRule(gqlNodes)...)
}

// civWithReview sets the PR's review decision on the GraphQL requiredness
// read — the second non-admin discriminator for a BLOCKED state.
func civWithReview(rules []fakeRule, decision string) []fakeRule {
	for i, r := range rules {
		if strings.HasPrefix(r[0], "api graphql") {
			rules[i][2] = strings.Replace(rules[i][2],
				`"pullRequest":{"statusCheckRollup"`,
				`"pullRequest":{"reviewDecision":`+fmt.Sprintf("%q", decision)+`,"statusCheckRollup"`, 1)
		}
	}
	return rules
}

// civCheck is one REST pr view rollup entry (no requiredness field).
func civCheck(name, status, conclusion string) string {
	return fmt.Sprintf(`{"__typename":"CheckRun","name":%q,"status":%q,"conclusion":%q}`, name, status, conclusion)
}

// grCheck is one GraphQL rollup node with the platform's own isRequired
// judgment — the requiredness blockedVerdict classifies against.
func grCheck(name, status, conclusion string, required bool) string {
	return fmt.Sprintf(`{"__typename":"CheckRun","name":%q,"status":%q,"conclusion":%q,"isRequired":%t}`, name, status, conclusion, required)
}

// grStatus is one GraphQL StatusContext node.
func grStatus(name, state string, required bool) string {
	return fmt.Sprintf(`{"__typename":"StatusContext","context":%q,"state":%q,"isRequired":%t}`, name, state, required)
}

// civGraphQLRule arms the PR-scoped requiredness read (one page).
func civGraphQLRule(nodes string) []fakeRule {
	return civGraphQLPages(nodes)
}

// civGraphQLPages arms one or two rollup pages: page 1 answers first, the
// next page closes the pagination. The second page only answers a request
// that carries the query's own cursor variable — the declared $after, sent
// as "after=CUR" — so a caller sending a different variable name falls off
// the armed rules and fails with the dispatcher's unmatched-call error.
func civGraphQLPages(page1 string, more ...string) []fakeRule {
	pages := append([]string{page1}, more...)
	if len(pages) > 2 {
		panic("at most two rollup pages are armed")
	}
	first := "api graphql -f query=*"
	out := make([]fakeRule, 0, len(pages))
	for i, nodes := range pages {
		hasNext := i < len(pages)-1
		resp := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"statusCheckRollup":{"contexts":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":"CUR"}}}}}}}`, nodes, hasNext)
		if hasNext {
			out = append(out, fakeRule{"@1:" + first, "0", resp + "\\n", ""})
		} else if i == 0 {
			out = append(out, fakeRule{first, "0", resp + "\\n", ""})
		} else {
			// The declared query variable is $after: the follow-up request
			// must send it by that name, not by the cursor's internal name.
			// Unnumbered: it is the only rule a cursor-carrying call lands on
			// once the counted first-page rule steps aside.
			out = append(out, fakeRule{first + " -f after=CUR", "0", resp + "\\n", ""})
		}
	}
	return out
}

func civVerdict(t *testing.T, required []string, rules []fakeRule) error {
	t.Helper()
	fakeBin(t, rules...)
	p := testProject(t)
	p.RequiredCI = required
	h := &Host{project: p, login: "octocat"}
	return h.CIVerdict(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
}

func rulesetRequires(names ...string) string {
	ctxs := make([]string, len(names))
	for i, n := range names {
		ctxs[i] = fmt.Sprintf(`{"context":%q,"integration_id":null}`, n)
	}
	return fmt.Sprintf(`[{"type":"required_status_checks","parameters":{"required_status_checks":[%s]}}]`, strings.Join(ctxs, ","))
}

func protectionRequires(names ...string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	return fmt.Sprintf(`{"strict":false,"contexts":[%s]}`, strings.Join(quoted, ","))
}

func ciVerdictState(t *testing.T, err error) string {
	t.Helper()
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) {
		t.Fatalf("expected a typed CI verdict, got %v", err)
	}
	return ci.CIState()
}

// Platform-only required checks — required by the base branch's ruleset
// but absent from configured required_ci — are judged from the PR-scoped
// requiredness under BLOCKED: GitHub's own isRequired judgment per entry.

func TestCIVerdictPlatformOnlyPendingBlocksAsPending(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/extra", "IN_PROGRESS", "")+","+civCheck("ci/go", "COMPLETED", "SUCCESS"),
		"[]", "",
		grCheck("ci/extra", "IN_PROGRESS", "", true)+","+grCheck("ci/go", "COMPLETED", "SUCCESS", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/extra") {
		t.Fatalf("verdict must name the platform-required check: %v", err)
	}
}

func TestCIVerdictPlatformOnlyFailureEntersRepair(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/extra", "COMPLETED", "FAILURE"),
		"[]", "",
		grCheck("ci/extra", "COMPLETED", "FAILURE", true))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "failed" {
		t.Fatalf("expected failed, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/extra") {
		t.Fatalf("verdict must name the platform-required check: %v", err)
	}
}

func TestCIVerdictRequiredStatusContextPendingBlocks(t *testing.T) {
	// A commit status entry judged required by GitHub keeps the wait, the
	// same as a check run.
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("legacy", "", ""),
		"[]", "",
		grStatus("legacy", "PENDING", true))
	if state := ciVerdictState(t, civVerdict(t, nil, rules)); state != "pending" {
		t.Fatal("expected pending for a required status context")
	}
}

// An empty or all-green rollup under BLOCKED can still be a required check
// missing from the rollup: GitHub lists only checks that have reported, so
// absent requirements come from the branch rules and classic protection.

func TestCIVerdictEmptyRollupRequiredCheckWaits(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", rulesetRequires("ci/apps"), "", "")
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending (missing required check), got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/apps") {
		t.Fatalf("verdict must name the missing required check: %v", err)
	}
}

func TestCIVerdictAllGreenRollupMissingRequiredCheckWaits(t *testing.T) {
	rollup := civCheck("ci/go", "COMPLETED", "SUCCESS") + "," + civCheck("docs", "COMPLETED", "SUCCESS")
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, rulesetRequires("ci/apps"), "",
		grCheck("ci/go", "COMPLETED", "SUCCESS", false)+","+grCheck("docs", "COMPLETED", "SUCCESS", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending (missing required check), got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/apps") {
		t.Fatalf("verdict must name the missing required check: %v", err)
	}
}

// BLOCKED can be caused by a required review while an unrelated optional
// check fails or runs: such an entry must not become a CI verdict, and the
// gate passes so the candidate reaches the approval hold — the human
// approval is exactly what a review-only protection asks for. The
// remaining merge block stays in the existing merge write flow.

func TestCIVerdictOptionalFailureUnderBlockedIsNotCI(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("docs", "COMPLETED", "FAILURE"),
		"[]", "",
		grCheck("docs", "COMPLETED", "FAILURE", false))
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("optional failure under BLOCKED must not masquerade as CI or park the gate: %v", err)
	}
}

func TestCIVerdictOptionalPendingUnderBlockedIsNotCI(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("docs", "IN_PROGRESS", ""),
		"[]", "",
		grCheck("docs", "IN_PROGRESS", "", false))
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("optional running check under BLOCKED must not masquerade as CI or park the gate: %v", err)
	}
}

// A review-only, no-CI project blocked only by the required review passes
// the gate and enters the approval hold instead of parking: the approval
// the candidate was on its way to is the block's resolution.

func TestCIVerdictReviewOnlyProjectReachesApproval(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("review-only block must pass the gate into approval: %v", err)
	}
}

// Mixed required and optional checks: only the required entry explains a
// BLOCKED state; the optional failure or run is ignored.

func TestCIVerdictMixedRequiredFailureAndOptionalFailure(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/apps", "COMPLETED", "FAILURE")+","+civCheck("docs", "COMPLETED", "FAILURE"),
		"[]", "",
		grCheck("ci/apps", "COMPLETED", "FAILURE", true)+","+grCheck("docs", "COMPLETED", "FAILURE", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "failed" {
		t.Fatalf("expected failed, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/apps") || strings.Contains(err.Error(), "docs") {
		t.Fatalf("verdict must name only the required check: %v", err)
	}
}

func TestCIVerdictMixedRequiredPendingAndOptionalFailure(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/apps", "IN_PROGRESS", "")+","+civCheck("docs", "COMPLETED", "FAILURE"),
		"[]", "",
		grCheck("ci/apps", "IN_PROGRESS", "", true)+","+grCheck("docs", "COMPLETED", "FAILURE", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/apps") || strings.Contains(err.Error(), "docs") {
		t.Fatalf("verdict must name only the required check: %v", err)
	}
}

// Classic branch protection is read alongside rulesets because the two
// coexist and either may require checks the other does not; its read
// needs admin and answers 404 when absent or unreadable.

func TestCIVerdictClassicProtectionFallback(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", protectionRequires("ci/legacy"), "")
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending (missing required check), got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/legacy") {
		t.Fatalf("verdict must name the missing required check: %v", err)
	}
}

func TestCIVerdictClassicAndRulesetCoexist(t *testing.T) {
	// A ruleset and classic protection each require one check; both are
	// absent from the rollup and the wait names both.
	rollup := civCheck("docs", "COMPLETED", "SUCCESS")
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, rulesetRequires("ci/rules"), protectionRequires("ci/legacy"),
		grCheck("docs", "COMPLETED", "SUCCESS", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending, got %v", err)
	}
	var ci *ciStateError
	if !errors.As(err, &ci) || !slices.Contains(ci.jobs, "ci/rules") || !slices.Contains(ci.jobs, "ci/legacy") {
		t.Fatalf("verdict must name both requirements: %v", err)
	}
}

// A requirement pinned to a GitHub App is resolved by the PR-scoped
// requiredness: isRequired is the platform's own judgment of exactly this
// entry, so the entry's own verdict rules — pass/fail/pending — even under
// a concurrent review blocker, with no conservative permanent wait.

func TestCIVerdictPinnedRequirementJudgedByItsVerdict(t *testing.T) {
	cases := []struct {
		status, conclusion string
		required           bool
		want               string // "" means pass (no verdict)
	}{
		{"COMPLETED", "SUCCESS", true, ""},
		{"COMPLETED", "FAILURE", true, "failed"},
		{"IN_PROGRESS", "", true, "pending"},
	}
	for _, tc := range cases {
		rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
			civCheck("ci/app", tc.status, tc.conclusion),
			"[]", "",
			grCheck("ci/app", tc.status, tc.conclusion, tc.required))
		err := civVerdict(t, nil, rules)
		if tc.want == "" {
			if err != nil {
				t.Fatalf("pinned %s %s must open the gate, got %v", tc.status, tc.conclusion, err)
			}
			continue
		}
		if state := ciVerdictState(t, err); state != tc.want {
			t.Fatalf("pinned %s %s: expected %s, got %v", tc.status, tc.conclusion, tc.want, err)
		}
		if !strings.Contains(err.Error(), "ci/app") {
			t.Fatalf("verdict must name the pinned check: %v", err)
		}
	}
}

// A pinned classic protection requirement that has reported is equally
// judged by the PR-scoped requiredness: success passes, failure repairs.

func TestCIVerdictClassicPinnedRequirementJudgedByItsVerdict(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/legacy", "COMPLETED", "SUCCESS"),
		"[]", protectionPinned("ci/legacy", 7),
		grCheck("ci/legacy", "COMPLETED", "SUCCESS", true))
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("a passing pinned classic requirement must open the gate: %v", err)
	}
	rules[0][2] = strings.Replace(rules[0][2], `"conclusion":"SUCCESS"`, `"conclusion":"FAILURE"`, 1)
	rules[4][2] = strings.Replace(rules[4][2], `"conclusion":"SUCCESS"`, `"conclusion":"FAILURE"`, 1)
	if state := ciVerdictState(t, civVerdict(t, nil, rules)); state != "failed" {
		t.Fatalf("a failing pinned classic requirement must enter repair, got %v", state)
	}
}

func protectionPinned(name string, appID int) string {
	return fmt.Sprintf(`{"strict":false,"contexts":[%q],"checks":[{"context":%q,"app_id":%d}]}`, name, name, appID)
}

// GitHub counts a required check concluded SKIPPED or NEUTRAL as
// satisfied: such a conclusion cannot explain the BLOCKED and must not be
// judged a CI failure that would drag a green-enough PR into repair.

func TestCIVerdictSkippedRequiredCheckSatisfies(t *testing.T) {
	for _, conclusion := range []string{"SKIPPED", "NEUTRAL"} {
		rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
			civCheck("ci/skip", "COMPLETED", conclusion),
			"[]", "",
			grCheck("ci/skip", "COMPLETED", conclusion, true))
		if err := civVerdict(t, nil, rules); err != nil {
			t.Fatalf("required %s must satisfy, got %v", conclusion, err)
		}
	}
	// An actual failure of the same entry still repairs.
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/skip", "COMPLETED", "FAILURE"),
		"[]", "",
		grCheck("ci/skip", "COMPLETED", "FAILURE", true))
	if state := ciVerdictState(t, civVerdict(t, nil, rules)); state != "failed" {
		t.Fatalf("expected failed, got %v", state)
	}
}

// A review decision on the PR — a review required and not yet given, or
// changes requested — is the block the approval hold itself resolves: the
// gate passes so the human sees the candidate even when no check entry or
// readable requirement explains the BLOCKED.

func TestCIVerdictPendingReviewExplainsBlocked(t *testing.T) {
	for _, decision := range []string{"REVIEW_REQUIRED", "CHANGES_REQUESTED"} {
		rules := civWithReview(civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", ""), decision)
		if err := civVerdict(t, nil, rules); err != nil {
			t.Fatalf("review decision %s must pass the gate into approval: %v", decision, err)
		}
	}
	// An approved or absent review decision explains nothing.
	for _, decision := range []string{"", "APPROVED"} {
		rules := civWithReview(civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", ""), decision)
		if err := civVerdict(t, nil, rules); err != nil {
			t.Fatalf("review decision %q must not satisfy the block by itself: %v", decision, err)
		}
	}
}

// The documented ambiguity: a classic requirement no check has reported on
// a branch whose protection read answers 404 cannot be enumerated by an
// ordinary credential. The branch's own `protected` boolean separates that
// case from an unprotected branch: on an unprotected branch nothing
// CI-shaped can hide and an unexplained BLOCKED passes to the approval
// hold; on a protected branch the gate keeps the checks wait — the wait
// timeout then pauses with a desensitized reason — rather than risk an
// approval over a CI that never ran.

func TestCIVerdictUnprotectedUnexplainedBlockedPasses(t *testing.T) {
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("an unexplained BLOCKED on an unprotected branch must pass to the approval hold: %v", err)
	}
}

func TestCIVerdictProtectedUnreadableKeepsWaiting(t *testing.T) {
	rules := civProtectedUnreadable("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "")
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending on a protected branch with an unreadable required set, got %v", err)
	}
}

// A required review does not rule out an unreported classic requirement:
// the two coexist under the same protection, so on a protected branch
// whose required set is unreadable a pending review decision must not
// open the gate — the conservative wait stands whether the review explains
// part of the block or not.
func TestCIVerdictReviewPlusUnreadableClassicKeepsWaiting(t *testing.T) {
	for _, decision := range []string{"REVIEW_REQUIRED", "CHANGES_REQUESTED", "", "APPROVED"} {
		rules := civWithReview(civProtectedUnreadable("OPEN", "BLOCKED", "MERGEABLE", "", "[]", ""), decision)
		if err := civVerdict(t, nil, rules); err == nil {
			t.Fatalf("review decision %q must not open a gate whose required set is unreadable", decision)
		} else if state := ciVerdictState(t, err); state != "pending" {
			t.Fatalf("expected pending for decision %q, got %v", decision, err)
		}
	}
}

// On a branch whose readable evidence rules a hidden required check out,
// a pending review decision opens the gate: the readable classic set (or
// an unprotected branch) carries no unreported requirement, so the review
// is the block the approval hold resolves.
func TestCIVerdictReviewPlusReadableEvidenceOpensGate(t *testing.T) {
	// Readable classic protection whose required check already passed as a
	// required entry: the review explains the remaining block.
	rules := civWithReview(civRulesFull("OPEN", "BLOCKED", "MERGEABLE",
		civCheck("ci/legacy", "COMPLETED", "SUCCESS"),
		"[]", protectionRequires("ci/legacy"),
		grCheck("ci/legacy", "COMPLETED", "SUCCESS", true)), "REVIEW_REQUIRED")
	if err := civVerdict(t, nil, rules); err != nil {
		t.Fatalf("review over satisfied readable requirements must pass into approval: %v", err)
	}
}

// An optional entry with the same name as a required check — another App
// posting the same context name — must not mask the missing requirement:
// presence in the rollup only counts entries GitHub itself judges
// required, otherwise a genuinely unreported requirement hides behind the
// same-named optional entry and the gate wrongly passes.
func TestCIVerdictOptionalSameNameDoesNotMaskMissingRequired(t *testing.T) {
	rollup := civCheck("ci/legacy", "COMPLETED", "SUCCESS")
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, "[]", protectionRequires("ci/legacy"),
		grCheck("ci/legacy", "COMPLETED", "SUCCESS", false))
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "pending" {
		t.Fatalf("expected pending (optional same-name entry must not mask the requirement), got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/legacy") {
		t.Fatalf("verdict must name the unreported required check: %v", err)
	}
	// The same for a ruleset requirement behind a same-named optional entry.
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, rulesetRequires("ci/legacy"), "",
		grCheck("ci/legacy", "COMPLETED", "SUCCESS", false))
	if state := ciVerdictState(t, civVerdict(t, nil, rules)); state != "pending" {
		t.Fatal("expected pending behind a same-named optional ruleset entry")
	}
}

// The requiredness read follows pagination: page 2 closes the rollup.

func TestCIVerdictRollupPaginationFollowed(t *testing.T) {
	rules := append(civRestRules("OPEN", "BLOCKED", "MERGEABLE", "", "[]", ""),
		civGraphQLPages(grCheck("ci/p1", "COMPLETED", "SUCCESS", false), grCheck("ci/p2", "COMPLETED", "FAILURE", true))...)
	err := civVerdict(t, nil, rules)
	if state := ciVerdictState(t, err); state != "failed" {
		t.Fatalf("expected failed from the second page, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/p2") {
		t.Fatalf("verdict must name the second-page check: %v", err)
	}
	// The follow-up request carries the query's declared cursor variable
	// $after — sent as after=CUR — not an invented variable name, and the
	// second page was reached by exactly one further read.
	after, wrong := false, false
	for _, l := range logLines(t) {
		if strings.HasSuffix(l, "-F number=12 -f after=CUR") {
			after = true
		}
		if strings.Contains(l, "cursor=CUR") || strings.Contains(l, "-F after=CUR") {
			wrong = true
		}
	}
	if !after || wrong {
		t.Fatalf("the second request must send the declared after variable, once: %v", logLines(t))
	}
	reads, second := 0, 0
	for _, l := range logLines(t) {
		if !strings.HasPrefix(l, "api graphql -f query=") {
			continue
		}
		reads++
		if strings.Contains(l, "after=") {
			second++
		}
	}
	if reads != 2 || second != 1 {
		t.Fatalf("the rollup read must fetch the first page once and the cursor page once: %v", logLines(t))
	}
}

func TestCIVerdictRequiredChecksReadFailurePropagates(t *testing.T) {
	// A transient failure of the PR-scoped requiredness read propagates —
	// the gate never judges a BLOCKED state it could not evidence.
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	rules[4] = fakeRule{"api graphql -f query=*", "1", "", "gh: HTTP 429: API rate limit exceeded\\n"}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the failed requiredness read to propagate")
	}
	// An unparsable requiredness response is a bounded read failure, not
	// a pass.
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	rules[4] = fakeRule{"api graphql -f query=*", "0", `{"data":`, ""}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the unparsable requiredness response to fail")
	}
	// A branch `protected` read that fails transiently propagates — the
	// not-protected discrimination is evidence, not a guess.
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	rules[1] = fakeRule{"api repos/acme/demo/branches/main", "1", "", "gh: network error\\n"}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the failed branch read to propagate")
	}
	// An unparsable branch response is a bounded read failure.
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	rules[1] = fakeRule{"api repos/acme/demo/branches/main", "0", "not json\\n", ""}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the unparsable branch response to fail")
	}
	// A rules response that fails transiently propagates when the
	// reported checks explain nothing and absent requirements must be
	// enumerated.
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
	rules[2] = fakeRule{"api repos/acme/demo/rules/branches/main", "1", "", "gh: network error\\n"}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the failed rules read to propagate")
	}
	rules = civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "not json", "", "")
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the unparsable rules response to fail")
	}
	// A protection read that fails for a reason other than 404 propagates
	// — only the 404 fallback degrades — on a protected branch.
	rules = civProtectedUnreadable("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "")
	rules[3] = fakeRule{"api repos/acme/demo/branches/main/protection/required_status_checks", "1", "", "gh: HTTP 500: Server Error\\n"}
	if err := civVerdict(t, nil, rules); err == nil {
		t.Fatal("expected the failed protection read to propagate")
	}
}

func TestCIVerdictPlatformOnlyPassOpensApproval(t *testing.T) {
	// No configured required_ci, no branch protection blocking: a CLEAN
	// merge state with passing checks is a pass even when the rollup also
	// carries unrelated entries.
	rollup := civCheck("ci/go", "COMPLETED", "SUCCESS") + "," + civCheck("docs", "COMPLETED", "SUCCESS")
	if err := civVerdict(t, nil, civRules("OPEN", "CLEAN", "MERGEABLE", rollup)); err != nil {
		t.Fatalf("expected pass, got %v", err)
	}
	// The same with no configured CI at all and an empty rollup.
	if err := civVerdict(t, nil, civRules("OPEN", "CLEAN", "MERGEABLE", "")); err != nil {
		t.Fatalf("expected no-config pass, got %v", err)
	}
}

// A BLOCKED state no rollup entry explains is a human or repository rule —
// never a CI verdict that a checks wait could clear. The gate passes so the
// candidate enters the approval hold; the remaining block is left to the
// existing merge write flow.

func TestCIVerdictUnrelatedBlockerIsNotCI(t *testing.T) {
	rollup := civCheck("ci/go", "COMPLETED", "SUCCESS")
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, "[]", "",
		grCheck("ci/go", "COMPLETED", "SUCCESS", false))
	if err := civVerdict(t, []string{"ci/go"}, rules); err != nil {
		t.Fatalf("unrelated blocker must not masquerade as CI or park the gate: %v", err)
	}
}

func TestCIVerdictRequiredCIStillJudgedFirst(t *testing.T) {
	// A configured required check that failed is still the failed verdict,
	// even with BLOCKED.
	rollup := civCheck("ci/go", "COMPLETED", "FAILURE")
	if state := ciVerdictState(t, civVerdict(t, []string{"ci/go"}, civRules("OPEN", "BLOCKED", "MERGEABLE", rollup))); state != "failed" {
		t.Fatal("configured required failure must be failed")
	}
	// A platform-only failure next to a passing configured check names the
	// platform check, not the configured one.
	rollup = civCheck("ci/go", "COMPLETED", "SUCCESS") + "," + civCheck("ci/lint", "COMPLETED", "FAILURE")
	rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", rollup, "[]", "",
		grCheck("ci/go", "COMPLETED", "SUCCESS", false)+","+grCheck("ci/lint", "COMPLETED", "FAILURE", true))
	err := civVerdict(t, []string{"ci/go"}, rules)
	if state := ciVerdictState(t, err); state != "failed" {
		t.Fatalf("expected failed, got %v", err)
	}
	if !strings.Contains(err.Error(), "ci/lint") {
		t.Fatalf("verdict must name the platform-required check: %v", err)
	}
}

func TestCIVerdictNonRequiredFailureDoesNotBlock(t *testing.T) {
	// UNSTABLE: a failing check GitHub does not require leaves the merge
	// writable, so the gate passes instead of reporting CI failure.
	rollup := civCheck("docs", "COMPLETED", "FAILURE")
	if err := civVerdict(t, nil, civRules("OPEN", "UNSTABLE", "MERGEABLE", rollup)); err != nil {
		t.Fatalf("non-required failure must not block the gate: %v", err)
	}
}

func TestCIVerdictConflictsFailTheGate(t *testing.T) {
	err := civVerdict(t, []string{"ci/go"}, civRules("OPEN", "DIRTY", "CONFLICTING", civCheck("ci/go", "COMPLETED", "SUCCESS")))
	if state := ciVerdictState(t, err); state != "failed" {
		t.Fatalf("expected failed, got %v", err)
	}
}

// A branch rules read that cannot be read is evidence missing, never an
// empty requirement set: the gate surfaces the read failure instead of
// passing — even when a concurrent review decision explains the block.
func TestCIVerdictUnreadableRulesDoesNotPass(t *testing.T) {
	for _, review := range []string{"", "REVIEW_REQUIRED"} {
		for _, stderr := range []string{"gh: Not Found (HTTP 404)\\n", "gh: Forbidden (HTTP 403)\\n"} {
			rules := civRulesFull("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "", "")
			rules[2] = fakeRule{"api repos/acme/demo/rules/branches/main", "1", "", stderr}
			if review != "" {
				rules = civWithReview(rules, review)
			}
			if err := civVerdict(t, nil, rules); err == nil {
				t.Fatalf("unreadable rules (%s, review=%q) must not pass the gate", stderr, review)
			}
		}
	}
}

// A protected branch whose required set is unreadable keeps the checks
// wait, and that wait's user-facing reason is the desensitized, actionable
// classic-protection fact — never the generic merge-readiness line that
// would bury the real cause of a pause.
func TestCIVerdictUnreadableProtectionWaitTextIsActionable(t *testing.T) {
	rules := civProtectedUnreadable("OPEN", "BLOCKED", "MERGEABLE", "", "[]", "")
	err := civVerdict(t, nil, rules)
	var ciWait interface{ CIWaitText() string }
	if !errors.As(err, &ciWait) {
		t.Fatalf("expected a typed pending verdict, got %v", err)
	}
	txt := ciWait.CIWaitText()
	if !strings.Contains(txt, "admin") || !strings.Contains(txt, "凭据") {
		t.Fatalf("the wait text must state the unreadable classic protection and its remedy: %q", txt)
	}
	if strings.Contains(txt, "合并状态尚未就绪") {
		t.Fatalf("the generic merge-readiness line must not bury the actual cause: %q", txt)
	}
}

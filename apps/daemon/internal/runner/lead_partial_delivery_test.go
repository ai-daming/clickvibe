package runner

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// The delivery properties are optional and additive: each one belongs to one
// verdict status, and a bad value is a typed rejection with fixed wording.
func TestParseLeadResultDeliveryProperties(t *testing.T) {
	for _, tc := range []struct {
		name, raw, wantReason, wantShape string
		forbidden                        []string
	}{
		{"decision outside answer", `{"status":"done","summary":"s","pr_body":"b","delivery_decision":"partial"}`,
			"delivery_decision requires an answer verdict", leadShapeAnswer, nil},
		{"decision on needs_input", `{"status":"needs_input","question":"q","delivery_decision":"partial"}`,
			"delivery_decision requires an answer verdict", leadShapeAnswer, nil},
		{"decision on no_changes", `{"status":"no_changes","summary":"s","delivery_decision":"complete"}`,
			"delivery_decision requires an answer verdict", leadShapeAnswer, nil},
		{"unknown decision", `{"status":"answer","summary":"s","delivery_decision":"` + rejectedStatusSentinel + `"}`,
			"delivery_decision must be partial or complete", leadShapeAnswerPartial, []string{rejectedStatusSentinel}},
		{"deferred with a withdrawn decision", `{"status":"answer","summary":"s","delivery_decision":"complete","deferred_evidence":["真实机构验收"]}`,
			"deferred_evidence requires delivery_decision partial", leadShapeAnswerPartial, nil},
		{"deferred on an ordinary answer", `{"status":"answer","summary":"s","deferred_evidence":["真实机构验收"]}`,
			"deferred_evidence requires delivery_decision partial", leadShapeAnswerPartial, nil},
		{"deferred blank name", `{"status":"answer","summary":"s","delivery_decision":"partial","deferred_evidence":["真实机构验收"," "]}`,
			"deferred_evidence rejects a blank or oversized name", leadShapeAnswerPartial, nil},
		{"deferred duplicate name", `{"status":"answer","summary":"s","delivery_decision":"partial","deferred_evidence":["真实机构验收"," 真实机构验收 "]}`,
			"deferred_evidence rejects a duplicate name", leadShapeAnswerPartial, nil},
		{"deferred oversized name", `{"status":"answer","summary":"s","delivery_decision":"partial","deferred_evidence":["` + strings.Repeat("名", maxDeferredEvidenceRunes+1) + `"]}`,
			"deferred_evidence rejects a blank or oversized name", leadShapeAnswerPartial, nil},
		{"deferred too many names", `{"status":"answer","summary":"s","delivery_decision":"partial","deferred_evidence":["` +
			strings.Join(repeatNames(maxDeferredEvidence+1), `","`) + `"]}`,
			"deferred_evidence lists at most 12 names", leadShapeAnswerPartial, nil},
		{"declaration outside done", `{"status":"answer","summary":"s","partial_delivery":{"remaining":"真实机构验收"}}`,
			"partial_delivery requires a done verdict", leadShapeDonePartial, nil},
		{"declaration on review", `{"status":"review","summary":"s","partial_delivery":{"remaining":"真实机构验收"}}`,
			"partial_delivery requires a done verdict", leadShapeDonePartial, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parseLeadResult(tc.raw)
			var rejected *leadVerdictRejectionError
			if !errors.As(err, &rejected) {
				t.Fatalf("parseLeadResult(%q) = %+v, %v; want a typed verdict rejection", tc.raw, res, err)
			}
			if rejected.Error() != leadVerdictRejectedPrefix+tc.wantReason {
				t.Fatalf("rejection = %q, want fixed reason %q", rejected.Error(), leadVerdictRejectedPrefix+tc.wantReason)
			}
			if !strings.Contains(rejected.nudge(), tc.wantShape) {
				t.Fatalf("nudge lost the applicable shape %q: %s", tc.wantShape, rejected.nudge())
			}
			for _, forbidden := range tc.forbidden {
				if strings.Contains(rejected.Error()+rejected.nudge(), forbidden) {
					t.Fatalf("rejection echoes model text %q", forbidden)
				}
			}
		})
	}
	for _, tc := range []struct {
		name, raw                  string
		wantDecision               string
		wantDeferred               []string
		wantPartial, wantRemaining bool
	}{
		{"ordinary answer", `{"status":"answer","summary":"s"}`, "", nil, false, false},
		{"partial without deferred evidence", `{"status":"answer","summary":"s","delivery_decision":"partial"}`, deliveryPartial, nil, false, false},
		{"partial with deferred evidence", `{"status":"answer","summary":"s","delivery_decision":"partial","deferred_evidence":[" 真实机构验收 ","build"],"continue_work":true}`,
			deliveryPartial, []string{"真实机构验收", "build"}, false, false},
		{"recording answer takes the question back", `{"status":"answer","summary":"s","delivery_decision":"partial","take_over":true}`, deliveryPartial, nil, false, false},
		{"complete", `{"status":"answer","summary":"s","delivery_decision":"complete"}`, deliveryComplete, nil, false, false},
		{"partial with github authorization", `{"status":"answer","summary":"s","delivery_decision":"partial","github_authorization":["issue_body"]}`,
			deliveryPartial, nil, false, false},
		{"done declaring the remainder", `{"status":"done","summary":"s","pr_body":"b","partial_delivery":{"remaining":"- [ ] 真实机构验收"}}`,
			"", nil, true, true},
		{"done with an empty remainder", `{"status":"done","summary":"s","pr_body":"b","partial_delivery":{}}`,
			"", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parseLeadResult(tc.raw)
			if err != nil {
				t.Fatalf("parseLeadResult(%q) = %v", tc.raw, err)
			}
			if res.DeliveryDecision != tc.wantDecision {
				t.Fatalf("delivery_decision = %q, want %q", res.DeliveryDecision, tc.wantDecision)
			}
			if strings.Join(res.DeferredEvidence, "|") != strings.Join(tc.wantDeferred, "|") {
				t.Fatalf("deferred_evidence = %q, want %q", res.DeferredEvidence, tc.wantDeferred)
			}
			if (res.PartialDelivery != nil) != tc.wantPartial {
				t.Fatalf("partial_delivery = %+v, want present %t", res.PartialDelivery, tc.wantPartial)
			}
			if tc.wantPartial && (res.PartialDelivery.Remaining != "") != tc.wantRemaining {
				t.Fatalf("partial_delivery.remaining = %q, want non-empty %t", res.PartialDelivery.Remaining, tc.wantRemaining)
			}
		})
	}
}

func repeatNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = "证据" + strings.Repeat("x", i+1)
	}
	return names
}

// A partial delivery must not let GitHub close the source Issue by itself:
// every closing keyword the host honors counts, for this Issue only.
func TestClosesSourceIssue(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Closes #12", true},
		{"This PR closes #12.", true},
		{"close #12", true},
		{"closed #12", true},
		{"Fixes #12", true},
		{"fixed #12", true},
		{"fix #12", true},
		{"Resolves #12", true},
		{"RESOLVED: #12", true},
		{"多租户改造\n\nResolves #12\n\n- [ ] 其余", true},
		{"Refs #12", false},
		{"See #12 for the plan", false},
		{"closing #12", false},
		{"follow-up: #12", false},
		{"Closes #13", false},
		{"Closes #1212", false},
		{"Closes #1", false},
		{"Closes #12\nFixes #13", true},
		{"fixes issue 12", false},
	} {
		if got := closesSourceIssue(tc.text, 12); got != tc.want {
			t.Errorf("closesSourceIssue(%q, 12) = %t, want %t", tc.text, got, tc.want)
		}
	}
}

// The daemon owns the PR description. A partial delivery replaces the closing
// line with a plain reference and states the work this round does not
// deliver; an ordinary delivery keeps its exact first line.
func TestBuildPRBodyPartialDelivery(t *testing.T) {
	ordinary := store.Task{IssueNumber: 12, PRBody: "## 改动\n\n说明。"}
	if got, want := buildPRBody(&ordinary), "Closes #12\n\n## 改动\n\n说明。"; got != want {
		t.Fatalf("ordinary body = %q, want %q", got, want)
	}

	partial := store.Task{IssueNumber: 12, PRBody: "## 改动\n\n说明。", PartialDelivery: &store.TaskPartialDelivery{
		TurnID: 4, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收\n- [ ] 礼玥回归",
	}}
	// The deferred names are gate bookkeeping and stay out of the description.
	body, want := buildPRBody(&partial), "Refs #12\n\n"+
		"> **部分交付 / Partial delivery** — 本 PR 合并后不关闭 #12，来源 Issue 保持打开。\n"+
		">\n"+
		"> **剩余验收事项 / Remaining acceptance work**（人已确认本轮不交付）:\n"+
		">\n"+
		"> - [ ] 真实机构验收\n"+
		"> - [ ] 礼玥回归\n"+
		"\n"+
		"## 改动\n\n说明。"
	if body != want {
		t.Fatalf("partial body = %q, want %q", body, want)
	}
	if closesSourceIssue(body, 12) {
		t.Fatalf("partial body closes the source Issue itself:\n%s", body)
	}

	// The decision can be recorded before the first done verdict: the
	// description then carries the statement alone.
	partial.PartialDelivery.Remaining = ""
	if got, want := buildPRBody(&partial), "Refs #12\n\n"+
		"> **部分交付 / Partial delivery** — 本 PR 合并后不关闭 #12，来源 Issue 保持打开。\n\n## 改动\n\n说明。"; got != want {
		t.Fatalf("body without a remainder = %q, want %q", got, want)
	}
	if task := (store.Task{IssueNumber: 12, PRBody: "说明。"}); buildPRBody(&task) != "Closes #12\n\n说明。" {
		t.Fatalf("ordinary body without a record changed: %q", buildPRBody(&task))
	}
}

// A done verdict must match the decision recorded on the task: the human's
// agreement makes the declaration mandatory, and without it the declaration
// is refused.
func TestCheckLeadPartialDelivery(t *testing.T) {
	done := func(body string, partial *leadPartialDelivery) leadResult {
		return leadResult{Status: "done", Summary: "summary", PRBody: body, PartialDelivery: partial}
	}
	remaining := func(text string) *leadPartialDelivery { return &leadPartialDelivery{Remaining: text} }
	agreed := &store.TaskPartialDelivery{TurnID: 7}

	for _, tc := range []struct {
		name        string
		recorded    *store.TaskPartialDelivery
		verdict     leadResult
		wantReason  string
		wantShape   string
		wantRemains string // remaining stored on the task after the check
	}{
		{"ordinary task, ordinary verdict", nil, done("body", nil), "", "", ""},
		{"ordinary task, declared remainder", nil, done("body", remaining("- [ ] 真实机构验收")),
			"no partial delivery is agreed for this task", "", ""},
		{"agreed, verdict without declaration", agreed, done("body", nil),
			"the human agreed in turn 7 to a partial delivery; declare the acceptance work that remains", leadShapeDonePartial, ""},
		{"agreed, empty remainder", agreed, done("body", remaining(" \n")),
			"partial_delivery.remaining is required", leadShapeDonePartial, ""},
		{"agreed, remainder declared", agreed, done("body", remaining(" - [ ] 真实机构验收\n")),
			"", "", "- [ ] 真实机构验收"},
		{"closing keyword in the remainder", agreed, done("body", remaining("Fixes #12 later")),
			"pr_body or remaining closes the source Issue with a closing keyword", leadShapeDonePartial, ""},
		{"closing keyword in pr_body", agreed, done("Closes #12\n\nbody", remaining("- [ ] 其余")),
			"pr_body or remaining closes the source Issue with a closing keyword", leadShapeDonePartial, ""},
		{"closing keyword for another Issue", agreed, done("Closes #13\n\nbody", remaining("- [ ] 其余")),
			"", "", "- [ ] 其余"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, persist := range []bool{false, true} {
				task := store.Task{IssueNumber: 12, PartialDelivery: tc.recorded}
				err := checkLeadPartialDelivery(&task, tc.verdict, persist)
				if tc.wantReason == "" {
					if err != nil {
						t.Fatalf("persist=%t: check = %v, want accepted", persist, err)
					}
				} else {
					var rejected *leadDeliveryRejectionError
					if !errors.As(err, &rejected) || !errors.Is(err, errInvalidLeadDelivery) {
						t.Fatalf("persist=%t: check = %v, want a delivery rejection", persist, err)
					}
					if !strings.Contains(rejected.Error(), tc.wantReason) {
						t.Fatalf("rejection = %q, want reason %q", rejected.Error(), tc.wantReason)
					}
					if (rejected.shape != "") != (tc.wantShape != "") || (tc.wantShape != "" && rejected.shape != tc.wantShape) {
						t.Fatalf("rejection shape = %q, want %q", rejected.shape, tc.wantShape)
					}
					wantNudge := "The delivery declaration was rejected: "
					if !strings.Contains(rejected.nudge(), wantNudge) || !strings.Contains(rejected.nudge(), tc.wantReason) {
						t.Fatalf("nudge lost its fixed cause: %s", rejected.nudge())
					}
				}
				// Validation never writes; only the persisting check does.
				want := tc.recorded
				if persist && tc.wantRemains != "" {
					want = &store.TaskPartialDelivery{TurnID: 7, Remaining: tc.wantRemains}
				}
				if fmt.Sprint(task.PartialDelivery) != fmt.Sprint(want) {
					t.Fatalf("persist=%t: task record = %+v, want %+v", persist, task.PartialDelivery, want)
				}
			}
		})
	}
	// Without a pr_body the published description is the summary: it is
	// checked for a closing keyword as well.
	task := store.Task{IssueNumber: 12, PartialDelivery: agreed}
	verdict := leadResult{Status: "done", Summary: "Resolves #12", PartialDelivery: remaining("- [ ] 其余")}
	if err := checkLeadPartialDelivery(&task, verdict, false); !errors.Is(err, errInvalidLeadDelivery) {
		t.Fatalf("summary fallback body = %v, want a delivery rejection", err)
	}
}

// The review gate demands the evidence the Issue declares, minus the names
// the human agreed to defer this round. A name nothing declares suspends
// nothing, and an ordinary task keeps every requirement.
func TestTaskRequirementsDefersAgreedEvidence(t *testing.T) {
	body := "## Verification\n- CI: build\n- CI: e2e\n- Manual: 真实机构验收 | ./verify-real-tenant.sh\n- Manual: 礼玥回归 | ./ly.sh\n"
	declared := review.Requirements(body)
	if len(declared) != 4 {
		t.Fatalf("fixture declares %d requirements, want 4", len(declared))
	}
	names := func(requirements []review.Requirement) string {
		list := make([]string, len(requirements))
		for i, requirement := range requirements {
			list[i] = requirement.Kind + ":" + requirement.Name
		}
		return strings.Join(list, ", ")
	}
	for _, tc := range []struct {
		name     string
		recorded *store.TaskPartialDelivery
		want     string
	}{
		{"ordinary task", nil, "ci:build, ci:e2e, manual:真实机构验收, manual:礼玥回归"},
		{"agreed, nothing deferred", &store.TaskPartialDelivery{TurnID: 3}, "ci:build, ci:e2e, manual:真实机构验收, manual:礼玥回归"},
		{"one manual name deferred", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构验收"}},
			"ci:build, ci:e2e, manual:礼玥回归"},
		{"a CI job and a manual name deferred", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"e2e", "礼玥回归"}},
			"ci:build, manual:真实机构验收"},
		{"every name deferred", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"build", "e2e", "真实机构验收", "礼玥回归"}}, ""},
		{"a name nothing declares", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构 验收"}},
			"ci:build, ci:e2e, manual:真实机构验收, manual:礼玥回归"},
		{"a partial name is not a match", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构"}},
			"ci:build, ci:e2e, manual:真实机构验收, manual:礼玥回归"},
	} {
		task := store.Task{PartialDelivery: tc.recorded}
		if got := names(taskRequirements(&task, body)); got != tc.want {
			t.Errorf("%s: requirements = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := names(taskRequirements(&store.Task{}, "No declarations here.")); got != "" {
		t.Fatalf("an Issue without declarations gained requirements: %q", got)
	}
}

// A Lead or Reviewer that starts on a recorded decision is told what the
// decision changes; an ordinary task's prompts carry none of it.
func TestPartialDeliveryPrompts(t *testing.T) {
	ordinary := store.Task{IssueNumber: 12}
	if partialDeliveryContext(&ordinary) != "" || partialDeliveryReviewContext(&ordinary) != "" {
		t.Fatalf("an ordinary task carries partial-delivery context")
	}
	if got, want := readyToMergePrompt(&store.Task{IssueNumber: 12, PRURL: "https://example.test/pr/12"}),
		"审查已通过，请确认是否合并 https://example.test/pr/12。"; got != want {
		t.Fatalf("ordinary approval prompt = %q, want %q", got, want)
	}

	partial := store.Task{IssueNumber: 12, PartialDelivery: &store.TaskPartialDelivery{TurnID: 9, Deferred: []string{"真实机构验收", "礼玥回归"}}}
	context := partialDeliveryContext(&partial)
	for _, want := range []string{"A partial delivery is in effect: the human agreed in Lead turn 9.",
		"Every done verdict must declare partial_delivery with the acceptance work that remains.",
		"Never close #12 with a closing keyword in pr_body, in remaining or in a commit message.",
		"The human agreed not to require this declared evidence this round: 真实机构验收, 礼玥回归."} {
		if !strings.Contains(context, want) {
			t.Errorf("Lead context is missing %q:\n%s", want, context)
		}
	}
	if strings.Contains(partialDeliveryContext(&store.Task{PartialDelivery: &store.TaskPartialDelivery{TurnID: 9}}), "declared evidence") {
		t.Errorf("Lead context lists deferred evidence the human did not defer")
	}

	reviewContext := partialDeliveryReviewContext(&partial)
	for _, want := range []string{"This PR is a partial delivery the human agreed to: it carries no closing line and its merge leaves the source Issue open.",
		"The acceptance work it does not deliver is listed in the PR description under Remaining acceptance work",
		"do not report that work, or the Issue staying open, as a defect or a missing result",
		"The human also agreed not to require this declared evidence this round: 真实机构验收, 礼玥回归. Every other declared requirement is still required.",
		"Use CHANGES_REQUIRED when the PR description misstates the scope"} {
		if !strings.Contains(reviewContext, want) {
			t.Errorf("reviewer context is missing %q:\n%s", want, reviewContext)
		}
	}
	if !strings.HasSuffix(reviewContext, "\n") {
		t.Errorf("reviewer context must end with a newline so the prompt stays one paragraph")
	}

	// The reviewer prompt of an ordinary delivery is byte for byte the
	// prompt without the context.
	issueText := issue.Issue{Number: 12, Title: "Fixture", Body: "## Verification\n- Manual: 真实机构验收 | ./v.sh\n"}
	pr := merge.PullRequest{Number: 5, BaseBranch: "main"}
	plain := reviewerPrompt("skill", issueText, pr, nil, ordinary, "base", "head", "")
	if strings.Contains(plain, "partial delivery") {
		t.Fatalf("an ordinary review prompt mentions partial delivery:\n%s", plain)
	}
	partial.PartialDelivery.Deferred = nil
	prompted := reviewerPrompt("skill", issueText, pr, nil, partial, "base", "head", "")
	if !strings.Contains(prompted, "This PR is a partial delivery the human agreed to") ||
		strings.Contains(prompted, "The human also agreed not to require") {
		t.Fatalf("partial review prompt is wrong:\n%s", prompted)
	}
	if got, want := strings.Replace(prompted, partialDeliveryReviewContext(&partial), "", 1), plain; got != want {
		t.Fatalf("partial review prompt differs from the ordinary one by more than its context")
	}

	if got, want := readyToMergePrompt(&store.Task{IssueNumber: 12, PRURL: "u", PartialDelivery: partial.PartialDelivery}),
		"审查已通过。这是部分交付：合并后不关闭 Issue #12，剩余验收事项见 PR 描述。请确认是否合并 u。"; got != want {
		t.Fatalf("partial approval prompt = %q, want %q", got, want)
	}
}

// Every place the daemon derives the required evidence from the Issue body
// goes through taskRequirements: a path that reads the declarations directly
// would demand the evidence the human agreed to defer.
func TestIssueRequirementsAreDerivedThroughTaskRequirements(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var calls []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				selector, ok := node.(*ast.SelectorExpr)
				if !ok || selector.Sel.Name != "Requirements" {
					return true
				}
				if qualifier, ok := selector.X.(*ast.Ident); ok && qualifier.Name == "review" {
					calls = append(calls, function.Name.Name)
				}
				return true
			})
		}
	}
	// controlLead reads the full list only to check which names a decision
	// may defer; it never decides what evidence is required.
	if strings.Join(calls, ",") != "controlLead,taskRequirements" {
		t.Fatalf("review.Requirements is called outside taskRequirements: %v", calls)
	}
}

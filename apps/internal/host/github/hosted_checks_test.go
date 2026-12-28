package github

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestHostedChecksForEveryProject(t *testing.T) {
	for _, tc := range []struct{ label, checks, want string }{
		{"empty first read", "", "pending"},
		{"other project failure", civCheck("web", "COMPLETED", "FAILURE"), "failed"},
		{"queued", civCheck("web", "QUEUED", ""), "pending"},
		{"cancelled", civCheck("web", "COMPLETED", "CANCELLED"), "interrupted"},
		{"timed out", civCheck("web", "COMPLETED", "TIMED_OUT"), "interrupted"},
		{"mixed", civCheck("build", "IN_PROGRESS", "") + "," + civCheck("web", "COMPLETED", "FAILURE"), "failed"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			fakeBin(t, mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "["+tc.checks+"]")...)
			h := &Host{project: protocol.Project{Repo: "acme/demo", Base: "main", Path: t.TempDir()}}
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}
			for _, err := range []error{h.CIVerdict(t.Context(), pr), h.Merge(t.Context(), pr)} {
				if got := ciVerdictState(t, err); got != tc.want || hasCall(t, "pr merge") {
					t.Fatalf("want %s with no merge, got %v", tc.want, err)
				}
			}
		})
	}
}

func TestEmptyRecheckAndLateReports(t *testing.T) {
	for _, tc := range []struct{ name, rollup, want string }{
		{"docs only", "[]", ""},
		{"delayed queue", "[" + civCheck("web", "QUEUED", "") + "]", "pending"},
		{"delayed failure", "[" + civCheck("web", "COMPLETED", "FAILURE") + "]", "failed"},
		{"rerun succeeded", "[" + civCheck("web", "COMPLETED", "SUCCESS") + "]", ""},
		{"skipped and neutral", "[" + civCheck("web", "COMPLETED", "SKIPPED") + "," + civCheck("lint", "COMPLETED", "NEUTRAL") + "]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, tc.rollup)
			if tc.name == "skipped and neutral" {
				rules = append(rules, civGraphQLRule(grCheck("web", "COMPLETED", "SKIPPED", false)+","+grCheck("lint", "COMPLETED", "NEUTRAL", false))...)
			}
			initial := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "[]")[2]
			initial[0] = "@1:" + initial[0]
			fakeBin(t, append([]fakeRule{initial}, rules...)...)
			h := testHost(t)
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}
			if err := h.Merge(t.Context(), pr); ciVerdictState(t, err) != "pending" || hasCall(t, "pr merge") {
				t.Fatal(err)
			}
			pr.CIRecheck = true
			if err := h.CIVerdict(t.Context(), pr); tc.want == "" && err != nil || tc.want != "" && ciVerdictState(t, err) != tc.want {
				t.Fatalf("approval recheck: %v", err)
			}
			err := h.Merge(t.Context(), pr)
			if tc.want == "" {
				if err != nil || !hasCall(t, "pr merge 12") {
					t.Fatalf("expected merge: %v", err)
				}
			} else if ciVerdictState(t, err) != tc.want || hasCall(t, "pr merge") {
				t.Fatal(err)
			}
		})
	}
}

func TestHostedChecksPagedMerge(t *testing.T) {
	first := strings.TrimSuffix(strings.Repeat(civCheck("green", "COMPLETED", "SUCCESS")+",", 100), ",")
	firstRequired := strings.TrimSuffix(strings.Repeat(grCheck("green", "COMPLETED", "SUCCESS", false)+",", 100), ",")
	for _, changed := range []bool{false, true} {
		rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "["+first+"]")
		pages := civGraphQLPages(firstRequired, grCheck("late", "COMPLETED", "FAILURE", false))
		if changed {
			pages[1][2] = strings.Replace(pages[1][2], "aaa111", "other", 1)
		}
		fakeBin(t, append(rules, pages...)...)
		err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
		if err == nil || hasCall(t, "pr merge") {
			t.Fatalf("unsafe merge: %v", err)
		}
		if changed {
			if !strings.Contains(err.Error(), "changed PR head") {
				t.Fatal(err)
			}
		} else if ciVerdictState(t, err) != "failed" || !strings.Contains(err.Error(), "late") {
			t.Fatal(err)
		}
	}
}

func TestHostedChecksMissingRollupIsNotEmpty(t *testing.T) {
	fakeBin(t, mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "null")...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000", CIRecheck: true})
	if err == nil || !strings.Contains(err.Error(), "missing status check rollup") || hasCall(t, "pr merge") {
		t.Fatalf("missing rollup accepted: %v", err)
	}
}

func TestHostedRequiredChecksAtBothDeliveryGates(t *testing.T) {
	const check = "test/api"
	for _, tc := range []struct {
		name, state, reported, graph, wantVerdict, wantCause string
	}{
		{"clean empty recheck", "CLEAN", "", "", "pending", "not reported"},
		{"blocked empty recheck", "BLOCKED", "", "", "pending", "not reported"},
		{"wrong source", "CLEAN", civCheck(check, "COMPLETED", "SUCCESS"), grCheck(check, "COMPLETED", "SUCCESS", false), "pending", "not reported"},
		{"required skipped", "CLEAN", civCheck(check, "COMPLETED", "SKIPPED"), grCheck(check, "COMPLETED", "SKIPPED", true), "interrupted", "SKIPPED"},
		{"required neutral", "CLEAN", civCheck(check, "COMPLETED", "NEUTRAL"), grCheck(check, "COMPLETED", "NEUTRAL", true), "interrupted", "NEUTRAL"},
		{"required failure", "CLEAN", civCheck(check, "COMPLETED", "FAILURE"), "", "failed", "unsuccessfully"},
		{"required cancelled", "CLEAN", civCheck(check, "COMPLETED", "CANCELLED"), "", "interrupted", "CANCELLED"},
		{"required timeout", "CLEAN", civCheck(check, "COMPLETED", "TIMED_OUT"), "", "interrupted", "TIMED_OUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000", CIRecheck: true}
			merge := mergeRules("OPEN", tc.state, "MERGEABLE", false, "["+tc.reported+"]")
			pinned := strings.Replace(rulesetRequires(check), `"integration_id":null`, `"integration_id":7`, 1)
			required := civRulesFull("OPEN", tc.state, "MERGEABLE", tc.reported, pinned, "", tc.graph)
			fakeBin(t, append(required, merge...)...)
			h := testHost(t)
			for _, gate := range []func() error{
				func() error { return h.CIVerdict(t.Context(), pr) },
				func() error { return h.Merge(t.Context(), pr) },
			} {
				if err := gate(); err == nil || !strings.Contains(err.Error(), check) || !strings.Contains(err.Error(), tc.wantCause) || ciVerdictState(t, err) != tc.wantVerdict {
					t.Fatalf("want %s because %s %s, got %v", tc.wantVerdict, check, tc.wantCause, err)
				}
			}
			if hasCall(t, "pr merge") {
				t.Fatal("attempted merge without evidence of the required check")
			}
		})
	}
}

func TestHostedChecksReadEveryBranchRulesPage(t *testing.T) {
	rules := civRules("OPEN", "CLEAN", "MERGEABLE", "")
	rules[2][2] = "[" + strings.TrimSuffix(strings.Repeat(`{"type":"pull_request"},`, 100), ",") + "]"
	rules = append(rules, fakeRule{"api repos/acme/demo/rules/branches/main?per_page=100&page=2", "0", rulesetRequires("test/next-page"), ""})
	err := civVerdict(t, rules)
	if ciVerdictState(t, err) != "pending" || !strings.Contains(err.Error(), "test/next-page") {
		t.Fatalf("required check on a following rules page was missed: %v", err)
	}
}

func TestHostedChecksOnPlansWithoutBranchRules(t *testing.T) {
	const planUnavailable = "gh: Upgrade to GitHub Pro or make this repository public to enable this feature. (HTTP 403)\\n"
	for _, tc := range []struct {
		name, stderr string
		protected    bool
		wantPass     bool
	}{
		{"unprotected branch with rulesets unavailable", planUnavailable, false, true},
		{"generic forbidden response", "gh: Resource not accessible by personal access token (HTTP 403)\\n", false, false},
		{"protected branch with rulesets unavailable", planUnavailable, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := civRules("OPEN", "CLEAN", "MERGEABLE", "")
			if tc.protected {
				rules[1][2] = `{"protected":true}`
			}
			rules[2][1], rules[2][2], rules[2][3] = "1", "", tc.stderr
			fakeBin(t, append(rules, mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "[]")...)...)
			h := testHost(t)
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000", CIRecheck: true}
			for _, err := range []error{h.CIVerdict(t.Context(), pr), h.Merge(t.Context(), pr)} {
				if (err == nil) != tc.wantPass || !tc.wantPass && !strings.Contains(err.Error(), "HTTP 403") {
					t.Fatalf("branch rules availability: %v", err)
				}
			}
			if hasCall(t, "pr merge") != tc.wantPass {
				t.Fatal("merge eligibility did not follow branch rules availability")
			}
		})
	}
}

func TestHostedRequiredChecksRereadCurrentEvidence(t *testing.T) {
	const check = "test/api"
	report := civCheck(check, "COMPLETED", "SUCCESS")
	graph := grCheck(check, "COMPLETED", "SUCCESS", true)
	rules := civRulesFull("OPEN", "CLEAN", "MERGEABLE", report, rulesetRequires(check), "", graph)
	good := rules[4]
	stale := good
	stale[0] = "@1:" + stale[0]
	stale[2] = strings.Replace(stale[2], `"statusCheckRollup":{"commit":{"oid":"aaa111"}`, `"statusCheckRollup":{"commit":{"oid":"old"}`, 1)
	wrongTarget := good
	wrongTarget[0] = "@2:" + wrongTarget[0]
	wrongTarget[2] = strings.Replace(wrongTarget[2], `"baseRefName":"main"`, `"baseRefName":"different"`, 1)
	blocked := good
	blocked[0] = "@3:" + blocked[0]
	blocked[1], blocked[2], blocked[3] = "1", "", "gh: HTTP 429: API rate limit exceeded\\n"
	rules[4] = stale
	rules = append(rules, wrongTarget, blocked, good)
	fakeBin(t, append(rules, mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "["+report+"]")...)...)
	h := testHost(t)
	pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000", CIRecheck: true}
	if err := h.CIVerdict(t.Context(), pr); err == nil || !strings.Contains(err.Error(), "rollup commit") {
		t.Fatalf("stale report accepted: %v", err)
	}
	if err := h.CIVerdict(t.Context(), pr); err == nil || !strings.Contains(err.Error(), "changed PR target") {
		t.Fatalf("retargeted report accepted: %v", err)
	}
	if err := h.Merge(t.Context(), pr); err == nil || !strings.Contains(err.Error(), "rate limit exceeded") || hasCall(t, "pr merge") {
		t.Fatalf("query failure accepted: %v", err)
	}
	if err := h.CIVerdict(t.Context(), pr); err != nil {
		t.Fatalf("approval did not recover after the current evidence reported: %v", err)
	}
	if err := h.Merge(t.Context(), pr); err != nil || !hasCall(t, "pr merge") {
		t.Fatalf("merge did not recover after the current evidence reported: %v", err)
	}
}

func TestHostedRequiredChecksUseOrdinaryBranchRead(t *testing.T) {
	for _, tc := range []struct{ policy, want string }{
		{`{"enabled":true,"required_status_checks":{"enforcement_level":"non_admins","contexts":["test/api"]}}`, "test/api"},
		{`{"enabled":true,"required_status_checks":{"enforcement_level":"off","contexts":[]}}`, ""},
		{`{"enabled":false}`, ""},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			rules := civProtectedUnreadable("OPEN", "CLEAN", "MERGEABLE", "", "[]", "")
			rules[1][2] = `{"protected":true,"protection":` + tc.policy + `}`
			err := civVerdict(t, rules)
			if hasCall(t, "protection/required_status_checks") {
				t.Fatal("ordinary branch policy unnecessarily required an admin read")
			}
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("wrong verdict from ordinary branch protection: %v", err)
			}
		})
	}
}

func TestHostedRequiredCheckSkipCannotHideBehindSameNameSuccess(t *testing.T) {
	const name = "test/api"
	for _, conclusions := range [][2]string{{"SUCCESS", "SKIPPED"}, {"SKIPPED", "SUCCESS"}} {
		reports := civCheck(name, "COMPLETED", conclusions[0]) + "," + civCheck(name, "COMPLETED", conclusions[1])
		graph := grCheck(name, "COMPLETED", conclusions[0], true) + "," + grCheck(name, "COMPLETED", conclusions[1], true)
		rules := civRulesFull("OPEN", "CLEAN", "MERGEABLE", reports, rulesetRequires(name), "", graph)
		err := civVerdict(t, rules)
		if err == nil || ciVerdictState(t, err) != "interrupted" || !strings.Contains(err.Error(), "SKIPPED") {
			t.Fatalf("success hid a required skip in %v: %v", conclusions, err)
		}
	}
}

func TestRepositoryChecksBeforeApprovalAndMerge(t *testing.T) {
	server := `{"workflowName":"server","name":"test","status":"COMPLETED","conclusion":"SUCCESS"}`
	web := strings.Replace(server, "server", "web", 1)
	for _, tc := range []struct{ name, checks, want string }{
		{"empty recheck", "", "pending"},
		{"missing sibling", server, "pending"},
		{"same job other workflow", server + "," + server, "pending"},
		{"both passed", server + "," + web, ""},
		{"required skipped", server + "," + strings.Replace(web, "SUCCESS", "SKIPPED", 1), "interrupted"},
		{"optional skipped", server + "," + web + "," + civCheck("lint", "COMPLETED", "SKIPPED"), ""},
		{"empty file", server + "," + web, "error"},
		{"read failure", server + "," + web, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "["+tc.checks+"]")
			read := fakeRule{"show bbb000:.github/required-checks", "0", "server / test\\nweb / test\\n", ""}
			if strings.Contains(tc.name, "skipped") {
				graph := func(name, result string) string {
					return strings.TrimSuffix(grCheck("test", "COMPLETED", result, false), "}") + `,"checkSuite":{"workflowRun":{"workflow":{"name":"` + name + `"}}}}`
				}
				nodes := graph("server", "SUCCESS") + "," + graph("web", "SKIPPED")
				if tc.name == "optional skipped" {
					nodes = graph("server", "SUCCESS") + "," + graph("web", "SUCCESS") + "," + grCheck("lint", "COMPLETED", "SKIPPED", false)
				}
				rules = append(rules, civGraphQLRule(nodes)...)
			}
			if tc.name == "empty file" {
				read[2] = ""
			}
			if tc.name == "read failure" {
				read = fakeRule{read[0], "1", "", "read failed"}
			}
			fakeBin(t, append(rules, fakeRule{"ls-tree --name-only bbb000 -- .github/required-checks", "0", ".github/required-checks", ""}, read)...)
			h := testHost(t)
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000", CIRecheck: true}
			for _, err := range []error{h.CIVerdict(t.Context(), pr), h.Merge(t.Context(), pr)} {
				if tc.want == "error" {
					if err == nil || tc.name == "read failure" && !strings.Contains(err.Error(), "read failed") || tc.name == "empty file" && !strings.Contains(err.Error(), "empty .github/required-checks") {
						t.Fatal(err)
					}
				} else if tc.want == "" && err != nil || tc.want != "" && ciVerdictState(t, err) != tc.want {
					t.Fatal(err)
				}
			}
			if hasCall(t, "pr merge") != (tc.want == "") {
				t.Fatal("unexpected merge decision")
			}
		})
	}
}

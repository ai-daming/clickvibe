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
			initial := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "[]")[2]
			initial[0] = "@1:" + initial[0]
			fakeBin(t, append([]fakeRule{initial}, rules...)...)
			h := testHost(t)
			pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}
			if err := h.Merge(t.Context(), pr); ciVerdictState(t, err) != "pending" || hasCall(t, "pr merge") {
				t.Fatal(err)
			}
			pr.CIRecheck = true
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
	for _, changed := range []bool{false, true} {
		rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, "["+first+"]")
		pages := civGraphQLPages(first, grCheck("late", "COMPLETED", "FAILURE", false))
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

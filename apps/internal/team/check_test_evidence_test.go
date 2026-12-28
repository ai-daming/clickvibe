package team

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProjectTestEvidenceScopes(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	plan := `{"reason":"Go and Web changed","items":[{"id":"go/shard-0","reason":"Go changed"},{"id":"web/project-settings","reason":"settings changed"}]}`
	results := `{"items":[{"id":"go/shard-0","status":"passed","source":"go.jsonl"},{"id":"web/project-settings","status":"passed","source":"stderr"}]}`
	cases := []struct {
		name, plan, results, scope, gap string
		resultMode                      bool
		beforeResults, exit             string
	}{
		{name: "command only", scope: "command_only"},
		{name: "plan only", plan: plan, scope: "plan_only"},
		{name: "results only", results: results, resultMode: true, scope: "results_only"},
		{name: "matched", plan: plan, results: results, resultMode: true, scope: "matched"},
		{name: "extra reported result", plan: plan, results: strings.Replace(results, `}]}`, `},{"id":"web/extra","status":"passed","source":"stderr"}]}`, 1), resultMode: true, scope: "matched"},
		{name: "contradictory results", plan: plan, results: strings.Replace(results, `}]}`, `},{"id":"web/project-settings","status":"skipped","source":"stderr"}]}`, 1), resultMode: true, scope: "gap", gap: "web/project-settings: conflicting or duplicate results"},
		{name: "candidate changed", plan: plan, results: results, resultMode: true, scope: "gap", gap: "check changed the candidate", beforeResults: `touch dirty.txt`},
		{name: "old result artifact", plan: plan, results: results, resultMode: true, scope: "gap", gap: "predates this check run", beforeResults: `touch -t 202001010000 "$CV_CHECK_ARTIFACT_DIR/go.jsonl"`},
		{name: "explicit zero", plan: `{"reason":"documentation only","items":[]}`, results: `{"items":[]}`, resultMode: true, scope: "zero"},
		{name: "unknown is a gap", plan: `{"reason":"unmapped change","items":[],"unknown":["shared fixture"]}`, results: `{"items":[]}`, resultMode: true, scope: "gap", gap: "shared fixture"},
		{name: "missing plan", plan: "exit 0", results: results, resultMode: true, scope: "gap", gap: "read test plan"},
		{name: "missing results", plan: plan, resultMode: true, scope: "gap", gap: "read test results"},
		{name: "missing web", plan: plan, results: `{"items":[{"id":"go/shard-0","status":"passed","source":"go.jsonl"}]}`, resultMode: true, scope: "gap", gap: "web/project-settings: missing result"},
		{name: "skipped web", plan: plan, results: strings.Replace(results, `"id":"web/project-settings","status":"passed"`, `"id":"web/project-settings","status":"skipped"`, 1), resultMode: true, scope: "gap", gap: "web/project-settings: skipped"},
		{name: "failed web with zero exit", plan: plan, results: strings.Replace(results, `"id":"web/project-settings","status":"passed"`, `"id":"web/project-settings","status":"failed"`, 1), resultMode: true, scope: "gap", gap: "web/project-settings: failed"},
		{name: "passing report with failed check", plan: plan, results: results, resultMode: true, scope: "gap", gap: "check command failed", exit: "exit 5"},
		{name: "stale run", plan: plan, results: `stale:` + results, resultMode: true, scope: "gap", gap: "different check run"},
		{name: "invalid report", plan: plan, results: `invalid JSON`, resultMode: true, scope: "gap", gap: "decode test results"},
		{name: "out of scope reference", plan: plan, results: strings.Replace(results, `"go.jsonl"`, `"../go.jsonl"`, 1), resultMode: true, scope: "gap", gap: "invalid artifact path"},
		{name: "symlinked source", plan: plan, results: strings.Replace(results, `"go.jsonl"`, `"linked"`, 1), resultMode: true, scope: "gap", gap: "regular file", beforeResults: `ln -s "$CV_CHECK_PLAN_PATH" "$CV_CHECK_ARTIFACT_DIR/linked"`},
		{name: "missing stream", plan: plan, results: strings.Replace(results, `"stderr"`, `"stdout"`, 1), resultMode: true, scope: "gap", gap: "stdout was empty"},
		{name: "archived source redacted", plan: plan, results: results, resultMode: true, scope: "matched", beforeResults: `printf 'token=ghp_GotCheckSecret12345\n' >> "$CV_CHECK_ARTIFACT_DIR/go.jsonl"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tm, sink, journal, repo := checkEvidenceFixture(t)
			tm.job.Base = headSHA(t, repo)
			candidate := commitFile(t, repo, "main", "evidence-candidate.txt", "candidate material", "new candidate")
			tm.base = candidate
			tm.launch = journal
			check := `test -z "${CV_CHECK_RUN_ID:-}"`
			if tc.plan != "" || tc.resultMode {
				check = fmt.Sprintf(`test "$CV_CHECK_BASELINE" = %q
 test "$CV_CHECK_CANDIDATE" = %q
 test "$(git rev-parse HEAD)" = "$CV_CHECK_CANDIDATE"
 echo 'native Web test result' >&2`, tm.job.Base, candidate)
			}
			if tc.plan != "" {
				check += `
test -s "$CV_CHECK_PLAN_PATH"`
			}
			if tc.resultMode {
				check += "\nprintf '{\"Action\":\"pass\"}\\n' > \"$CV_CHECK_ARTIFACT_DIR/go.jsonl\"\n" + tc.beforeResults
				if tc.results != "" {
					check += "\n" + writeCheckTestEvidence("CV_CHECK_RESULTS_PATH", tc.results)
				}
			}
			tm.job.Project.Checks = [][]string{{"sh", "-ec", check + "\n" + tc.exit}}
			if tc.plan != "" || tc.resultMode {
				cfg := protocol.CheckEvidenceConfig{Results: tc.resultMode}
				if tc.plan != "" {
					planner := tc.plan
					if strings.HasPrefix(planner, "{") {
						planner = `test ! -e "${CV_CHECK_RESULTS_PATH:-/never-created}"
 test "$(git rev-parse HEAD)" = "$CV_CHECK_CANDIDATE"
 git merge-base --is-ancestor "$CV_CHECK_BASELINE" "$CV_CHECK_CANDIDATE"
` + writeCheckTestEvidence("CV_CHECK_PLAN_PATH", tc.plan)
					}
					cfg.Plan = []string{"sh", "-ec", planner}
				}
				tm.job.Project.CheckEvidence = map[int]protocol.CheckEvidenceConfig{0: cfg}
			}
			err := tm.checks(t.Context(), repo, "review")
			if tc.gap == "" && err != nil || tc.gap != "" && (err == nil || !strings.Contains(err.Error(), tc.gap)) {
				t.Fatalf("check error = %v, want gap %q", err, tc.gap)
			}
			checks := eventsOfKind(t, sink, "check")
			if len(checks) != 1 || !strings.Contains(checks[0].Text, " at "+candidate+" in ") ||
				!strings.Contains(checks[0].Text, "target baseline "+tm.job.Base) {
				t.Fatalf("human check evidence must name the observed candidate and its target baseline: %+v", checks)
			}
			var rep checkReport
			var summary protocol.JournalSummary
			summaries, _ := journalKinds(sink)
			for _, e := range summaries {
				var j protocol.JournalSummary
				if err := json.Unmarshal([]byte(e.Text), &j); err != nil {
					t.Fatal(err)
				}
				r := checkEvidenceReport(t, checkEvidenceBody(t, tm, j, "bodies/report.json"))
				if r.Phase == "review" {
					rep, summary = r, j
				}
			}
			if rep.TestEvidence.Scope() != tc.scope || rep.Commit != candidate || rep.Baseline != tm.job.Base {
				t.Fatalf("check report = %+v, want %s and exact candidate/baseline with exit", rep, tc.scope)
			}
			if tc.gap != "" && (rep.Outcome == CheckPassed || !strings.Contains(strings.Join(summary.Gaps, " "), tc.gap)) {
				t.Fatalf("check record does not show its evidence gap: report %+v, summary %+v", rep, summary)
			}
			if tc.name == "missing plan" {
				if rep.ExitCode != nil || rep.Started == nil || *rep.Started {
					t.Fatalf("check should not start when the required plan is missing: %+v", rep)
				}
			} else if tc.exit == "" && (rep.ExitCode == nil || *rep.ExitCode != 0) {
				t.Fatalf("expected an observed exit zero: %+v", rep)
			}
			if tc.name == "archived source redacted" {
				artifact := checkEvidenceBody(t, tm, summary, "bodies/test-artifacts/go.jsonl")
				if strings.Contains(string(artifact), "GotCheckSecret12345") || !strings.Contains(string(artifact), `"Action":"pass"`) {
					t.Fatalf("archived source not readable and redacted: %s", artifact)
				}
			}
		})
	}
}

func writeCheckTestEvidence(pathVar, jsonBody string) string {
	runID := `"$CV_CHECK_RUN_ID"`
	if strings.HasPrefix(jsonBody, "stale:") {
		jsonBody = strings.TrimPrefix(jsonBody, "stale:")
		runID = `'previous-run'`
	}
	if !strings.HasPrefix(jsonBody, "{") {
		return fmt.Sprintf("printf '%%s\\n' '%s' > \"$%s\"", jsonBody, pathVar)
	}
	return fmt.Sprintf(`printf '{"run_id":"%%s",%%s\n' %s '%s' > "$%s"`, runID, jsonBody[1:], pathVar)
}

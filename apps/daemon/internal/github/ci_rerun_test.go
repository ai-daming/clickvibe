package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// The fixtures replay the #636 shape: a preparation step ("Prepare FFmpeg")
// times out at the runner deadline, the declared test steps sit behind it and
// are skipped, a parallel browser job stays green in another workflow, the
// aggregate job depends on the root in the pinned workflow graph and reports
// the skipped upstream work as its own failure, and the actual low-level
// command cause stays unknown: only the pinned runner-timeout marker on a
// line attributed to the root job's exact failed step corroborates it.
const (
	rerunRepo       = "testorg/project"
	rerunHead       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rerunRunID      = 49352243310
	rerunAttempt    = 1
	rerunRootJobID  = 151876383478
	rerunSuite      = 777
	rerunMarker     = "The job running on runner has exceeded the maximum execution time of 10 minutes"
	rerunBaseBranch = "main"
	rerunBranch     = "candidate"
)

const rerunWorkflowContent = `name: CI
on: pull_request
jobs:
  browser-tests:
    steps: []
  server-tests:
    needs: []
    steps: []
  ci-summary:
    needs: [server-tests]
    steps: []
`

func rerunPolicy(t *testing.T) *config.CIRerunPolicy {
	t.Helper()
	return rerunPolicyForContent(t, rerunWorkflowContent)
}

func rerunPolicyForContent(t *testing.T, content string) *config.CIRerunPolicy {
	t.Helper()
	return &config.CIRerunPolicy{
		Enabled:            true,
		WorkflowPins:       []string{rerunPinForContent(t, content)},
		PreparationSteps:   []string{"Prepare FFmpeg"},
		TestSteps:          []string{"Run server tests"},
		AggregateJobs:      []string{"ci-summary"},
		TimeoutLogMarkers:  []string{rerunMarker},
		PrepTimeoutSeconds: 600,
		Attestation:        "root job and its dependents are scheduling-only; scripts, actions and transitive execution publish and deploy nothing",
	}
}

func rerunPinForContent(t *testing.T, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	return ".github/workflows/ci.yml@sha256:" + hex.EncodeToString(sum[:])
}

func rerunCandidate() CIRerunCandidate {
	return CIRerunCandidate{PRNumber: 636, Branch: rerunBranch, Head: rerunHead, BaseBranch: rerunBaseBranch}
}

func rerunPRJSON() string {
	return fmt.Sprintf(`{"state":"open","head":{"ref":%q,"sha":%q,"repo":{"full_name":%q}},"base":{"ref":%q}}`,
		rerunBranch, rerunHead, rerunRepo, rerunBaseBranch)
}

func rerunRunsJSON(conclusion string) string {
	return fmt.Sprintf(`{"total_count":1,"workflow_runs":[{"id":%d,"status":"completed","conclusion":%q,"head_sha":%q,"path":".github/workflows/ci.yml","run_attempt":%d}]}`,
		rerunRunID, conclusion, rerunHead, rerunAttempt)
}

func rerunRunJSON(attempt int, conclusion string) string {
	return fmt.Sprintf(`{"id":%d,"run_attempt":%d,"status":"completed","conclusion":%q,"head_sha":%q,"head_branch":%q,"event":"pull_request","path":".github/workflows/ci.yml","check_suite_id":%d,"created_at":"2026-12-14T17:49:00Z","head_repository":{"full_name":%q}}`,
		rerunRunID, attempt, conclusion, rerunHead, rerunBranch, rerunSuite, rerunRepo)
}

// rerunPullsJSON lists the pull requests the commit→pulls endpoint
// associates with the candidate head; the production shape is a bare array.
func rerunPullsJSON(numbers ...int) string {
	items := make([]string, 0, len(numbers))
	for _, n := range numbers {
		items = append(items, fmt.Sprintf(`{"number":%d}`, n))
	}
	return "[" + strings.Join(items, ",") + "]"
}

func rerunJobsJSON(rootStepConclusion, secondRootJob string) string {
	jobs := fmt.Sprintf(`{"total_count":3,"jobs":[
		{"id":100,"name":"browser-tests","status":"completed","conclusion":"success","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900001",
		 "steps":[{"name":"Prepare FFmpeg","number":1,"status":"completed","conclusion":"success",
		           "started_at":"2026-12-14T17:40:00Z","completed_at":"2026-12-14T17:40:14Z"}]},
		{"id":%d,"name":"server-tests","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900002",
		 "steps":[{"name":"Set up Java","number":1,"status":"completed","conclusion":"success",
		           "started_at":"2026-12-14T17:49:00Z","completed_at":"2026-12-14T17:50:30Z"},
		          {"name":"Prepare FFmpeg","number":2,"status":"completed","conclusion":%q,
		           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"},
		          {"name":"Run server tests","number":3,"status":"completed","conclusion":"skipped",
		           "started_at":null,"completed_at":null},
		          {"name":"Post Cache FFmpeg","number":4,"status":"completed","conclusion":"success",
		           "started_at":"2026-12-14T18:00:38Z","completed_at":"2026-12-14T18:00:39Z"}]},
		{"id":300,"name":"ci-summary","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900003",
		 "steps":[{"name":"Run server tests","number":1,"status":"completed","conclusion":"skipped",
		           "started_at":null,"completed_at":null},
		          {"name":"Collect results","number":2,"status":"completed","conclusion":"failure",
		           "started_at":"2026-12-14T18:00:40Z","completed_at":"2026-12-14T18:00:41Z"}]}]}`,
		rerunRootJobID, rootStepConclusion)
	if secondRootJob != "" {
		jobs = fmt.Sprintf(`{"total_count":4,"jobs":[{"id":100,"name":"browser-tests","status":"completed","conclusion":"success","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900001"},
			{"id":%d,"name":"server-tests","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900002",
			 "steps":[{"name":"Prepare FFmpeg","number":1,"status":"completed","conclusion":%q,
			           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"}]},
			{"id":400,"name":%q,"status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900004",
			 "steps":[{"name":"Also broken","number":1,"status":"completed","conclusion":"failure",
			           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"}]},
			{"id":300,"name":"ci-summary","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900003"}]}`,
			rerunRootJobID, rootStepConclusion, secondRootJob)
	}
	return strings.NewReplacer("\n", " ", "\t", "").Replace(jobs)
}

func rerunChecksJSON(foreignSuite bool) string {
	suite := rerunSuite
	if foreignSuite {
		suite = 888
	}
	return fmt.Sprintf(`{"total_count":3,"check_runs":[
		{"id":900001,"name":"browser-tests","conclusion":"success","check_suite":{"id":%d}},
		{"id":900002,"name":"server-tests","conclusion":"failure","check_suite":{"id":%d}},
		{"id":900003,"name":"ci-summary","conclusion":"failure","check_suite":{"id":%d}}]}`,
		suite, suite, suite)
}

func rerunContentsJSON(content string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(content))
	return fmt.Sprintf(`{"path":".github/workflows/ci.yml","encoding":"base64","content":%q}`, encoded)
}

// rerunExecuteSkippedTestSteps rewrites skipped declared-test steps to an
// executed failure: onlyRoot replaces just the root's occurrence, otherwise
// every occurrence runs.
func rerunExecuteSkippedTestSteps(jobs string, onlyRoot bool) string {
	re := regexp.MustCompile(`"conclusion":"skipped",\s+"started_at":null,"completed_at":null`)
	executed := `"conclusion":"failure","started_at":"2026-12-14T18:00:40Z","completed_at":"2026-12-14T18:01:40Z"`
	if onlyRoot {
		loc := re.FindStringIndex(jobs)
		if loc == nil {
			return jobs
		}
		return jobs[:loc[0]] + executed + jobs[loc[1]:]
	}
	return re.ReplaceAllString(jobs, executed)
}

func rerunLegacyStatusJSON() string {
	return `{"state":"success","statuses":[{"context":"lint","state":"success"}]}`
}

// rerunFixtures holds the evidence an isolated fake gh serves.
type rerunFixtures struct {
	pr, runs, runDetail, contents, baseContents, mergeContents, pulls, baseCommits, jobs, checks, legacy, log string
}

func rerunDefaultFixtures() rerunFixtures {
	contents := ""
	return rerunFixtures{
		pr:            rerunPRJSON(),
		runs:          rerunRunsJSON("failure"),
		runDetail:     rerunRunJSON(rerunAttempt, "failure"),
		contents:      rerunContentsJSON(rerunWorkflowContent),
		baseContents:  contents,
		mergeContents: "same",
		pulls:         rerunPullsJSON(636),
		// Live-verified shape: the List-commits endpoint returns a BARE ARRAY.
		baseCommits: `[]`,
		jobs:        rerunJobsJSON("failure", ""),
		checks:      rerunChecksJSON(false),
		legacy:      rerunLegacyStatusJSON(),
		log: fmt.Sprintf(`printf '%%b\n' 'server-tests\tPrepare FFmpeg\t2026-12-14T18:00:38.0000000Z %s';`,
			rerunMarker),
	}
}

// rerunFixture installs one isolated fake gh serving the given evidence.
func rerunFixture(t *testing.T, f rerunFixtures) *Client {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RETRY_COUNTER_FILE", counter)
	fakeGH(t, fmt.Sprintf(`case "$1 $2" in
  "run view")
    if [ "$3" != "%d" ]; then exit 31; fi
    %s
    exit 0;;
  *)
    case "$4" in
      "repos/testorg/project/pulls/636") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs?head_sha=%s&branch=%s&per_page=100") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs/%d") printf '%%s' '%s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=%s") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs/%d/attempts/"*"jobs?per_page=100") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/check-runs?per_page=100") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/status") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/pulls") printf '%%s' '%s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=refs%%2Fpull%%2F636%%2Fmerge")
        if [ -n '%s' ] && [ '%s' != absent ]; then printf '%%s' '%s'; else exit 31; fi;;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref="*) printf '%%s' '%s';;
      "repos/testorg/project/commits?sha="*) printf '%%s' '%s';;
      *) exit 31;;
    esac;;
esac
`, rerunRunID, f.log, f.pr, rerunHead, rerunBranch, f.runs,
		rerunRunID, f.runDetail, rerunHead, f.contents,
		rerunRunID, f.jobs, rerunHead, f.checks, rerunHead, f.legacy,
		rerunHead, f.pulls, f.mergeContents, f.mergeContents, f.mergeContents, f.baseContents, f.baseCommits))
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client
}

func rerunDefaultFixture(t *testing.T, mutate func(*rerunFixtures)) *Client {
	t.Helper()
	f := rerunDefaultFixtures()
	if mutate != nil {
		mutate(&f)
	}
	// The base tip serves the same pinned content unless a test explicitly
	// drifts it away; empty means "same as the head content". The merge
	// resolution also defaults to the head content; the literal "absent"
	// removes the route entirely (missing merge ref).
	if f.baseContents == "" {
		f.baseContents = f.contents
	}
	if f.mergeContents == "" || f.mergeContents == "same" {
		f.mergeContents = f.contents
	}
	return rerunFixture(t, f)
}

func rerunRepoWith(policy *config.CIRerunPolicy) config.Repo {
	return config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: policy}
}

// TestCIRerunEvaluateReplays636PreparationTimeout reproduces the #636 shape
// at the adapter boundary: exactly one preparation root, declared tests that
// sit behind it and never ran, a green browser workflow, a dependent
// aggregate red, teardown steps tolerated, and pinned-marker corroboration
// attributed to the exact failed step.
func TestCIRerunEvaluateReplays636PreparationTimeout(t *testing.T) {
	client := rerunDefaultFixture(t, nil)
	result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.Decision != CIRerunReplaySafe {
		t.Fatalf("want replay-safe, got %v (%s)", result.Decision, result.Detail)
	}
	if result.Target.RunID != rerunRunID || result.Target.JobID != rerunRootJobID ||
		result.Target.Attempt != rerunAttempt || result.Target.WorkflowPath != ".github/workflows/ci.yml" ||
		result.Target.JobName != "server-tests" || result.Target.StepName != "Prepare FFmpeg" {
		t.Fatalf("wrong admitted target: %+v", result.Target)
	}
	if !strings.Contains(result.Target.Cause, "Prepare FFmpeg") || len(result.Target.Cause) > 300 {
		t.Fatalf("bad bounded cause: %q", result.Target.Cause)
	}
	if len(result.Checks) != 3 {
		t.Fatalf("want all bound check states (green included), got %+v", result.Checks)
	}
	bound := map[string]CIRerunCheck{}
	for _, ck := range result.Checks {
		if ck.CheckSuite != rerunSuite || ck.CheckRunID <= 0 {
			t.Fatalf("check identity lost its suite or check-run ID: %+v", ck)
		}
		bound[ck.Name] = ck
	}
	if bound["browser-tests"].Conclusion != "success" || bound["browser-tests"].CheckRunID != 900001 ||
		bound["server-tests"].CheckRunID != 900002 || bound["ci-summary"].CheckRunID != 900003 {
		t.Fatalf("bound check IDs wrong: %+v", result.Checks)
	}
}

func TestCIRerunEvaluateUnconfiguredRepoDoesNoReads(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RETRY_COUNTER_FILE", counter)
	countingGH(t, counter, "exit 31\n")
	if err := os.WriteFile(counter, []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	for _, repo := range []config.Repo{
		{Repo: rerunRepo, BaseBranch: rerunBaseBranch},
		{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: &config.CIRerunPolicy{}},
	} {
		result, err := client.CIRerunEvaluate(t.Context(), repo, rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate without policy: %v", err)
		}
		if result.Decision != CIRerunRejected {
			t.Fatalf("unconfigured repo must fail closed, got %v", result.Decision)
		}
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("unconfigured repos did %d reads, want 0", calls)
	}
}

func TestCIRerunEvaluateFailClosedContrasts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*rerunFixtures)
		policyMut func(*config.CIRerunPolicy)
		want      CIRerunDecision
		wantIn    string
	}{
		{"declared test step executed in the aggregate", func(f *rerunFixtures) {
			f.jobs = rerunExecuteSkippedTestSteps(f.jobs, false)
		}, nil, CIRerunRejected, "declared test step"},
		{"declared test step executed in the root", func(f *rerunFixtures) {
			f.jobs = rerunExecuteSkippedTestSteps(f.jobs, true)
		}, nil, CIRerunRejected, "declared test step"},
		{"no declared test step ever declared in the run", func(f *rerunFixtures) {
			f.jobs = strings.ReplaceAll(f.jobs, "Run server tests", "Something else")
		}, nil, CIRerunRejected, "no declared test step exists"},
		{"second root job", func(f *rerunFixtures) {
			f.jobs = rerunJobsJSON("failure", "linter")
		}, nil, CIRerunRejected, "multiple failed jobs"},
		{"foreign check suite", func(f *rerunFixtures) {
			f.checks = rerunChecksJSON(true)
		}, nil, CIRerunRejected, "another workflow"},
		{"unexplained failed check", func(f *rerunFixtures) {
			f.checks = strings.Replace(f.checks, `"name":"ci-summary","conclusion":"failure"`,
				`"name":"mystery-check","conclusion":"failure"`, 1)
		}, nil, CIRerunRejected, "maps to no rerunnable root"},
		{"root failed check missing", func(f *rerunFixtures) {
			f.checks = strings.Replace(f.checks, `{"id":900002,"name":"server-tests","conclusion":"failure","check_suite":{"id":777}}`,
				`{"id":900003,"name":"ci-summary","conclusion":"failure","check_suite":{"id":777}}`, 1)
		}, nil, CIRerunUnknown, "not positively associated"},
		{"root timed-out check is still failing evidence", func(f *rerunFixtures) {
			f.checks = strings.Replace(f.checks, `"name":"server-tests","conclusion":"failure"`,
				`"name":"server-tests","conclusion":"timed_out"`, 1)
		}, nil, CIRerunReplaySafe, ""},
		{"legacy status failure", func(f *rerunFixtures) {
			f.legacy = `{"state":"failure","statuses":[{"context":"deploy-status","state":"failure"}]}`
		}, nil, CIRerunRejected, "legacy status"},
		{"cancelled run", func(f *rerunFixtures) {
			f.runs = rerunRunsJSON("cancelled")
			f.runDetail = rerunRunJSON(rerunAttempt, "cancelled")
		}, nil, CIRerunRejected, "cancelled"},
		{"permission class", func(f *rerunFixtures) {
			f.runs = rerunRunsJSON("action_required")
			f.runDetail = rerunRunJSON(rerunAttempt, "action_required")
		}, nil, CIRerunRejected, "permissions, billing"},
		{"startup failure", func(f *rerunFixtures) {
			f.runs = rerunRunsJSON("startup_failure")
			f.runDetail = rerunRunJSON(rerunAttempt, "startup_failure")
		}, nil, CIRerunRejected, "startup"},
		{"cancelled step vetoes even with timeout evidence", func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"name":"Post Cache FFmpeg","number":4,"status":"completed","conclusion":"success"`,
				`"name":"Ship artifact","number":4,"status":"completed","conclusion":"cancelled"`, 1)
		}, nil, CIRerunRejected, "cancelled"},
		{"permission step vetoes even with timeout evidence", func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"name":"Post Cache FFmpeg","number":4,"status":"completed","conclusion":"success"`,
				`"name":"Auth gate","number":4,"status":"completed","conclusion":"action_required"`, 1)
		}, nil, CIRerunRejected, "permissions or configuration veto"},
		{"fast step failure", func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"completed_at":"2026-12-14T18:00:38Z"`, `"completed_at":"2026-12-14T17:50:45Z"`, 1)
		}, nil, CIRerunRejected, "under the 600s preparation deadline"},
		{"undeclared preparation step", func(f *rerunFixtures) {
			f.jobs = strings.ReplaceAll(f.jobs, `"name":"Prepare FFmpeg"`, `"name":"Install deps"`)
		}, nil, CIRerunRejected, "not a declared preparation step"},
		{"aggregate does not depend on the root", func(f *rerunFixtures) {
			content := strings.Replace(rerunWorkflowContent, "  ci-summary:\n    needs: [server-tests]", "  ci-summary:\n    needs: [browser-tests]", 1)
			f.contents = rerunContentsJSON(content)
		}, func(p *config.CIRerunPolicy) {
			p.WorkflowPins = []string{rerunPinForContent(t, strings.Replace(rerunWorkflowContent, "  ci-summary:\n    needs: [server-tests]", "  ci-summary:\n    needs: [browser-tests]", 1))}
		}, CIRerunRejected, "does not depend on the root"},
		{"environment deployment job", func(f *rerunFixtures) {
			content := rerunWorkflowContent + "  deploy-docs:\n    environment: production\n"
			f.contents = rerunContentsJSON(content)
		}, func(p *config.CIRerunPolicy) {
			p.WorkflowPins = []string{rerunPinForContent(t, rerunWorkflowContent+"  deploy-docs:\n    environment: production\n")}
		}, CIRerunRejected, "environment deployments"},
		{"unparseable workflow graph", func(f *rerunFixtures) {
			content := "name: CI\n"
			f.contents = rerunContentsJSON(content)
		}, func(p *config.CIRerunPolicy) {
			p.WorkflowPins = []string{rerunPinForContent(t, "name: CI\n")}
		}, CIRerunUnknown, "graph audit failed"},
		{"workflow content drifted", func(f *rerunFixtures) {
			f.contents = rerunContentsJSON(rerunWorkflowContent + "\n# drift\n")
		}, nil, CIRerunUnknown, "pinned identity"},
		{"multiple failed runs", func(f *rerunFixtures) {
			f.runs = `{"total_count":2,"workflow_runs":[{"id":1,"status":"completed","conclusion":"failure","head_sha":"` + rerunHead + `","path":".github/workflows/ci.yml","run_attempt":1},
				{"id":2,"status":"completed","conclusion":"failure","head_sha":"` + rerunHead + `","path":".github/workflows/other.yml","run_attempt":1}]}`
		}, nil, CIRerunUnknown, "multiple failed Actions runs"},
		{"no pinned marker on the failed step's lines", func(f *rerunFixtures) {
			f.log = `printf '%b\n' 'server-tests\tPrepare FFmpeg\tsome free-form log text mentioning timeout';`
		}, nil, CIRerunUnknown, "corroboration missing"},
		{"marker on a different step's lines", func(f *rerunFixtures) {
			f.log = fmt.Sprintf(`printf '%%b\n' 'server-tests\tSet up Java\t%s' 'server-tests\tPrepare FFmpeg\tplain output line';`, rerunMarker)
		}, nil, CIRerunUnknown, "corroboration missing"},
		{"marker under another job's same-named step", func(f *rerunFixtures) {
			f.log = fmt.Sprintf(`printf '%%b\n' 'browser-tests\tPrepare FFmpeg\t%s' 'server-tests\tPrepare FFmpeg\tplain output line';`, rerunMarker)
		}, nil, CIRerunUnknown, "corroboration missing"},
		{"marker only on unattributed lines", func(f *rerunFixtures) {
			f.log = fmt.Sprintf(`printf '%%b\n' 'server-tests\t%s\t%s';`, "UNKNOWN STEP", rerunMarker)
		}, nil, CIRerunUnknown, "gh lost step provenance"},
		{"corroboration read truncated", func(f *rerunFixtures) {
			f.log = `printf '%09000d' 0; printf '%b\n' 'server-tests\tPrepare FFmpeg\t` + rerunMarker + `';`
		}, nil, CIRerunUnknown, "truncated"},
		{"unpinned workflow path", func(f *rerunFixtures) {
			f.runs = strings.Replace(f.runs, ".github/workflows/ci.yml", ".github/workflows/other.yml", 1)
			f.runDetail = strings.Replace(f.runDetail, ".github/workflows/ci.yml", ".github/workflows/other.yml", 1)
		}, nil, CIRerunUnknown, "not pinned"},
		{"wrong marker set", func(f *rerunFixtures) {
			f.log = fmt.Sprintf(`printf '%%b\n' 'server-tests\tPrepare FFmpeg\t%s';`, rerunMarker)
		}, func(p *config.CIRerunPolicy) { p.TimeoutLogMarkers = []string{"a totally different phrase"} },
			CIRerunUnknown, "corroboration missing"},
		{"non-pull_request event", func(f *rerunFixtures) {
			f.runDetail = strings.Replace(f.runDetail, `"event":"pull_request"`, `"event":"push"`, 1)
		}, nil, CIRerunRejected, "not pull_request"},
		{"run branch mismatch", func(f *rerunFixtures) {
			f.runDetail = strings.Replace(f.runDetail, `"head_branch":"candidate"`, `"head_branch":"other"`, 1)
		}, nil, CIRerunUnknown, "does not match the candidate branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := rerunPolicy(t)
			if tc.policyMut != nil {
				tc.policyMut(policy)
			}
			client := rerunDefaultFixture(t, tc.mutate)
			result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(policy), rerunCandidate())
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if result.Decision != tc.want {
				t.Fatalf("want %v, got %v (%s)", tc.want, result.Decision, result.Detail)
			}
			if tc.wantIn != "" && !strings.Contains(result.Detail, tc.wantIn) {
				t.Fatalf("detail %q misses %q", result.Detail, tc.wantIn)
			}
			if result.Decision != CIRerunReplaySafe && result.Target.JobID != 0 && result.Decision == CIRerunReplaySafe {
				t.Fatal("non-replay-safe decision must not admit a job")
			}
		})
	}
}

func TestCIRerunEvaluateRedactsFailedCorroborationRead(t *testing.T) {
	const secret = "ghs_fixtureCorroborationSecret"
	t.Setenv("GH_TOKEN", secret)
	fakeLog := fmt.Sprintf(`printf 'gh: server error (HTTP 500) token=%s\n' >&2; exit 1`, secret)
	f := rerunDefaultFixtures()
	f.log = fakeLog
	client := rerunFixture(t, f)
	result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.Decision != CIRerunUnknown {
		t.Fatalf("failed corroboration read must fail closed, got %v (%s)", result.Decision, result.Detail)
	}
	if strings.Contains(result.Detail, secret) {
		t.Fatalf("corroboration diagnostic leaked the token: %q", result.Detail)
	}
}

func TestCIRerunEvaluateCandidateMismatchIsTypedError(t *testing.T) {
	client := rerunDefaultFixture(t, func(f *rerunFixtures) {
		f.pr = strings.Replace(f.pr, rerunHead, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1)
	})
	_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
	if err == nil || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("want typed mismatch error, got %v", err)
	}
}

func TestCIRerunEvaluateJobsEvidenceIntegrity(t *testing.T) {
	t.Run("duplicate job IDs are invalid evidence", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"id":300,"name":"ci-summary"`, fmt.Sprintf(`"id":%d,"name":"ci-summary"`, rerunRootJobID), 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "duplicate job ID") {
			t.Fatalf("want duplicate job ID error, got %v", err)
		}
	})
	t.Run("nonpositive job ID is invalid evidence", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"id":100,`, `"id":0,`, 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "invalid or duplicate job ID") {
			t.Fatalf("want invalid job ID error, got %v", err)
		}
	})
	t.Run("jobs total_count truncation fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"total_count":3`, `"total_count":9`, 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "more jobs than the evidence cap") {
			t.Fatalf("want evidence cap error, got %v", err)
		}
	})
	t.Run("run list truncation fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runs = strings.Replace(f.runs, `"total_count":1`, `"total_count":200`, 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "more workflow runs than the evidence cap") {
			t.Fatalf("want evidence cap error, got %v", err)
		}
	})
	t.Run("mismatched check-run ID fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.checks = strings.Replace(f.checks, `{"id":900002,"name":"server-tests"`, `{"id":999999,"name":"server-tests"`, 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "does not match the job's bound ID") {
			t.Fatalf("want binding mismatch error, got %v", err)
		}
	})
	t.Run("check-runs truncation fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.checks = strings.Replace(f.checks, `"total_count":3`, `"total_count":150`, 1)
		})
		_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err == nil || !strings.Contains(err.Error(), "more check-runs than the evidence cap") {
			t.Fatalf("want evidence cap error, got %v", err)
		}
	})
}

// TestCIRerunEvaluateGraphAuditRegression pins the yaml.Node audit: valid
// YAML variants parse (block-list needs included) while anchors, aliases,
// duplicate keys, unknown needs, display-name expressions, reusable workflow
// invocations, non-scalar job IDs and invalid YAML fail closed.
func TestCIRerunEvaluateGraphAuditRegression(t *testing.T) {
	blockNeeds := `name: CI
on: pull_request
jobs:
  server-tests:
    steps: []
  ci-summary:
    needs:
      - server-tests
`
	for _, tc := range []struct {
		name, content, want string
		wantDecision        CIRerunDecision
	}{
		{"block-list needs is supported", blockNeeds, "", CIRerunReplaySafe},
		{"anchors are rejected", `name: CI
jobs:
  a: &base
    steps: []
  b: *base
`, "yaml anchor", CIRerunUnknown},
		{"bare anchor is rejected", `name: CI
jobs:
  a: &base
    steps: []
`, "yaml anchor", CIRerunUnknown},
		{"duplicate job keys are rejected", `name: CI
jobs:
  a:
    steps: []
  a:
    steps: []
`, "duplicate key", CIRerunUnknown},
		{"unknown needs are rejected", `name: CI
jobs:
  a:
    steps: []
  b:
    needs: [ghost]
`, "unknown job", CIRerunUnknown},
		{"display-name expressions are rejected", `name: CI
jobs:
  a:
    name: Deploy ${{ github.ref }}
`, "display-name expressions", CIRerunUnknown},
		{"reusable workflow invocations are rejected", `name: CI
jobs:
  a:
    uses: ./.github/workflows/reusable.yml
`, "reusable workflows", CIRerunRejected},
		{"non-scalar job keys are rejected", `name: CI
jobs:
  ? [a, b]
  : {}
`, "unsupported mapping key", CIRerunUnknown},
		{"non-string job keys are rejected", `name: CI
jobs:
  1:
    steps: []
`, "unsupported mapping key", CIRerunUnknown},
		{"invalid YAML is rejected", "jobs: [::\n", "not valid YAML", CIRerunUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := rerunDefaultFixture(t, func(f *rerunFixtures) {
				f.contents = rerunContentsJSON(tc.content)
			})
			result, err := client.CIRerunEvaluate(t.Context(),
				rerunRepoWith(rerunPolicyForContent(t, tc.content)), rerunCandidate())
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if result.Decision != tc.wantDecision {
				t.Fatalf("want %v, got %v (%s)", tc.wantDecision, result.Decision, result.Detail)
			}
			if tc.want != "" && !strings.Contains(result.Detail, tc.want) {
				t.Fatalf("detail %q misses %q", result.Detail, tc.want)
			}
		})
	}
}

// TestCIRerunObserveUngated covers the pre-write readback and the
// post-uncertainty readback: unchanged, strictly-greater advanced, same
// attempt stopped, candidate changed, and unknown transport failures.
func TestCIRerunObserveUngated(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: rerunRootJobID, WorkflowPath: ".github/workflows/ci.yml", JobName: "server-tests"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch}
	t.Run("unchanged carries exact latest evidence", func(t *testing.T) {
		client := rerunDefaultFixture(t, nil)
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunUnchanged || obs.ExpectedAttempt != rerunAttempt {
			t.Fatalf("want unchanged at attempt %d, got %v (%s)", obs.ExpectedAttempt, obs.Status, obs.Detail)
		}
		found := false
		for _, job := range obs.Jobs {
			if job.JobID == rerunRootJobID {
				found = true
			}
		}
		if !found || len(obs.Checks) == 0 {
			t.Fatalf("readback lost exact job/check identities: %+v %+v", obs.Jobs, obs.Checks)
		}
	})
	t.Run("strictly greater attempt advances", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(2, "failure")
			// A rerun execution carries its own job IDs per attempt; the
			// newer attempt's evidence must show a fresh, distinct ID.
			f.jobs = strings.Replace(f.jobs, fmt.Sprintf(`"id":%d`, rerunRootJobID), `"id":424242`, 1)
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunAttemptAdvanced || obs.CurrentAttempt != 2 {
			t.Fatalf("want advanced at attempt 2, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("same-attempt state change stops, never adopts", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(rerunAttempt, "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunStopped {
			t.Fatalf("want stopped, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("same-attempt rerun-in-progress stops", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = strings.Replace(rerunRunJSON(rerunAttempt, "failure"), `"status":"completed"`, `"status":"in_progress"`, 1)
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunStopped {
			t.Fatalf("want stopped, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("lower or missing attempt is unknown", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(0, "failure")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown {
			t.Fatalf("want unknown, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("candidate changed on PR identity", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.pr = strings.Replace(f.pr, `"state":"open"`, `"state":"closed"`, 1)
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunCandidateChanged {
			t.Fatalf("want candidate changed, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("candidate changed on audited run identity", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = strings.Replace(rerunRunJSON(rerunAttempt, "failure"), rerunHead, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1)
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunCandidateChanged {
			t.Fatalf("want candidate changed, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("PR read failure is unknown, never mismatch", func(t *testing.T) {
		fakeGH(t, `case "$1 $2" in
  "run view") exit 31;;
  *) case "$4" in
       "repos/testorg/project/pulls/636") printf 'gh: server error (HTTP 502)\n' >&2; exit 1;;
       *) exit 31;;
     esac;;
esac
`)
		client := New(nil)
		client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown {
			t.Fatalf("transport failure must be unknown, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("audited run missing is unknown", func(t *testing.T) {
		fakeGH(t, `case "$1 $2 $4" in
  "api --hostname repos/testorg/project/pulls/636") printf '%s' '`+rerunPRJSON()+`';;
  "api --hostname repos/testorg/project/actions/runs/49352243310") printf 'gh: Not Found (HTTP 404)\n' >&2; exit 1;;
  *) exit 31;;
esac
`)
		client := New(nil)
		client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown {
			t.Fatalf("want unknown, got %v (%s)", obs.Status, obs.Detail)
		}
	})
}

// TestCIRerunJobOneShot covers the single POST contract: one attempt, no
// retries, typed outcomes with refusal reserved for proven permanent
// refusals, redacted diagnostics, and fresh policy validation at the call
// site. This is not a server-side CAS; freshness is the caller's Observe.
func TestCIRerunJobOneShot(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: rerunRootJobID, WorkflowPath: ".github/workflows/ci.yml"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: rerunPolicy(t)}
	endpoint := fmt.Sprintf("repos/testorg/project/actions/jobs/%d/rerun", rerunRootJobID)

	t.Run("accepted exactly once", func(t *testing.T) {
		counter := filepath.Join(t.TempDir(), "calls")
		t.Setenv("RETRY_COUNTER_FILE", counter)
		countingGH(t, counter, fmt.Sprintf(`if [ "$4" != %q ]; then exit 31; fi
exit 0
`, endpoint))
		client := New(nil)
		client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
		outcome, err := client.CIRerunJob(t.Context(), repo, target)
		if err != nil {
			t.Fatalf("rerun job: %v", err)
		}
		if outcome.Status != CIRerunWriteStarted {
			t.Fatalf("want started, got %v (%s)", outcome.Status, outcome.Detail)
		}
		if calls := callCount(t, counter); calls != 1 {
			t.Fatalf("exactly one POST expected, got %d", calls)
		}
	})

	for _, tc := range []struct {
		name, stderr, exit string
		want               CIRerunWriteStatus
		wantIn             string
	}{
		{"explicit permission refusal", "gh: Resource not accessible by integration (HTTP 403)\nAuthorization: Bearer ghs_FixtureSecret\n", "1", CIRerunWriteRefused, "explicit permission refusal"},
		{"conflict: run in progress", "gh: Cannot rerun while the run is in progress (HTTP 409)\n", "1", CIRerunWriteConflict, "HTTP 409"},
		{"stale job id", "gh: Not Found (HTTP 404)\n", "1", CIRerunWriteRefused, "stale or missing"},
		{"server 503 is uncertain, not refused", "gh: server error (HTTP 503)\n", "1", CIRerunWriteUncertain, "HTTP 503"},
		{"client-closed 499 is uncertain", "gh: Client closed request (HTTP 499)\n", "1", CIRerunWriteUncertain, "HTTP 499"},
		{"connection reset with no status is uncertain", "gh: Post \"https://api.github.com/repos/testorg/project/actions/jobs/151876383478/rerun\": connection reset by peer\n", "1", CIRerunWriteUncertain, "connection reset"},
		{"unexpected EOF is uncertain", "gh: unexpected EOF\n", "1", CIRerunWriteUncertain, "EOF"},
		{"rate limit 429 is bounded unknown", "gh: API rate limit exceeded (HTTP 429)\n", "1", CIRerunWriteUncertain, "HTTP 429"},
		{"request timeout 408 is bounded unknown", "gh: Request timeout (HTTP 408)\n", "1", CIRerunWriteUncertain, "HTTP 408"},
		{"generic unsupported 4xx is bounded unknown", "gh: Unprocessable Entity (HTTP 422)\n", "1", CIRerunWriteUncertain, "HTTP 422"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("RETRY_COUNTER_FILE", counter)
			countingGH(t, counter, fmt.Sprintf(`if [ "$4" != %q ]; then exit 31; fi
printf '%%b' '%s' >&2
exit %s
`, endpoint, strings.ReplaceAll(strings.ReplaceAll(tc.stderr, "'", "'\\''"), "\n", "\\n"), tc.exit))
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			outcome, err := client.CIRerunJob(t.Context(), repo, target)
			if err != nil {
				t.Fatalf("rerun job: %v", err)
			}
			if outcome.Status != tc.want {
				t.Fatalf("want %v, got %v (%s)", tc.want, outcome.Status, outcome.Detail)
			}
			if !strings.Contains(outcome.Detail, tc.wantIn) {
				t.Fatalf("detail %q misses %q", outcome.Detail, tc.wantIn)
			}
			if strings.Contains(outcome.Detail, "ghs_FixtureSecret") {
				t.Fatalf("diagnostic leaked the token: %q", outcome.Detail)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("the write must never retry, got %d calls", calls)
			}
		})
	}

	t.Run("cancelled transport is uncertain", func(t *testing.T) {
		counter := filepath.Join(t.TempDir(), "calls")
		t.Setenv("RETRY_COUNTER_FILE", counter)
		countingGH(t, counter, fmt.Sprintf(`if [ "$4" != %q ]; then exit 31; fi
sleep 30
`, endpoint))
		client := New(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		outcome, err := client.CIRerunJob(ctx, repo, target)
		if err != nil {
			t.Fatalf("rerun job: %v", err)
		}
		if outcome.Status != CIRerunWriteUncertain {
			t.Fatalf("want uncertain, got %v (%s)", outcome.Status, outcome.Detail)
		}
	})

	t.Run("stale policy fails closed before any request", func(t *testing.T) {
		counter := filepath.Join(t.TempDir(), "calls")
		t.Setenv("RETRY_COUNTER_FILE", counter)
		countingGH(t, counter, "exit 0\n")
		if err := os.WriteFile(counter, []byte("0"), 0600); err != nil {
			t.Fatal(err)
		}
		client := New(nil)
		for _, stale := range []config.Repo{
			{Repo: rerunRepo, BaseBranch: rerunBaseBranch},
			{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: &config.CIRerunPolicy{}},
		} {
			if _, err := client.CIRerunJob(t.Context(), stale, target); err == nil {
				t.Fatal("unconfigured policy must refuse the write locally")
			}
		}
		unpinned := target
		unpinned.WorkflowPath = ".github/workflows/other.yml"
		if _, err := client.CIRerunJob(t.Context(), repo, unpinned); err == nil {
			t.Fatal("unpinned workflow must refuse the write locally")
		}
		if calls := callCount(t, counter); calls != 0 {
			t.Fatalf("fail-closed validation did %d calls, want 0", calls)
		}
	})

	t.Run("invalid target is rejected locally", func(t *testing.T) {
		client := New(nil)
		if _, err := client.CIRerunJob(t.Context(), repo, CIRerunTarget{JobID: 0, Attempt: 1, WorkflowPath: ".github/workflows/ci.yml"}); err == nil {
			t.Fatal("invalid target must be rejected without any gh call")
		}
	})
}

func TestCIRerunCandidateValidation(t *testing.T) {
	good := rerunCandidate()
	if !good.Valid() {
		t.Fatal("valid candidate rejected")
	}
	for _, bad := range []CIRerunCandidate{
		{Branch: rerunBranch, Head: rerunHead, BaseBranch: rerunBaseBranch},
		{PRNumber: 636, Head: rerunHead, BaseBranch: rerunBaseBranch},
		{PRNumber: 636, Branch: rerunBranch, BaseBranch: rerunBaseBranch},
		{PRNumber: 636, Branch: rerunBranch, Head: rerunHead},
		{PRNumber: 636, Branch: rerunBranch, Head: "short", BaseBranch: rerunBaseBranch},
	} {
		if bad.Valid() {
			t.Fatalf("invalid candidate accepted: %+v", bad)
		}
	}
}

// TestCIRerunEvaluateTiesRunToExactPR covers the same-head ambiguity closure:
// the documented commit→pulls endpoint must associate the candidate head with
// exactly the candidate PR; zero, several or a different PR fail closed as a
// typed mismatch, never as adoption.
func TestCIRerunEvaluateTiesRunToExactPR(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pulls string
		want  string
	}{
		{"no PR is associated with the head", "[]", "no pull request is associated"},
		{"several PRs share the head", rerunPullsJSON(636, 700), "ambiguous"},
		{"the head belongs to another PR", rerunPullsJSON(700), "not #636"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := rerunDefaultFixture(t, func(f *rerunFixtures) { f.pulls = tc.pulls })
			_, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
			var mismatch *rerunMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("want typed mismatch, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("mismatch %q misses %q", err.Error(), tc.want)
			}
		})
	}
}

// TestCIRerunEvaluateForkRunsFailClosed rejects a run whose head repository
// is not the candidate repository: fork provenance cannot serve the
// same-repo candidate identity.
func TestCIRerunEvaluateForkRunsFailClosed(t *testing.T) {
	client := rerunDefaultFixture(t, func(f *rerunFixtures) {
		f.runDetail = strings.Replace(rerunRunJSON(rerunAttempt, "failure"),
			`"head_repository":{"full_name":"testorg/project"}`,
			`"head_repository":{"full_name":"other/fork"}`, 1)
	})
	result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "fork run provenance") {
		t.Fatalf("want unknown fork-provenance refusal, got %v (%s)", result.Decision, result.Detail)
	}
}

// TestCIRerunEvaluateExecutedWorkflowBytes reproduces the merge-ref defect:
// a pull_request run executes the workflow file from refs/pull/N/merge, so a
// pin over the candidate HEAD alone proves nothing about the executed bytes.
// Divergent base content, base history after the run and a missing run
// timestamp must all fail closed.
func TestCIRerunEvaluateExecutedWorkflowBytes(t *testing.T) {
	t.Run("divergent base content fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.baseContents = rerunContentsJSON(rerunWorkflowContent + "\n# deployed variant\n")
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "base-branch workflow identity") {
			t.Fatalf("want unknown base-identity refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("base commit touching the workflow after the run fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.baseCommits = `[{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]`
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "no longer bounded by the pin") {
			t.Fatalf("want unknown merge-ref refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("missing run timestamp fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = strings.Replace(rerunRunJSON(rerunAttempt, "failure"), `"created_at":"2026-12-14T17:49:00Z",`, "", 1)
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "creation timestamp") {
			t.Fatalf("want unknown timestamp refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
}

// TestCIRerunObserveRequiresOriginalFailedJob covers the final-observe
// closure: the exact original failed job must still be positively present in
// the latest attempt; its absence is missing evidence, never adoption.
func TestCIRerunObserveRequiresOriginalFailedJob(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: 999999, WorkflowPath: ".github/workflows/ci.yml"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch}
	client := rerunDefaultFixture(t, nil)
	obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if obs.Status != CIRerunObserveUnknown || !strings.Contains(obs.Detail, "original failed job 999999 is absent") {
		t.Fatalf("want unknown absent-root refusal, got %v (%s)", obs.Status, obs.Detail)
	}
}

// TestCIRerunCommitsListArrayContract pins the live-verified List-commits
// contract: a BARE JSON ARRAY, per_page=1, any row is a veto, and a null or
// malformed body is missing evidence, never a pass.
func TestCIRerunCommitsListArrayContract(t *testing.T) {
	t.Run("one base commit row vetoes", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.baseCommits = `[{"sha":"cccccccccccccccccccccccccccccccccccccccc"}]`
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "no longer bounded by the pin") {
			t.Fatalf("want unknown base-commit veto, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("null body fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) { f.baseCommits = `null` })
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "decode base-branch history") {
			t.Fatalf("want unknown null-body refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("malformed body fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) { f.baseCommits = `{"total_count":0,"commits":[]}` })
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "decode base-branch history") {
			t.Fatalf("want unknown envelope refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("the commits read is bounded at per_page=1", func(t *testing.T) {
		record := filepath.Join(t.TempDir(), "queries")
		t.Setenv("RERUN_RECORD_FILE", record)
		fakeGH(t, fmt.Sprintf(`case "$1 $2" in
  "run view")
    if [ "$3" != "%d" ]; then exit 31; fi
    %s
    exit 0;;
  *)
    case "$4" in
      "repos/testorg/project/pulls/636") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs?head_sha="*) printf '%%s' '%s';;
      "repos/testorg/project/actions/runs/%d") printf '%%s' '%s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=refs%%2Fpull%%2F636%%2Fmerge") printf '%%s' '%s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref="*) printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/pulls") printf '%%s' '%s';;
      "repos/testorg/project/commits?sha="*)
        printf '%%s\n' "$4" >> "%s"
        printf '%%s' '[]';;
      "repos/testorg/project/actions/runs/%d/attempts/"*"jobs?per_page=100") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/check-runs?per_page=100") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/status") printf '%%s' '%s';;
      *) exit 31;;
    esac;;
esac
`, rerunRunID, rerunDefaultFixtures().log, rerunDefaultFixtures().pr, rerunDefaultFixtures().runs,
			rerunRunID, rerunDefaultFixtures().runDetail, rerunDefaultFixtures().contents,
			rerunDefaultFixtures().contents, rerunHead, rerunDefaultFixtures().pulls,
			record, rerunRunID, rerunDefaultFixtures().jobs, rerunHead, rerunDefaultFixtures().checks,
			rerunHead, rerunDefaultFixtures().legacy))
		client := New(nil)
		client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunReplaySafe {
			t.Fatalf("want replay-safe, got %v (%s)", result.Decision, result.Detail)
		}
		recorded, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("read recorded query: %v", err)
		}
		q := strings.TrimSpace(string(recorded))
		if !strings.HasSuffix(q, "&per_page=1") {
			t.Fatalf("commits read is not bounded at per_page=1: %q", q)
		}
		if !strings.Contains(q, "since=2026-12-14T17%3A49%3A00Z") || !strings.Contains(q, "sha=main") {
			t.Fatalf("commits query lost the escaped since/base parameters: %q", q)
		}
	})
}

// TestCIRerunEvaluateMergeRefBound covers the additional validated bound: the
// CURRENT merge resolution must also carry the pinned bytes, and a missing or
// divergent merge ref fails closed.
func TestCIRerunEvaluateMergeRefBound(t *testing.T) {
	t.Run("divergent merge resolution fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.mergeContents = rerunContentsJSON(rerunWorkflowContent + "\n# other variant\n")
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "merge-ref workflow identity") {
			t.Fatalf("want unknown merge-ref refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
	t.Run("missing merge ref fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.mergeContents = "absent" // fixture serves no merge-ref route
		})
		result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(rerunPolicy(t)), rerunCandidate())
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if result.Decision != CIRerunUnknown || !strings.Contains(result.Detail, "merge-ref workflow identity") {
			t.Fatalf("want unknown merge-ref refusal, got %v (%s)", result.Decision, result.Detail)
		}
	})
}

// TestCIRerunObserveAttemptAwareJobEvidence covers the rerun-attempt job
// semantics: rerun executions carry their own job IDs, so the unchanged
// original attempt must still show the pinned failed job ID and failure,
// while a newer attempt is matched by the unique audited job name with its
// own fresh positive IDs.
func TestCIRerunObserveAttemptAwareJobEvidence(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: rerunRootJobID, JobName: "server-tests", WorkflowPath: ".github/workflows/ci.yml"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch}
	rerunAttemptJobs := func(rootID int, rootName, rootConclusion string) string {
		return fmt.Sprintf(`{"total_count":1,"jobs":[{"id":%d,"name":%q,"status":"completed","conclusion":%q,"check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900002"}]}`,
			rootID, rootName, rootConclusion)
	}
	t.Run("unchanged attempt keeps pinned failed job ID and failure", func(t *testing.T) {
		client := rerunDefaultFixture(t, nil)
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunUnchanged {
			t.Fatalf("want unchanged, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("unchanged attempt with green root fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.jobs = rerunAttemptJobs(rerunRootJobID, "server-tests", "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown || !strings.Contains(obs.Detail, "no longer failed") {
			t.Fatalf("want unknown not-failed refusal, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("newer attempt matches the audited job name with fresh IDs", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(2, "failure")
			f.jobs = rerunAttemptJobs(424242, "server-tests", "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunAttemptAdvanced {
			t.Fatalf("want advanced, got %v (%s)", obs.Status, obs.Detail)
		}
		if len(obs.Jobs) != 1 || obs.Jobs[0].JobID != 424242 || obs.Jobs[0].Name != "server-tests" {
			t.Fatalf("want fresh positively identified job evidence, got %+v", obs.Jobs)
		}
	})
	t.Run("newer attempt reusing the original failed job ID fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(2, "failure")
			f.jobs = rerunAttemptJobs(rerunRootJobID, "server-tests", "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown || !strings.Contains(obs.Detail, "positively identified") {
			t.Fatalf("want unknown reused-job-ID refusal, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("newer attempt without the audited job name fails closed", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(2, "failure")
			f.jobs = rerunAttemptJobs(424242, "renamed-job", "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunObserveUnknown || !strings.Contains(obs.Detail, "positively identified") {
			t.Fatalf("want unknown missing-root refusal, got %v (%s)", obs.Status, obs.Detail)
		}
	})
}

// TestCIRerunGraphAuditsStepUses covers the transitive-execution bound: only
// actions pinned to a full-length commit SHA are auditable; tag, branch and
// local references are mutable execution outside the workflow pin.
func TestCIRerunGraphAuditsStepUses(t *testing.T) {
	base := `name: CI
jobs:
  server-tests:
    steps:
      - name: Checkout
%s
      - name: Prepare FFmpeg
        run: ./prepare.sh
  ci-summary:
    needs: [server-tests]
    steps: []
`
	sha := "08c6903cd8c0fde910a37f88322edcfb5dd909a8"
	for _, tc := range []struct {
		name   string
		use    string
		reject bool
	}{
		{"hash-pinned action is admitted", "        uses: actions/checkout@" + sha, false},
		{"tag-pinned action is rejected", "        uses: actions/checkout@v4", true},
		{"branch-pinned action is rejected", "        uses: actions/checkout@main", true},
		{"local composite action is rejected", "        uses: ./.github/actions/setup", true},
		{"expression uses are rejected", "        uses: ${{ matrix.action }}@" + sha, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := fmt.Sprintf(base, tc.use)
			pin := rerunPinForContent(t, content)
			client := rerunDefaultFixture(t, func(f *rerunFixtures) {
				f.contents = rerunContentsJSON(content)
				f.baseContents = f.contents
				f.mergeContents = f.contents
			})
			policy := rerunPolicy(t)
			policy.WorkflowPins = []string{pin}
			result, err := client.CIRerunEvaluate(t.Context(), rerunRepoWith(policy), rerunCandidate())
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if tc.reject && (result.Decision != CIRerunRejected || !strings.Contains(result.Detail, "not pinned to a full commit SHA")) {
				t.Fatalf("want rejected unpinned-uses refusal, got %v (%s)", result.Decision, result.Detail)
			}
			if !tc.reject && result.Decision != CIRerunReplaySafe {
				t.Fatalf("want replay-safe, got %v (%s)", result.Decision, result.Detail)
			}
		})
	}
}

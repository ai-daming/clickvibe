package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// The fixtures replay the #636 shape: a preparation step ("Prepare FFmpeg")
// times out at the runner deadline, downstream test steps are skipped, a
// parallel browser job stays green in another workflow, and the aggregate job
// reports the skipped upstream work as its own failure. The actual low-level
// command cause stays unknown by design: only the pinned runner-timeout
// marker in the bounded failed-step read corroborates the deadline.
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

func rerunPolicy(t *testing.T) *config.CIRerunPolicy {
	t.Helper()
	return &config.CIRerunPolicy{
		Enabled:            true,
		WorkflowPins:       []string{rerunPin(t)},
		PreparationSteps:   []string{"Prepare FFmpeg"},
		TestSteps:          []string{"Run server tests"},
		AggregateJobs:      []string{"ci-summary"},
		TimeoutLogMarkers:  []string{rerunMarker},
		PrepTimeoutSeconds: 600,
		Attestation:        "root job and its dependents are scheduling-only; scripts, actions and transitive execution publish and deploy nothing",
	}
}

func rerunPin(t *testing.T) string {
	t.Helper()
	sum := sha256.Sum256([]byte(rerunWorkflowContent))
	return ".github/workflows/ci.yml@sha256:" + hex.EncodeToString(sum[:])
}

const rerunWorkflowContent = "name: CI\non: pull_request\njobs:\n  browser-tests: {}\n"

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

func rerunJobsJSON(rootStepConclusion, secondRootJob string) string {
	jobs := fmt.Sprintf(`{"total_count":3,"jobs":[
		{"id":100,"name":"browser-tests","status":"completed","conclusion":"success",
		 "steps":[{"name":"Prepare FFmpeg","number":1,"status":"completed","conclusion":"success",
		           "started_at":"2026-12-14T17:40:00Z","completed_at":"2026-12-14T17:40:14Z"}]},
		{"id":%d,"name":"server-tests","status":"completed","conclusion":"failure",
		 "steps":[{"name":"Set up Java","number":1,"status":"completed","conclusion":"success",
		           "started_at":"2026-12-14T17:49:00Z","completed_at":"2026-12-14T17:50:30Z"},
		          {"name":"Prepare FFmpeg","number":2,"status":"completed","conclusion":%q,
		           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"},
		          {"name":"Run server tests","number":3,"status":"completed","conclusion":"skipped",
		           "started_at":null,"completed_at":null}]},
		{"id":300,"name":"ci-summary","status":"completed","conclusion":"failure",
		 "steps":[{"name":"Collect results","number":1,"status":"completed","conclusion":"failure",
		           "started_at":"2026-12-14T18:00:40Z","completed_at":"2026-12-14T18:00:41Z"}]}]}`,
		rerunRootJobID, rootStepConclusion)
	if secondRootJob != "" {
		jobs = fmt.Sprintf(`{"total_count":4,"jobs":[{"id":100,"name":"browser-tests","status":"completed","conclusion":"success"},
			{"id":%d,"name":"server-tests","status":"completed","conclusion":"failure",
			 "steps":[{"name":"Prepare FFmpeg","number":1,"status":"completed","conclusion":%q,
			           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"}]},
			{"id":400,"name":%q,"status":"completed","conclusion":"failure",
			 "steps":[{"name":"Also broken","number":1,"status":"completed","conclusion":"failure",
			           "started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"}]},
			{"id":300,"name":"ci-summary","status":"completed","conclusion":"failure"}]}`,
			rerunRootJobID, rootStepConclusion, secondRootJob)
	}
	return strings.ReplaceAll(jobs, "\n", " ")
}

func rerunChecksJSON(foreignSuite bool) string {
	suite := rerunSuite
	if foreignSuite {
		suite = 888
	}
	return fmt.Sprintf(`{"total_count":3,"check_runs":[
		{"name":"browser-tests","conclusion":"success","check_suite":{"id":%d}},
		{"name":"server-tests","conclusion":"failure","check_suite":{"id":%d}},
		{"name":"ci-summary","conclusion":"failure","check_suite":{"id":%d}}]}`,
		suite, suite, suite)
}

func rerunContentsJSON() string {
	encoded := base64.StdEncoding.EncodeToString([]byte(rerunWorkflowContent))
	return fmt.Sprintf(`{"path":".github/workflows/ci.yml","encoding":"base64","content":%q}`, encoded)
}

// rerunFixture installs one isolated fake gh serving the given evidence.
func rerunFixture(t *testing.T, pr, runs, contents, jobs, checks, log, detail string) *Client {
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
      "repos/testorg/project/actions/runs?head_sha=%s&per_page=20") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs/%d") printf '%%s' '%s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=%s") printf '%%s' '%s';;
      "repos/testorg/project/actions/runs/%d/attempts/%d/jobs?per_page=64") printf '%%s' '%s';;
      "repos/testorg/project/commits/%s/check-runs?per_page=128") printf '%%s' '%s';;
      *) exit 31;;
    esac;;
esac
`, rerunRunID, log, pr, rerunHead, runs, rerunRunID, detail, rerunHead, contents, rerunRunID, rerunAttempt, jobs, rerunHead, checks))
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client
}

func rerunDefaultFixture(t *testing.T, mutate func(*rerunFixtures)) *Client {
	t.Helper()
	f := rerunFixtures{
		pr: rerunPRJSON(), runs: rerunRunsJSON("failure"), contents: rerunContentsJSON(),
		jobs: rerunJobsJSON("failure", ""), checks: rerunChecksJSON(false),
		log:       `printf '%s\n' '2026-12-14T18:00:38.0000000Z ` + rerunMarker + `';`,
		runDetail: rerunRunJSON(rerunAttempt, "failure"),
	}
	if mutate != nil {
		mutate(&f)
	}
	return rerunFixture(t, f.pr, f.runs, f.contents, f.jobs, f.checks, f.log, f.runDetail)
}

func rerunRunJSON(attempt int, conclusion string) string {
	return fmt.Sprintf(`{"id":%d,"run_attempt":%d,"status":"completed","conclusion":%q,"head_sha":%q,"path":".github/workflows/ci.yml","check_suite_id":%d}`,
		rerunRunID, attempt, conclusion, rerunHead, rerunSuite)
}

type rerunFixtures struct {
	pr, runs, contents, jobs, checks, log, runDetail string
}

// TestCIRerunEvaluateReplays636PreparationTimeout reproduces the #636 shape
// at the adapter boundary: exactly one preparation root, skipped tests, a
// green browser workflow, an aggregate red, and pinned-marker corroboration.
func TestCIRerunEvaluateReplays636PreparationTimeout(t *testing.T) {
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: rerunPolicy(t)}
	client := rerunDefaultFixture(t, nil)
	result, err := client.CIRerunEvaluate(t.Context(), repo, rerunCandidate())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.Decision != CIRerunReplaySafe {
		t.Fatalf("want replay-safe, got %v (%s)", result.Decision, result.Detail)
	}
	if result.Target.RunID != rerunRunID || result.Target.JobID != rerunRootJobID ||
		result.Target.Attempt != rerunAttempt || result.Target.WorkflowPath != ".github/workflows/ci.yml" ||
		result.Target.JobName != "server-tests" {
		t.Fatalf("wrong admitted target: %+v", result.Target)
	}
	if !strings.Contains(result.Target.Cause, "Prepare FFmpeg") || len(result.Target.Cause) > 300 {
		t.Fatalf("bad bounded cause: %q", result.Target.Cause)
	}
	if len(result.Checks) != 2 {
		t.Fatalf("want exactly the failed check identities, got %+v", result.Checks)
	}
	for _, ck := range result.Checks {
		if ck.CheckSuite != rerunSuite {
			t.Fatalf("check identity lost its suite: %+v", ck)
		}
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
		{"real test step failed in the aggregate", func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"name":"Collect results","number":1,"status":"completed","conclusion":"failure"`,
				`"name":"Run server tests","number":1,"status":"completed","conclusion":"failure"`, 1)
		}, nil, CIRerunRejected, "declared test step"},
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
		{"fast step failure", func(f *rerunFixtures) {
			f.jobs = strings.Replace(f.jobs, `"completed_at":"2026-12-14T18:00:38Z"`, `"completed_at":"2026-12-14T17:50:45Z"`, 1)
		}, nil, CIRerunRejected, "under the 600s preparation deadline"},
		{"undeclared preparation step", func(f *rerunFixtures) {
			f.jobs = strings.ReplaceAll(f.jobs, `"name":"Prepare FFmpeg"`, `"name":"Install deps"`)
		}, nil, CIRerunRejected, "not a declared preparation step"},
		{"workflow content drifted", func(f *rerunFixtures) {
			f.contents = strings.Replace(f.contents, base64.StdEncoding.EncodeToString([]byte(rerunWorkflowContent)),
				base64.StdEncoding.EncodeToString([]byte(rerunWorkflowContent+"\n# drift\n")), 1)
		}, nil, CIRerunUnknown, "pinned identity"},
		{"multiple failed runs", func(f *rerunFixtures) {
			f.runs = `{"total_count":2,"workflow_runs":[{"id":1,"status":"completed","conclusion":"failure","head_sha":"` + rerunHead + `","path":".github/workflows/ci.yml","run_attempt":1},
				{"id":2,"status":"completed","conclusion":"failure","head_sha":"` + rerunHead + `","path":".github/workflows/other.yml","run_attempt":1}]}`
		}, nil, CIRerunUnknown, "multiple failed Actions runs"},
		{"no pinned marker in log", func(f *rerunFixtures) {
			f.log = "some free-form log text mentioning timeout and infrastructure\n"
		}, nil, CIRerunUnknown, "corroboration missing"},
		{"corroboration read truncated", func(f *rerunFixtures) {
			f.log = `printf '%09000d' 0; printf '\n` + rerunMarker + `\n';`
		}, nil, CIRerunUnknown, "truncated"},
		{"unpinned workflow path", func(f *rerunFixtures) {
			f.runs = strings.Replace(f.runs, ".github/workflows/ci.yml", ".github/workflows/other.yml", 1)
			f.runDetail = strings.Replace(rerunRunJSON(rerunAttempt, "failure"), ".github/workflows/ci.yml", ".github/workflows/other.yml", 1)
		}, nil, CIRerunUnknown, "not pinned"},
		{"wrong marker set", func(f *rerunFixtures) {
			f.log = "2026-12-14 " + rerunMarker + "\n"
		}, func(p *config.CIRerunPolicy) { p.TimeoutLogMarkers = []string{"a totally different phrase"} },
			CIRerunUnknown, "corroboration missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := rerunPolicy(t)
			if tc.policyMut != nil {
				tc.policyMut(policy)
			}
			client := rerunDefaultFixture(t, tc.mutate)
			result, err := client.CIRerunEvaluate(t.Context(),
				config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: policy}, rerunCandidate())
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if result.Decision != tc.want {
				t.Fatalf("want %v, got %v (%s)", tc.want, result.Decision, result.Detail)
			}
			if !strings.Contains(result.Detail, tc.wantIn) {
				t.Fatalf("detail %q misses %q", result.Detail, tc.wantIn)
			}
		})
	}
}

func TestCIRerunEvaluateRedactsFailedCorroborationRead(t *testing.T) {
	const secret = "ghs_fixtureCorroborationSecret"
	t.Setenv("GH_TOKEN", secret)
	fakeLog := fmt.Sprintf(`printf 'gh: server error (HTTP 500) token=%s\n' >&2; exit 1`, secret)
	client := rerunFixture(t, rerunPRJSON(), rerunRunsJSON("failure"), rerunContentsJSON(),
		rerunJobsJSON("failure", ""), rerunChecksJSON(false), fakeLog, rerunRunJSON(rerunAttempt, "failure"))
	result, err := client.CIRerunEvaluate(t.Context(),
		config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: rerunPolicy(t)}, rerunCandidate())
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

func TestCIRerunEvaluateCandidateMismatchIsError(t *testing.T) {
	client := rerunDefaultFixture(t, func(f *rerunFixtures) {
		f.pr = strings.Replace(f.pr, rerunHead, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1)
	})
	_, err := client.CIRerunEvaluate(t.Context(),
		config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch, CIRerun: rerunPolicy(t)}, rerunCandidate())
	if err == nil || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("want typed mismatch error, got %v", err)
	}
}

// TestCIRerunObserveUngated covers the pre-write readback and the
// post-uncertainty readback: unchanged, advanced, candidate changed.
func TestCIRerunObserveUngated(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: rerunRootJobID, WorkflowPath: ".github/workflows/ci.yml"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch}
	t.Run("unchanged", func(t *testing.T) {
		client := rerunDefaultFixture(t, nil)
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunUnchanged {
			t.Fatalf("want unchanged, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("attempt advanced", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(2, "failure")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunAttemptAdvanced || obs.CurrentAttempt != 2 {
			t.Fatalf("want advanced at attempt 2, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("run left the audited failure", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {
			f.runDetail = rerunRunJSON(rerunAttempt, "success")
		})
		obs, err := client.CIRerunObserve(t.Context(), repo, rerunCandidate(), target)
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		if obs.Status != CIRerunAttemptAdvanced {
			t.Fatalf("want advanced, got %v (%s)", obs.Status, obs.Detail)
		}
	})
	t.Run("candidate changed", func(t *testing.T) {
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
	t.Run("audited run missing", func(t *testing.T) {
		client := rerunDefaultFixture(t, func(f *rerunFixtures) {})
		fakeGH(t, `case "$1 $2 $4" in
  "api --hostname repos/testorg/project/pulls/636") printf '%s' '`+rerunPRJSON()+`';;
  "api --hostname repos/testorg/project/actions/runs/49352243310") printf 'gh: Not Found (HTTP 404)\n' >&2; exit 1;;
  *) exit 31;;
esac
`)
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
// retries, typed outcomes, redacted diagnostics.
func TestCIRerunJobOneShot(t *testing.T) {
	target := CIRerunTarget{RunID: rerunRunID, Attempt: rerunAttempt, JobID: rerunRootJobID, WorkflowPath: ".github/workflows/ci.yml"}
	repo := config.Repo{Repo: rerunRepo, BaseBranch: rerunBaseBranch}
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
		{"untyped server refusal", "gh: server error (HTTP 503)\n", "1", CIRerunWriteRefused, "HTTP 503"},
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
			var diag strings.Builder
			client.OnDiagnostic = func(context.Context, Diagnostic) { diag.WriteString("reported") }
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

	t.Run("invalid target is rejected locally", func(t *testing.T) {
		client := New(nil)
		if _, err := client.CIRerunJob(t.Context(), repo, CIRerunTarget{JobID: 0}); err == nil {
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

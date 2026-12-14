package github

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

func TestCheckGateUnstableFallbackAndTerminalEvidence(t *testing.T) {
	failed := merge.CheckEvidence{Name: "Browser integration", Status: "COMPLETED", Conclusion: "FAILURE"}
	running := merge.CheckEvidence{Name: "Server and pinned DSH", Status: "IN_PROGRESS"}
	passed := merge.CheckEvidence{Name: "Pinned DSH", Status: "COMPLETED", Conclusion: "SUCCESS"}
	for _, tc := range []struct {
		name        string
		mergeStatus string
		noChecks    bool
		rollup      []merge.CheckEvidence
		green       bool
		pending     bool
	}{
		{
			name: "mixed failure and running stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{failed, running}, pending: true,
		},
		{
			name: "mixed failure and running in either order stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{running, failed}, pending: true,
		},
		{
			name: "terminal aggregate failure is not pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{failed, passed},
		},
		{
			name: "completed evidence without conclusion is terminal", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{{Status: "COMPLETED"}},
		},
		{
			name: "optional failure on clean gate stays green", mergeStatus: "CLEAN", noChecks: true,
			rollup: []merge.CheckEvidence{failed}, green: true,
		},
		{
			name: "unstable with missing rollup stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			pending: true,
		},
		{
			name: "unstable with unnamed empty rollup entry stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{{Name: "not-yet-reported"}}, pending: true,
		},
		{
			name: "unstable with unknown check status stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{{Name: "future-state", Status: "SOMETHING_NEW"}}, pending: true,
		},
		{
			name: "unstable with failure and indeterminate entry stays pending", mergeStatus: "UNSTABLE", noChecks: true,
			rollup: []merge.CheckEvidence{failed, {Name: "missing-state"}}, pending: true,
		},
		{
			name: "required contexts blocked are pending", mergeStatus: "BLOCKED", noChecks: true, pending: true,
		},
		{
			name: "required contexts unknown are pending", mergeStatus: "UNKNOWN", noChecks: true, pending: true,
		},
		{
			name: "required contexts behind are pending", mergeStatus: "BEHIND", noChecks: true, pending: true,
		},
		{
			name: "no required contexts on clean gate is green", mergeStatus: "CLEAN", noChecks: true, green: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, failures, err := checkGateWithFailures(tc.mergeStatus, nil, tc.noChecks, tc.rollup)
			if err != nil {
				t.Fatal(err)
			}
			if green != tc.green || pending != tc.pending {
				t.Fatalf("green=%v pending=%v, want green=%v pending=%v", green, pending, tc.green, tc.pending)
			}
			if failures != nil {
				t.Fatalf("optional rollup failures must not become required failures: %+v", failures)
			}
		})
	}
}

func TestCheckGateUnstablePendingStateVariants(t *testing.T) {
	failed := merge.CheckEvidence{Name: "Browser integration", Status: "COMPLETED", Conclusion: "FAILURE"}
	for _, tc := range []struct {
		name  string
		other merge.CheckEvidence
	}{
		{"queued status", merge.CheckEvidence{Name: "other", Status: "QUEUED"}},
		{"in progress status", merge.CheckEvidence{Name: "other", Status: "IN_PROGRESS"}},
		{"waiting status", merge.CheckEvidence{Name: "other", Status: "WAITING"}},
		{"pending status", merge.CheckEvidence{Name: "other", Status: "PENDING"}},
		{"requested status", merge.CheckEvidence{Name: "other", Status: "REQUESTED"}},
		{"lowercase in progress status", merge.CheckEvidence{Name: "other", Status: "in_progress"}},
		{"pending context state", merge.CheckEvidence{Context: "other", State: "PENDING"}},
		{"expected context state", merge.CheckEvidence{Context: "other", State: "EXPECTED"}},
		{"lowercase pending state", merge.CheckEvidence{Context: "other", State: "pending"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, failures, err := checkGateWithFailures("UNSTABLE", nil, true,
				[]merge.CheckEvidence{failed, tc.other})
			if err != nil || green || !pending || failures != nil {
				t.Fatalf("got green=%v pending=%v failures=%+v err=%v, want pending without required failures",
					green, pending, failures, err)
			}
		})
	}
}

func TestCheckGateUnstableTerminalFailureVariants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check merge.CheckEvidence
	}{
		{"failure conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "FAILURE"}},
		{"cancelled conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "CANCELLED"}},
		{"timed out conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "TIMED_OUT"}},
		{"action required conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "ACTION_REQUIRED"}},
		{"startup failure conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "STARTUP_FAILURE"}},
		{"stale conclusion", merge.CheckEvidence{Name: "failed", Status: "COMPLETED", Conclusion: "STALE"}},
		{"failure status state", merge.CheckEvidence{Context: "failed", State: "FAILURE"}},
		{"error status state", merge.CheckEvidence{Context: "failed", State: "ERROR"}},
		{"cancelled status state", merge.CheckEvidence{Context: "failed", State: "CANCELLED"}},
		{"conclusion without status", merge.CheckEvidence{Name: "failed", Conclusion: "FAILURE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, failures, err := checkGateWithFailures("UNSTABLE", nil, true,
				[]merge.CheckEvidence{tc.check, {Name: "passed", Status: "COMPLETED", Conclusion: "SUCCESS"}})
			if err != nil || green || pending || failures != nil {
				t.Fatalf("got green=%v pending=%v failures=%+v err=%v, want terminal gate failure only",
					green, pending, failures, err)
			}
		})
	}
}

func TestCheckGateRequiredFailuresAndValidationOrder(t *testing.T) {
	failCheck := `{"name":"required-compile","bucket":"fail","state":"FAILURE"}`
	cancelCheck := `{"name":"required-test","bucket":"cancel","state":"CANCELLED"}`
	pendingCheck := `{"name":"in-progress","bucket":"pending","state":"IN_PROGRESS"}`
	requiredFailure := []merge.CheckEvidence{{Name: "required-compile", Conclusion: "FAILURE"}}
	for _, tc := range []struct {
		name, mergeStatus, checks string
		noChecks                  bool
		rollup                    []merge.CheckEvidence
		green, pending            bool
		wantError                 string
		failures                  []merge.CheckEvidence
	}{
		{
			name: "fail before pending", mergeStatus: "UNSTABLE",
			checks:   `[` + failCheck + `,` + pendingCheck + `]`,
			rollup:   []merge.CheckEvidence{{Name: "optional", Status: "IN_PROGRESS"}},
			failures: requiredFailure,
		},
		{
			name: "pending before fail", mergeStatus: "UNSTABLE",
			checks:   `[` + pendingCheck + `,` + failCheck + `]`,
			rollup:   []merge.CheckEvidence{{Name: "optional", Status: "IN_PROGRESS"}},
			failures: requiredFailure,
		},
		{
			name: "fail before cancel", mergeStatus: "UNSTABLE",
			checks:   `[` + failCheck + `,` + cancelCheck + `]`,
			failures: []merge.CheckEvidence{{Name: "required-compile", Conclusion: "FAILURE"}, {Name: "required-test", Conclusion: "CANCELLED"}},
		},
		{
			name: "cancel before fail", mergeStatus: "UNSTABLE",
			checks:   `[` + cancelCheck + `,` + failCheck + `]`,
			failures: []merge.CheckEvidence{{Name: "required-test", Conclusion: "CANCELLED"}, {Name: "required-compile", Conclusion: "FAILURE"}},
		},
		{
			name: "fail then unknown bucket errors", mergeStatus: "UNSTABLE",
			checks:    `[` + failCheck + `,{"name":"bad","bucket":"unexpected","state":"FAILURE"}]`,
			wantError: "unknown required-check state",
		},
		{
			name: "unknown bucket then fail errors", mergeStatus: "UNSTABLE",
			checks:    `[{"name":"bad","bucket":"unexpected","state":"FAILURE"},` + failCheck + `]`,
			wantError: "unknown required-check state",
		},
		{
			name: "pending then unknown bucket errors", mergeStatus: "UNSTABLE",
			checks:    `[` + pendingCheck + `,{"name":"bad","bucket":"unexpected","state":"FAILURE"}]`,
			wantError: "unknown required-check state",
		},
		{
			name: "null required evidence errors", mergeStatus: "CLEAN",
			checks: "null", wantError: "invalid required-check evidence",
		},
		{
			name: "empty required evidence errors", mergeStatus: "CLEAN",
			checks: "", wantError: "invalid required-check evidence",
		},
		{
			name: "truncated required evidence errors", mergeStatus: "CLEAN",
			checks: `[{"bucket":"pass"`, wantError: "invalid required-check evidence",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, failures, err := checkGateWithFailures(tc.mergeStatus, []byte(tc.checks), tc.noChecks, tc.rollup)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				if green || pending || failures != nil {
					t.Fatalf("malformed evidence must not decide gate state: green=%v pending=%v failures=%+v", green, pending, failures)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if green != tc.green || pending != tc.pending {
				t.Fatalf("green=%v pending=%v, want green=%v pending=%v", green, pending, tc.green, tc.pending)
			}
			if !reflect.DeepEqual(failures, tc.failures) {
				t.Fatalf("required failures = %+v, want %+v", failures, tc.failures)
			}
		})
	}
}

// TestGetPRMixedRollupSnapshotSequence replays the #636 evidence sequence:
// no required checks, UNSTABLE, a failed browser check alongside a running job,
// then an all-terminal aggregate failure. The mixed snapshot stays pending
// while retaining the failed rollup check for diagnostics; the terminal
// snapshot takes the existing failure path without inventing required failures.
func TestGetPRMixedRollupSnapshotSequence(t *testing.T) {
	callsPath := filepath.Join(t.TempDir(), "gh-calls")
	terminalPath := filepath.Join(t.TempDir(), "terminal")
	t.Setenv("FIXTURE_GH_CALLS", callsPath)
	t.Setenv("FIXTURE_TERMINAL", terminalPath)
	prefix := `{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
      "headRefName":"ck/task-7","headRefOid":"head-a","baseRefName":"dev","baseRefOid":"base-a",
      "mergeable":"MERGEABLE","mergeStateStatus":"UNSTABLE","isDraft":false,"isCrossRepository":false,`
	fakeGH(t, `
case "$*" in
  "pr view 21 --repo testorg/project --json "`+prFields+`)
    printf 'view\n' >> "$FIXTURE_GH_CALLS"
    if [ -f "$FIXTURE_TERMINAL" ]; then
      printf '%s\n' '`+prefix+`"statusCheckRollup":[
        {"name":"Browser integration","status":"COMPLETED","conclusion":"FAILURE"},
        {"name":"Server and pinned DSH","status":"COMPLETED","conclusion":"SUCCESS"},
        {"name":"Pinned DSH","status":"COMPLETED","conclusion":"SUCCESS"}
      ]}'
    else
      printf '%s\n' '`+prefix+`"statusCheckRollup":[
        {"name":"Browser integration","status":"COMPLETED","conclusion":"FAILURE"},
        {"name":"Server and pinned DSH","status":"IN_PROGRESS"}
      ]}'
    fi
    ;;
  "pr checks 21 --repo testorg/project --required --json bucket,state,name")
    printf 'checks\n' >> "$FIXTURE_GH_CALLS"
    printf '%s\n' "no required checks reported on the 'dev' branch" >&2
    exit 1
    ;;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 99 ;;
esac
`)
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "dev"}
	c := New(nil)
	mixed, err := c.GetPR(t.Context(), repo, 21)
	if err != nil {
		t.Fatal(err)
	}
	if mixed.ChecksGreen || !mixed.ChecksPending {
		t.Fatalf("mixed snapshot green=%v pending=%v, want pending", mixed.ChecksGreen, mixed.ChecksPending)
	}
	if mixed.RequiredFailedChecks != nil {
		t.Fatalf("optional rollup failure populated required failures: %+v", mixed.RequiredFailedChecks)
	}
	if len(mixed.Checks) != 2 || mixed.Checks[0].Name != "Browser integration" ||
		mixed.Checks[0].Conclusion != "FAILURE" || mixed.Checks[1].Status != "IN_PROGRESS" {
		t.Fatalf("mixed snapshot lost rollup evidence: %+v", mixed.Checks)
	}
	if err := os.WriteFile(terminalPath, []byte("terminal"), 0600); err != nil {
		t.Fatal(err)
	}
	terminal, err := c.GetPR(t.Context(), repo, 21)
	if err != nil {
		t.Fatal(err)
	}
	if terminal.ChecksGreen || terminal.ChecksPending {
		t.Fatalf("terminal snapshot green=%v pending=%v, want failure", terminal.ChecksGreen, terminal.ChecksPending)
	}
	if terminal.RequiredFailedChecks != nil {
		t.Fatalf("optional rollup failure populated required failures: %+v", terminal.RequiredFailedChecks)
	}
	if len(terminal.Checks) != 3 || terminal.Checks[0].Conclusion != "FAILURE" {
		t.Fatalf("terminal snapshot lost rollup evidence: %+v", terminal.Checks)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(calls) != "view\nchecks\nview\nview\nchecks\nview\n" {
		t.Fatalf("gh calls = %q, want the repeated identity-check read for each snapshot", calls)
	}
}

func TestGetPRIdentityChangeKeepsLatestSnapshotPending(t *testing.T) {
	callsPath := filepath.Join(t.TempDir(), "gh-calls")
	afterChecks := filepath.Join(t.TempDir(), "after-checks")
	t.Setenv("FIXTURE_GH_CALLS", callsPath)
	t.Setenv("FIXTURE_AFTER_CHECKS", afterChecks)
	fakeGH(t, `
case "$*" in
  "pr view 21 --repo testorg/project --json "`+prFields+`)
    printf 'view\n' >> "$FIXTURE_GH_CALLS"
    if [ -f "$FIXTURE_AFTER_CHECKS" ]; then
      printf '%s\n' '{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
        "headRefName":"ck/task-7","headRefOid":"head-b","baseRefName":"dev","baseRefOid":"base-a",
        "mergeable":"MERGEABLE","mergeStateStatus":"UNSTABLE","isDraft":false,"isCrossRepository":false,
        "statusCheckRollup":[{"name":"new-browser","status":"COMPLETED","conclusion":"FAILURE"}]}'
    else
      printf '%s\n' '{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
        "headRefName":"ck/task-7","headRefOid":"head-a","baseRefName":"dev","baseRefOid":"base-a",
        "mergeable":"MERGEABLE","mergeStateStatus":"UNSTABLE","isDraft":false,"isCrossRepository":false,
        "statusCheckRollup":[{"name":"old-browser","status":"IN_PROGRESS"}]}'
    fi
    ;;
  "pr checks 21 --repo testorg/project --required --json bucket,state,name")
    printf 'checks\n' >> "$FIXTURE_GH_CALLS"
    : > "$FIXTURE_AFTER_CHECKS"
    printf '[]\n'
    ;;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 99 ;;
esac
`)
	pr, err := New(nil).GetPR(t.Context(), config.Repo{Repo: "testorg/project", BaseBranch: "dev"}, 21)
	if err != nil {
		t.Fatal(err)
	}
	if pr.HeadSHA != "head-b" || pr.ChecksGreen || !pr.ChecksPending {
		t.Fatalf("identity change snapshot head=%q green=%v pending=%v, want latest head pending",
			pr.HeadSHA, pr.ChecksGreen, pr.ChecksPending)
	}
	if len(pr.Checks) != 1 || pr.Checks[0].Name != "new-browser" || len(pr.RequiredFailedChecks) != 0 {
		t.Fatalf("identity change mixed stale evidence: checks=%+v requiredFailures=%+v", pr.Checks, pr.RequiredFailedChecks)
	}
}

func TestGetPRRequiredChecksReadFailureIsBoundedRedacted(t *testing.T) {
	const secretBody = "Authorization: Bearer fixtureBearerValue\naccess_token=fixtureAccessValue\nghp_FIXTURE_TOKEN_VALUE\n"
	for _, tc := range []struct {
		name, stderr string
		calls        int
		wantStatus   string
	}{
		{
			name: "transient retries within fixed budget", calls: 4, wantStatus: "HTTP 503",
			stderr: "gh: server unavailable (HTTP 503)\n" + secretBody + strings.Repeat("0", 400) + "\n",
		},
		{
			name: "deterministic failure is single attempt", calls: 2, wantStatus: "HTTP 403",
			stderr: "gh: forbidden (HTTP 403)\n" + secretBody + strings.Repeat("0", 400) + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("FIXTURE_FAILURE", tc.stderr)
			countingGH(t, counter, `case "$*" in
  "pr view 21 --repo testorg/project --json "`+prFields+`)
    printf '%s\n' '{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
      "headRefName":"ck/task-7","headRefOid":"head-a","baseRefName":"dev","baseRefOid":"base-a",
      "mergeable":"MERGEABLE","mergeStateStatus":"UNSTABLE","isDraft":false,"isCrossRepository":false,
      "statusCheckRollup":[]}'
    ;;
  "pr checks 21 --repo testorg/project --required --json bucket,state,name")
    printf '%s' "$FIXTURE_FAILURE" >&2
    exit 1
    ;;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 99 ;;
esac
`)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			pr, err := c.GetPR(t.Context(), config.Repo{Repo: "testorg/project", BaseBranch: "dev"}, 21)
			if err == nil || !strings.HasPrefix(err.Error(), "read required checks of PR #21: ") {
				t.Fatalf("error = %v, want required-check read phase", err)
			}
			if calls := callCount(t, counter); calls != tc.calls {
				t.Fatalf("gh calls = %d, want %d", calls, tc.calls)
			}
			if !reflect.DeepEqual(pr, merge.PullRequest{}) {
				t.Fatalf("read failure returned partial PR evidence: %+v", pr)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantStatus) || !strings.Contains(msg, "[REDACTED]") {
				t.Fatalf("error lost bounded redacted CLI cause: %q", msg)
			}
			for _, secret := range []string{"fixtureBearerValue", "fixtureAccessValue", "ghp_FIXTURE_TOKEN_VALUE"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("error leaked synthetic credential %q: %q", secret, msg)
				}
			}
			if strings.ContainsAny(msg, "\r\n\t") {
				t.Fatalf("error is not single-line: %q", msg)
			}
			if len([]rune(msg)) > stderrSummaryLimit+128 {
				t.Fatalf("error is not bounded: %d runes", len([]rune(msg)))
			}
		})
	}
}

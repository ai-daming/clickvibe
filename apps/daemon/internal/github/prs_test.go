package github

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

func TestGetPRRequiredCheckSnapshot(t *testing.T) {
	const required = `[{"name":"in-progress","bucket":"pending","state":"IN_PROGRESS"},
		{"name":"required-compile","bucket":"fail","state":"FAILURE"},
		{"name":"required-test","bucket":"cancel","state":"CANCELLED"},
		{"name":"passing","bucket":"pass","state":"SUCCESS"}]`
	for _, tc := range []struct {
		name, checks, latestHead, wantError string
		pending                             bool
		failures                            []merge.CheckEvidence
	}{
		{
			name: "stable failure", checks: required, latestHead: "head-a",
			failures: []merge.CheckEvidence{
				{Name: "required-compile", Conclusion: "FAILURE"},
				{Name: "required-test", Conclusion: "CANCELLED"},
			},
		},
		{
			name: "pending only", checks: `[{"name":"in-progress","bucket":"pending","state":"IN_PROGRESS"}]`,
			latestHead: "head-a", pending: true,
		},
		{
			name: "head changed", checks: required, latestHead: "head-b", pending: true,
		},
		{
			name: "malformed required evidence", checks: "null", latestHead: "head-a",
			wantError: "invalid required-check evidence",
		},
		{
			name: "unknown required bucket", checks: `[{"name":"invalid","bucket":"unexpected","state":"FAILURE"}]`,
			latestHead: "head-a", wantError: "unknown required-check state",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callsPath := filepath.Join(t.TempDir(), "gh-calls")
			t.Setenv("FIXTURE_GH_CALLS", callsPath)
			t.Setenv("FIXTURE_LATEST_HEAD", tc.latestHead)
			t.Setenv("FIXTURE_REQUIRED_CHECKS", tc.checks)
			fakeGH(t, `
case "$*" in
  "pr view 21 --repo testorg/project --json "`+prFields+`)
    head=head-a
    if [ -f "$FIXTURE_GH_CALLS" ]; then head="$FIXTURE_LATEST_HEAD"; fi
    printf 'view\n' >> "$FIXTURE_GH_CALLS"
    printf '{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
      "headRefName":"ck/task-7","headRefOid":"%s","baseRefName":"main","baseRefOid":"base-a",
      "mergeable":"MERGEABLE","mergeStateStatus":"BLOCKED","statusCheckRollup":[
        {"name":"optional-1","conclusion":"FAILURE"},{"name":"optional-2","conclusion":"FAILURE"},
        {"name":"optional-3","conclusion":"FAILURE"},{"name":"optional-4","conclusion":"FAILURE"},
        {"name":"optional-5","conclusion":"FAILURE"},{"name":"required-compile","conclusion":"FAILURE"}
      ]}\n' "$head"
    ;;
  "pr checks 21 --repo testorg/project --required --json bucket,state,name")
    printf 'checks\n' >> "$FIXTURE_GH_CALLS"
    printf '%s\n' "$FIXTURE_REQUIRED_CHECKS"
    ;;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 99 ;;
esac
`)
			pr, err := New(nil).GetPR(t.Context(), config.Repo{Repo: "testorg/project"}, 21)
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("required-check error = %v, want %q", err, tc.wantError)
			}
			if pr.HeadSHA != tc.latestHead || pr.ChecksGreen || pr.ChecksPending != tc.pending {
				t.Fatalf("unexpected snapshot: head=%q green=%v pending=%v", pr.HeadSHA, pr.ChecksGreen, pr.ChecksPending)
			}
			if !reflect.DeepEqual(pr.RequiredFailedChecks, tc.failures) {
				t.Fatalf("required failures = %+v, want %+v", pr.RequiredFailedChecks, tc.failures)
			}
			if len(pr.Checks) != 6 || pr.Checks[0].Name != "optional-1" || pr.Checks[5].Name != "required-compile" {
				t.Fatalf("unexpected rollup: %+v", pr.Checks)
			}
			calls, err := os.ReadFile(callsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(calls) != "view\nchecks\nview\n" {
				t.Fatalf("gh calls = %q, want view, checks, view", calls)
			}
		})
	}
}

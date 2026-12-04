package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestCIDiagnosticsBindsGitHubEvidence(t *testing.T) {
	head := strings.Repeat("a", 40)
	goodPR := fmt.Sprintf(`{"number":17,"url":"https://github.com/org/repo/pull/17","state":"OPEN","headRefName":"task-1","headRefOid":%q,"baseRefName":"main","isCrossRepository":false,"statusCheckRollup":[{"name":"build","conclusion":"FAILURE"}]}`, head)
	goodRuns := fmt.Sprintf(`[{"databaseId":41,"headSha":%q,"headBranch":"task-1","conclusion":"failure","workflowName":"checks"}]`, head)
	for _, tc := range []struct {
		name, pr, runs, logFailure, want string
		commands                         string
		fail                             bool
	}{
		{name: "available", pr: goodPR, runs: goodRuns, want: "compile error", commands: "pr view,run list,run view"},
		{name: "log unavailable", pr: goodPR, runs: goodRuns, logFailure: "log not found (HTTP 404) Authorization: Bearer ghp_secret", want: "log not found (HTTP 404)", commands: "pr view,run list,run view"},
		{name: "stale head", pr: strings.Replace(goodPR, head, strings.Repeat("b", 40), 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong base", pr: strings.Replace(goodPR, "main", "other", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong number", pr: strings.Replace(goodPR, `"number":17`, `"number":18`, 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong branch", pr: strings.Replace(goodPR, "task-1", "task-2", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong repo", pr: strings.Replace(goodPR, "org/repo", "org/other", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "fork", pr: strings.Replace(goodPR, "false", "true", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "closed PR", pr: strings.Replace(goodPR, "OPEN", "CLOSED", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "other commit run", pr: goodPR, runs: strings.Replace(goodRuns, head, strings.Repeat("b", 40), 1), want: "outside the candidate", commands: "pr view,run list", fail: true},
		{name: "other branch run", pr: goodPR, runs: strings.Replace(goodRuns, "task-1", "task-2", 1), want: "outside the candidate", commands: "pr view,run list", fail: true},
		{name: "invalid run id", pr: goodPR, runs: strings.Replace(goodRuns, ":41", ":-1", 1), want: "invalid run ID", commands: "pr view,run list", fail: true},
		{name: "mixed runs", pr: goodPR, runs: goodRuns[:len(goodRuns)-1] + "," + strings.Replace(goodRuns[1:], head, strings.Repeat("b", 40), 1), want: "outside the candidate", commands: "pr view,run list", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CI_TRACE", trace)
			t.Setenv("CI_PR", tc.pr)
			t.Setenv("CI_RUNS", tc.runs)
			t.Setenv("CI_LOG_FAILURE", tc.logFailure)
			t.Setenv("GITHUB_TOKEN", "opaque-fixture-credential")
			script := `#!/bin/sh
printf '%s\n' "$1 $2" >> "$CI_TRACE"
case "$1 $2 $3 $4 $5" in
  "pr view 17 --repo github.com/org/repo") printf '%s' "$CI_PR" ;;
  "run list --repo github.com/org/repo --commit")
    [ "$6" = "` + head + `" ] && [ "$7" = "--branch=task-1" ] || exit 2
    printf '%s' "$CI_RUNS" ;;
  "run view 41 --repo github.com/org/repo")
    [ "$6" = "--log-failed" ] || exit 2
    if [ -n "$CI_LOG_FAILURE" ]; then printf '%s\n' "$CI_LOG_FAILURE" >&2; exit 1; fi
    printf 'compile error\nThe registry token expired.\nLog reported token opaque-fixture-secret.\nAuthorization: Bearer ghp_secret\nDEPLOY_PASSWORD=fixture-password\n%s\n' "$GITHUB_TOKEN" ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c := New(func(context.Context, string) (config.Repo, error) {
				return config.Repo{Repo: "org/repo", BaseBranch: "main"}, nil
			})
			report, err := c.CIDiagnostics(t.Context(), "org/repo", 17, "task-1", head)
			if (err != nil) != tc.fail {
				t.Fatalf("report %q, error %v", report, err)
			}
			evidence := report
			if err != nil {
				evidence = err.Error()
			} else if !strings.Contains(report, "build (FAILURE)") {
				t.Fatalf("missing checks in %q", report)
			}
			if tc.name == "available" && (!strings.Contains(report, "The registry token expired.") ||
				!strings.Contains(report, "Log reported token [REDACTED].")) {
				t.Fatalf("log lost the safe diagnosis or retained authentication material: %q", report)
			}
			if !strings.Contains(evidence, tc.want) || strings.Contains(evidence, "ghp_secret") ||
				strings.Contains(evidence, "opaque-fixture-credential") || strings.Contains(evidence, "fixture-password") {
				t.Fatalf("unexpected evidence %q", evidence)
			}
			calls, err := os.ReadFile(trace)
			if err != nil || strings.ReplaceAll(strings.TrimSpace(string(calls)), "\n", ",") != tc.commands {
				t.Fatalf("commands = %q, err = %v, want %q", calls, err, tc.commands)
			}
		})
	}
}

func TestCIEvidenceLimits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$1" = slow ]; then
  printf 'upstream stalled\n' >&2
  exec sleep 20
fi
head -c 300000 /dev/zero
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	out, truncated, err := readCIEvidence(t.Context(), os.Environ(), maxCILog, "large")
	if err != nil || !truncated || len(out) != maxCILog {
		t.Fatalf("log length = %d, truncated = %v, error = %v", len(out), truncated, err)
	}
	if _, _, err := readCIEvidence(t.Context(), os.Environ(), maxCIMetadata, "large"); err == nil || !strings.Contains(err.Error(), "output limit") {
		t.Fatalf("metadata error = %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := readCIEvidence(ctx, os.Environ(), maxCILog, "slow"); !errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(err.Error(), "upstream stalled") {
		t.Fatalf("deadline error = %v", err)
	}
}

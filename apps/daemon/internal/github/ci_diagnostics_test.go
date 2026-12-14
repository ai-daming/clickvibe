package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestCIDiagnosticsBindsGitHubEvidence(t *testing.T) {
	head := strings.Repeat("a", 40)
	goodPR := fmt.Sprintf(`{"number":17,"url":"https://github.com/org/repo/pull/17","state":"OPEN","headRefName":"task-1","headRefOid":%q,"baseRefName":"main","isCrossRepository":false,"statusCheckRollup":[{"name":"build","conclusion":"FAILURE"}]}`, head)
	releasePR := strings.Replace(goodPR, `"baseRefName":"main"`, `"baseRefName":"release/2.x"`, 1)
	goodRuns := fmt.Sprintf(`[{"databaseId":41,"headSha":%q,"headBranch":"task-1","conclusion":"failure","workflowName":"checks"}]`, head)
	for _, tc := range []struct {
		name, pr, runs, logFailure, want string
		base, checksPR, commands         string
		fail                             bool
	}{
		{name: "available", pr: goodPR, runs: goodRuns, want: "compile error", commands: "pr view,pr rollup,run list,run view"},
		{name: "override", base: "release/2.x", pr: releasePR, runs: goodRuns, want: "compile error", commands: "pr view,pr rollup,run list,run view"},
		{name: "default PR for override", base: "release/2.x", pr: goodPR, want: "does not match", commands: "pr view", fail: true},
		{name: "target changes before rollup", base: "release/2.x", pr: releasePR, checksPR: goodPR, want: "does not match", commands: "pr view,pr rollup", fail: true},
		{name: "log unavailable", pr: goodPR, runs: goodRuns, logFailure: "log not found (HTTP 404) Authorization: Bearer ghp_secret", want: "log not found (HTTP 404)", commands: "pr view,pr rollup,run list,run view"},
		{name: "stale head", pr: strings.Replace(goodPR, head, strings.Repeat("b", 40), 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong base", pr: strings.Replace(goodPR, "main", "other", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong number", pr: strings.Replace(goodPR, `"number":17`, `"number":18`, 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong branch", pr: strings.Replace(goodPR, "task-1", "task-2", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "wrong repo", pr: strings.Replace(goodPR, "org/repo", "org/other", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "fork", pr: strings.Replace(goodPR, "false", "true", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "closed PR", pr: strings.Replace(goodPR, "OPEN", "CLOSED", 1), want: "does not match", commands: "pr view", fail: true},
		{name: "other commit run", pr: goodPR, runs: strings.Replace(goodRuns, head, strings.Repeat("b", 40), 1), want: "outside the candidate", commands: "pr view,pr rollup,run list", fail: true},
		{name: "other branch run", pr: goodPR, runs: strings.Replace(goodRuns, "task-1", "task-2", 1), want: "outside the candidate", commands: "pr view,pr rollup,run list", fail: true},
		{name: "invalid run id", pr: goodPR, runs: strings.Replace(goodRuns, ":41", ":-1", 1), want: "invalid run ID", commands: "pr view,pr rollup,run list", fail: true},
		{name: "mixed runs", pr: goodPR, runs: goodRuns[:len(goodRuns)-1] + "," + strings.Replace(goodRuns[1:], head, strings.Repeat("b", 40), 1), want: "outside the candidate", commands: "pr view,pr rollup,run list", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CI_TRACE", trace)
			t.Setenv("CI_PR", tc.pr)
			t.Setenv("CI_CHECKS_PR", tc.checksPR)
			t.Setenv("CI_RUNS", tc.runs)
			t.Setenv("CI_LOG_FAILURE", tc.logFailure)
			t.Setenv("GITHUB_TOKEN", "opaque-fixture-credential")
			script := `#!/bin/sh
case "$7" in
  *statusCheckRollup*) printf 'pr rollup\n' >> "$CI_TRACE" ;;
  *) printf '%s\n' "$1 $2" >> "$CI_TRACE" ;;
esac
case "$1 $2 $3 $4 $5" in
  "pr view 17 --repo github.com/org/repo")
    case "$7" in
      *statusCheckRollup*) printf '%s' "${CI_CHECKS_PR:-$CI_PR}" ;;
      *) printf '%s' "$CI_PR" ;;
    esac ;;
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
			var report string
			var err error
			if tc.base == "" {
				report, err = c.CIDiagnostics(t.Context(), "org/repo", 17, "task-1", head)
			} else {
				report, err = c.CIDiagnosticsForBase(t.Context(), "org/repo", 17, "task-1", head, tc.base)
			}
			if (err != nil) != tc.fail {
				t.Fatalf("report %q, error %v", report, err)
			}
			evidence := report
			if err != nil {
				if report != "" {
					t.Fatalf("rejected evidence returned a report %q", report)
				}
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
case "$1" in
  slow) printf 'upstream stalled\n' >&2 ;;
  slow-large) printf 'request started\n\nupstream stalled: %09000d' 0 >&2 ;;
  *) head -c 300000 /dev/zero; exit 0 ;;
esac
[ -z "$CI_DEADLINE_READY" ] || : > "$CI_DEADLINE_READY"
exec sleep 20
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
	for _, command := range []string{"slow", "slow-large"} {
		t.Run(command, func(t *testing.T) {
			// Land the deadline only once the fake gh has put its stall on
			// record: a fixed budget raced process spawn latency and could
			// expire before the stderr that names the stall was written.
			ready := filepath.Join(dir, command+".ready")
			t.Setenv("CI_DEADLINE_READY", ready)
			wc := newWindowContext()
			fireWhenFileAppears(t, ready, func() {
				time.Sleep(50 * time.Millisecond) // let the reader take the stderr in
				wc.expire()
			})
			if _, _, err := readCIEvidence(wc, os.Environ(), maxCILog, command); !errors.Is(err, context.DeadlineExceeded) ||
				!strings.Contains(err.Error(), "upstream stalled") {
				t.Fatalf("deadline error = %v", err)
			}
		})
	}
}

func TestCIEvidenceStderrSummary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const script = `#!/bin/sh
printf '%s' 'stdout must stay separate'
printf '%s' "$CI_STDERR" >&2
exit 7
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	const reason = "billing spending limit reached"
	const token = "opaque-fixture-credential"
	const preface = "\nrequest started\n\n"
	const foldedPreface = "request started "
	t.Setenv("GH_TOKEN", token)
	// Padding makes bytes at the capture boundary visible in the folded summary
	// if redaction fails.
	atBoundary := func(prefix, partial, rest string) string {
		return prefix + strings.Repeat(" ", maxCILog-len(prefix)-len(partial)) + partial + rest
	}
	beforeSummaryLimit := reason + strings.Repeat(".", stderrSummaryLimit-len(reason)-len(redacted)-1) + " "
	for _, tc := range []struct {
		name, stderr, want, secret string
	}{
		{name: "short stderr", stderr: "backend unavailable\nretry later", want: "backend unavailable retry later"},
		{name: "oversized first line", stderr: reason + ": " + strings.Repeat("0", maxCILog), want: reason},
		{name: "oversized cause after progress", stderr: preface + reason + ": " + strings.Repeat("0", maxCILog), want: foldedPreface + reason},
		{name: "complete line before overflow", stderr: reason + "\n" + strings.Repeat("0", maxCILog), want: reason},
		{name: "full credential crosses summary limit", stderr: beforeSummaryLimit + token, want: redacted, secret: "opaque"},
		{name: "credential at capture boundary", stderr: atBoundary(reason, "opaque-fixture", "-credential"), want: reason + " [REDACTED]", secret: "opaque-fixture"},
		{name: "complete credential at capture boundary", stderr: atBoundary(reason, token, "!"), want: reason + " [REDACTED]", secret: "opaque-fixture"},
		{name: "quoted credential at capture boundary", stderr: atBoundary(reason, `DEPLOY_PASSWORD="first secret`, ` words"`), want: reason + " DEPLOY_PASSWORD=[REDACTED]", secret: "secret"},
		{name: "URL userinfo at capture boundary", stderr: atBoundary(reason, "https://private-user:private-pass", "@example.com"), want: reason + " https://[REDACTED]", secret: "private-user"},
		{name: "credential at capture boundary after progress", stderr: atBoundary(preface+reason, "opaque-fixture", "-credential"), want: foldedPreface + reason + " [REDACTED]", secret: "opaque-fixture"},
		{name: "quoted credential at capture boundary after progress", stderr: atBoundary(preface+reason, `DEPLOY_PASSWORD="first secret`, ` words"`), want: foldedPreface + reason + " DEPLOY_PASSWORD=[REDACTED]", secret: "secret"},
		{name: "URL userinfo at capture boundary after progress", stderr: atBoundary(preface+reason, "https://private-user:private-pass", "@example.com"), want: foldedPreface + reason + " https://[REDACTED]", secret: "private-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CI_STDERR", tc.stderr)
			out, truncated, err := readCIEvidence(t.Context(), os.Environ(), maxCIMetadata, "pr", "view")
			var exitErr *exec.ExitError
			if out != nil || truncated || !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
				t.Fatalf("output = %q, truncated = %v, error = %v", out, truncated, err)
			}
			msg := err.Error()
			summary := strings.TrimSuffix(strings.TrimPrefix(msg, "GitHub CLI: "), " ("+exitErr.Error()+")")
			if !strings.Contains(summary, tc.want) || strings.ContainsAny(summary, "\r\n") ||
				strings.Contains(summary, "stdout must stay separate") || (tc.secret != "" && strings.Contains(summary, tc.secret)) {
				t.Fatalf("unexpected stderr summary %q", summary)
			}
			if len([]rune(summary)) > stderrSummaryLimit+len("...") {
				t.Fatalf("stderr summary exceeds limit: %q", summary)
			}
		})
	}
}

// TestCIEvidenceCancelledEarly exercises the private read helpers with an
// already-cancelled context: a bare cancellation error keeps its context
// identity, and the retry loop stops before any invocation.
func TestCIEvidenceCancelledEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := readCIEvidence(ctx, os.Environ(), maxCILog, "pr", "view"); !errors.Is(err, context.Canceled) {
		t.Fatalf("read helper error = %v, want context.Canceled", err)
	}
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	if _, _, err := c.readCIEvidenceRetried(ctx, os.Environ(), maxCILog, "pr", "view"); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry error = %v, want context.Canceled", err)
	}
}

// TestCIEvidenceOpenPipeStopsRetry shows that a nonzero exit whose inherited
// pipe stays open (WaitDelay force-close leaves the stream undrained) is
// never treated as retryable, while the safe redacted cause still surfaces.
func TestCIEvidenceOpenPipeStopsRetry(t *testing.T) {
	dir := t.TempDir()
	trace := filepath.Join(dir, "trace")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CI_TRACE", trace)
	script := `#!/bin/sh
case "$1 $2" in
  "pr view") printf '%s\n' "$1 $2" >> "$CI_TRACE" ;;
esac
printf 'gh: server unavailable (HTTP 503)\n' >&2
(sleep 1) &
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := New(func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: "org/repo", BaseBranch: "main"}, nil
	})
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.CIDiagnostics(t.Context(), "org/repo", 17, "task-1", strings.Repeat("a", 40))
	var read *ciReadError
	if !errors.As(err, &read) || read.retryable || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("error = %v, want a non-retryable bounded cause retaining HTTP 503", err)
	}
	calls, readErr := os.ReadFile(trace)
	if readErr != nil {
		t.Fatalf("trace: %v", readErr)
	}
	if got := strings.TrimSpace(string(calls)); got != "pr view" {
		t.Fatalf("commands = %q, want exactly one invocation", got)
	}
}

// TestCIDiagnosticsReadRetry exercises the read retry that wraps only the
// fixed production CI evidence reads: a transient CLI failure recovers in a
// bounded number of attempts, permanent statuses and exhausted caps stay
// one-shot-per-attempt with no further replays, and cancellation or a
// deadline stops the loop immediately.
func TestCIDiagnosticsReadRetry(t *testing.T) {
	head := strings.Repeat("a", 40)
	goodPR := fmt.Sprintf(`{"number":17,"url":"https://github.com/org/repo/pull/17","state":"OPEN","headRefName":"task-1","headRefOid":%q,"baseRefName":"main","isCrossRepository":false,"statusCheckRollup":[]}`, head)
	goodRuns := fmt.Sprintf(`[{"databaseId":41,"headSha":%q,"headBranch":"task-1","conclusion":"failure","workflowName":"checks"}]`, head)
	const transientStderr = "gh: server unavailable (HTTP 503)"
	for _, tc := range []struct {
		name           string
		fails          int // transient failures before each command succeeds; -1 = always
		stderr         string
		delays         [2]time.Duration
		stopByDeadline bool // land a deadline once the first attempt reported, so the retry never starts
		wantErr        string
		wantErrIs      error
		wantTrace      string // expected "$1 $2" trace lines joined by commas
	}{
		{name: "transient recovers", fails: 1, delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantTrace: "pr view,pr view,pr view,run list,run view"},
		{name: "cap bounds attempts", fails: -1, stderr: transientStderr, delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "HTTP 503", wantTrace: "pr view,pr view,pr view"},
		{name: "permanent stays one shot per attempt", fails: -1, stderr: "gh: Not Found (HTTP 404)", delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "HTTP 404", wantTrace: "pr view"},
		{name: "deadline stops retry", fails: -1, stderr: transientStderr, delays: [2]time.Duration{time.Hour, time.Hour}, stopByDeadline: true,
			wantErr: "HTTP 503", wantErrIs: context.DeadlineExceeded, wantTrace: "pr view"},
		{name: "HTTP 429 then EOF vetoes retry", fails: -1, stderr: "gh: HTTP 429 Too Many Requests, then EOF", delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "HTTP 429", wantTrace: "pr view"},
		{name: "HTTP/2 429 spelling vetoes retry", fails: -1, stderr: "gh: HTTP/2 429 Too Many Requests, then EOF", delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "HTTP/2 429", wantTrace: "pr view"},
		{name: "overflowing transient stderr stays one shot", fails: -1, stderr: transientStderr + strings.Repeat(" pad", 2400), delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "HTTP 503", wantTrace: "pr view"},
		{name: "hidden 403 behind transient keyword never replays", fails: -1,
			stderr: "gh: temporary failure, retrying " + strings.Repeat("x", 260) + " HTTP 403", delays: [2]time.Duration{time.Millisecond, time.Millisecond},
			wantErr: "temporary failure", wantTrace: "pr view"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			failFile := filepath.Join(dir, "fails")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CI_TRACE", trace)
			t.Setenv("CI_FAIL_FILE", failFile)
			t.Setenv("CI_FAIL_STDERR", cmp.Or(tc.stderr, transientStderr))
			t.Setenv("CI_PR", goodPR)
			t.Setenv("CI_RUNS", goodRuns)
			if err := os.WriteFile(failFile, []byte(strconv.Itoa(tc.fails)), 0600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case "$1 $2" in
  "pr view"|"run list"|"run view") printf '%s\n' "$1 $2" >> "$CI_TRACE" ;;
esac
n=$(cat "$CI_FAIL_FILE")
if [ "$n" != "0" ]; then
  printf '%s\n' "$CI_FAIL_STDERR" >&2
  [ -z "$CI_DEADLINE_READY" ] || : > "$CI_DEADLINE_READY"
  if [ "$n" != "-1" ]; then printf '%s' $((n-1)) > "$CI_FAIL_FILE"; fi
  exit 1
fi
case "$1 $2 $3 $4 $5" in
  "pr view 17 --repo github.com/org/repo") printf '%s' "$CI_PR" ;;
  "run list --repo github.com/org/repo --commit") printf '%s' "$CI_RUNS" ;;
  "run view 41 --repo github.com/org/repo") [ "$6" = "--log-failed" ] && printf 'compile error\n' || exit 2 ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c := New(func(context.Context, string) (config.Repo, error) {
				return config.Repo{Repo: "org/repo", BaseBranch: "main"}, nil
			})
			c.retryDelays = &tc.delays
			ctx := t.Context()
			if tc.stopByDeadline {
				// Land the deadline only once the fake gh has written its failing
				// stderr, with a short settle so the loop is inside its hour-long
				// retry wait: a fixed budget raced process spawn latency and could
				// kill the attempt before it recorded the invocation or wrote its
				// stderr.
				ready := filepath.Join(dir, "deadline-ready")
				t.Setenv("CI_DEADLINE_READY", ready)
				wc := newWindowContext()
				fireWhenFileAppears(t, ready, func() {
					time.Sleep(50 * time.Millisecond) // let the loop enter the retry wait
					wc.expire()
				})
				ctx = wc
			}
			_, err := c.CIDiagnostics(ctx, "org/repo", 17, "task-1", head)
			if (err != nil) != (tc.wantErr != "" || tc.wantErrIs != nil) {
				t.Fatalf("error = %v, wantErr %q", err, tc.wantErr)
			}
			if tc.wantErr != "" && tc.wantErrIs == nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %v lost the cause %q", err, tc.wantErr)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("error %v does not wrap %v", err, tc.wantErrIs)
			}
			calls, readErr := os.ReadFile(trace)
			if readErr != nil {
				t.Fatalf("trace: %v", readErr)
			}
			if got := strings.ReplaceAll(strings.TrimSpace(string(calls)), "\n", ","); got != tc.wantTrace {
				t.Fatalf("commands = %q, want %q", got, tc.wantTrace)
			}
		})
	}
}

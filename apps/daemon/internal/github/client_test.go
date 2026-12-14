package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

func TestClientEnvironmentWithProxy(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", "/ambient/gh")
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("HTTP_PROXY", "http://ambient.example")
	t.Setenv("NO_PROXY", ".ambient.example")
	t.Setenv("no_proxy", ".ambient.example")
	const proxyURL = "http://proxy.example:7890"
	client := New(nil)
	client.Proxy = config.Proxy{URL: proxyURL, NoProxy: []string{".corp.example"}}
	env := client.Environment(config.Repo{GHConfigDir: "/isolated/gh"})
	const bypass = "127.0.0.1,localhost,::1,.ambient.example,.corp.example"
	for _, entry := range []string{
		"HTTP_PROXY=" + proxyURL, "http_proxy=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL,
		"ALL_PROXY=" + proxyURL, "all_proxy=" + proxyURL, "NO_PROXY=" + bypass, "no_proxy=" + bypass,
		"GH_CONFIG_DIR=/isolated/gh", "GH_PROMPT_DISABLED=1",
	} {
		if !slices.Contains(env, entry) {
			t.Errorf("gh environment missing %s", entry)
		}
	}
	for _, entry := range []string{"GH_CONFIG_DIR=/ambient/gh", "GH_TOKEN=ambient-token", "HTTP_PROXY=http://ambient.example"} {
		if slices.Contains(env, entry) {
			t.Error("gh environment retained an overridden entry")
		}
	}
}

func TestDeleteBranchSingleShot(t *testing.T) {
	const secret = "ghp_fixture_delete_secret"
	for _, tc := range []struct {
		name, stdout, stderr, wantError string
		exit                            string
	}{
		{name: "deleted", stdout: "HTTP/2.0 204 No Content\n\n", exit: "0"},
		{name: "404", stdout: "HTTP/2.0 404 Not Found\nContent-Type: application/json\r\n\r\n{\"message\":\"Not Found\"}", stderr: "gh: Not Found (HTTP 404)", exit: "1"},
		{name: "404 without headers", stdout: "HTTP/2.0 404 Not Found\n\r\n", stderr: "gh: Not Found (HTTP 404)", exit: "1"},
		{name: "missing ref 422", stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\r\n\r\n{\n\n\"message\":\"Reference does not exist\"}", stderr: "gh: Reference does not exist (HTTP 422)", exit: "1"},
		{name: "unrelated 422", stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\r\n\r\n{\"message\":\"Protected branch cannot be deleted\"}", stderr: "gh: Protected branch cannot be deleted", wantError: "delete remote branch (HTTP 422)", exit: "1"},
		{name: "422 mentions missing ref", stdout: "HTTP/2.0 422 Unprocessable Entity\n\n{\"message\":\"Validation failed: Reference does not exist\"}", stderr: "gh: Reference does not exist (HTTP 422)", wantError: "HTTP 422", exit: "1"},
		{name: "403 mentions 404", stdout: "HTTP/2.0 403 Forbidden\nContent-Type: application/json\r\n\r\n{\"message\":\"Upstream issue (HTTP 404)\"}", stderr: "gh: Upstream issue (HTTP 404)", wantError: "HTTP 403", exit: "1"},
		{name: "503 with secret", stdout: "HTTP/2.0 503 Service Unavailable\n\n{\"message\":\"Reference does not exist\"}", stderr: "gh: Service Unavailable (HTTP 503)\nAuthorization: Bearer " + secret + "\n" + strings.Repeat("x", 500), wantError: "Service Unavailable (HTTP 503) Authorization: Bearer [REDACTED]", exit: "1"},
		{name: "transport mentions 404", stderr: "gh: connection reset reading request label (HTTP 404)", wantError: "connection reset", exit: "1"},
		{name: "incomplete 422 body", stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\r\n\r\n{\"message\":\"Reference does not exist\"", stderr: "gh: Reference does not exist (HTTP 422)", wantError: "HTTP 422", exit: "1"},
		{name: "incomplete 404 framing", stdout: "HTTP/2.0 404 Not Found\nContent-Type: application/json\r\n", stderr: "gh: Not Found (HTTP 404)", wantError: "Not Found (HTTP 404)", exit: "1"},
		{name: "404 with missing header terminator before body", stdout: "HTTP/2.0 404 Not Found\nContent-Type: application/json\r\n{\n\n\"message\":\"Not Found\"}", stderr: "gh: Not Found (HTTP 404)", wantError: "Not Found (HTTP 404)", exit: "1"},
		{name: "missing stderr", stderr: "\t\n", wantError: "check CLI authentication and connectivity", exit: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("FIXTURE_CALLS", calls)
			t.Setenv("FIXTURE_STDOUT", tc.stdout)
			t.Setenv("FIXTURE_STDERR", tc.stderr)
			t.Setenv("FIXTURE_EXIT", tc.exit)
			fakeGH(t, `printf '%s\n' "$GH_CONFIG_DIR" "$@" >> "$FIXTURE_CALLS"
printf '%s' "$FIXTURE_STDOUT"
printf '%s\n' "$FIXTURE_STDERR" >&2
exit "$FIXTURE_EXIT"
`)
			client := New(nil)
			diagnostics := 0
			client.OnDiagnostic = func(_ context.Context, d Diagnostic) {
				diagnostics++
				if d.Mode() != ModeSingle || d.Attempt() != 1 {
					t.Errorf("unexpected diagnostic mode %s, attempt %d", d.Mode(), d.Attempt())
				}
			}
			err := client.DeleteBranch(t.Context(), config.Repo{Repo: "testorg/project", GHConfigDir: "/fixture/gh"}, "clickvibe/issue-275")
			if tc.wantError == "" {
				if err != nil || diagnostics != 0 {
					t.Fatalf("delete result = %v with %d diagnostics", err, diagnostics)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || diagnostics != 1 {
					t.Fatalf("delete result = %v with %d diagnostics, want %q and one diagnostic", err, diagnostics, tc.wantError)
				}
				if detail := err.Error(); len(detail) > 340 || strings.ContainsAny(detail, "\r\n") || strings.Contains(detail, secret) {
					t.Fatal("delete error was not bounded, folded and redacted")
				}
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			want := "/fixture/gh\napi\n--hostname\ngithub.com\nrepos/testorg/project/git/refs/heads/clickvibe%2Fissue-275\n--method\nDELETE\n--include\n"
			if string(got) != want {
				t.Fatalf("expected one repo-scoped DELETE, got %q", got)
			}
		})
	}
}

// F21: an authenticated proxy's own failure diagnostic survives end to end.
// The capture stays intact (SourceComplete) — the daemon never edits its own
// source — and the credentials the configured proxy injected are redacted
// from the local Error text by the same union spans the egress sweep reuses;
// the intact source rides only Diagnostic.Stderr for the consumer's central
// redaction. The transport record (connection refused) is waitable evidence
// since #491, so the read retried to its three-attempt budget before the
// labeled failure surfaced.
func TestClientProxyFailureRedactsCredentials(t *testing.T) {
	fakeGH(t, `printf 'proxy %s\nconnection refused\n' "$HTTPS_PROXY" >&2
exit 1
`)
	const proxyURL = "http://proxy-user:proxy-secret'fixture@proxy.example:7890"
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	client.Proxy = config.Proxy{URL: proxyURL}
	var d Diagnostic
	client.OnDiagnostic = func(_ context.Context, diag Diagnostic) { d = diag }
	_, err := client.Actor(context.Background(), config.Repo{Repo: "testorg/project"})
	if err == nil || !strings.Contains(err.Error(), "proxy.example:7890 connection refused") {
		t.Fatalf("missing proxy failure detail: %v", err)
	}
	if strings.Contains(err.Error(), "proxy-secret") || strings.Contains(err.Error(), "proxy-user") {
		t.Fatal("GitHub CLI error exposed proxy credentials")
	}
	if !errors.As(err, &d) {
		t.Fatalf("exit failure is not a Diagnostic: %v", err)
	}
	if got := d.StderrState(); got != SourceComplete {
		t.Fatalf("intact capture state = %q, want %q", got, SourceComplete)
	}
	source, complete := d.Stderr()
	if !complete || !strings.Contains(source, proxyURL) {
		t.Fatalf("intact pre-redaction source not handed off: %q (complete=%v)", source, complete)
	}
	if got := d.PersistLabel(); got != "gh mode=read attempt=3 exit=1 stderr=complete class=transient" {
		t.Fatalf("persist label = %q", got)
	}
	for verb, rendered := range map[string]string{"%v": fmt.Sprintf("%v", err), "%+v": fmt.Sprintf("%+v", err)} {
		if strings.Contains(rendered, "proxy-secret") {
			t.Errorf("%s formatting leaked the intact source: %q", verb, rendered)
		}
	}
}

// TestConfiguredProxyCredentialGrammar pins the union-span reading of the
// configured proxy URL grammar with CredentialSpans(text, false) directly:
// the config-validated scheme families match, no username yields no spans,
// percent escapes and apostrophes stay inside the value span, and a
// schemeless form is never guessed at.
func TestConfiguredProxyCredentialGrammar(t *testing.T) {
	for _, tc := range []struct {
		name, url, secret string
		wantSpans         int
	}{
		{"https no username", "http://proxy.example:7890", "", 0},
		{"https plain userinfo", "http://proxy-user:proxy-secret@proxy.example:7890", "proxy-user:proxy-secret", 1},
		{"https escaped userinfo", "http://proxy-user:p%40ss%2Fword@proxy.example:7890", "proxy-user:p%40ss%2Fword", 1},
		{"https apostrophe userinfo", "http://proxy-user:proxy-secret'fixture@proxy.example:7890", "proxy-user:proxy-secret'fixture", 1},
		{"socks5 userinfo", "socks5://u-1:s3cret@proxy.internal:1080", "u-1:s3cret", 1},
		{"socks5h userinfo", "socks5h://u-1:s3cret@proxy.internal:1080", "u-1:s3cret", 1},
		// Schemeless forms never occur through configuration validation and
		// the grammar deliberately does not guess at them.
		{"schemeless not guessed", "proxy-user:proxy-secret@proxy.example:1080", "proxy-user:proxy-secret", 0},
		{"empty", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans := CredentialSpans(tc.url, false)
			if len(spans) != tc.wantSpans {
				t.Fatalf("CredentialSpans = %v, want %d spans", spans, tc.wantSpans)
			}
			if tc.wantSpans == 0 {
				return
			}
			for _, span := range spans {
				if got := tc.url[span.Start:span.End]; got != tc.secret {
					t.Fatalf("span covers %q, want exactly the configured secret %q", got, tc.secret)
				}
			}
			swept := ApplyCredentialSpans(tc.url, spans)
			if strings.Contains(swept, tc.secret) {
				t.Fatalf("union sweep left the configured secret readable: %q", swept)
			}
			if !strings.Contains(swept, redacted) {
				t.Fatalf("union sweep lost the fixed placeholder: %q", swept)
			}
		})
	}
}

// F21 grammar at the capture boundary: with a no-username proxy the echo
// carries nothing sensitive and the evidence stays fully readable; with an
// escaped userinfo the same union spans redact the local summary while the
// intact source still flows to the egress consumer.
func TestClientProxyEchoGrammarBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, proxyURL, secret string
	}{
		{"no username", "http://proxy.example:7890", ""},
		{"escaped userinfo", "http://proxy-user:p%40ss@proxy.example:7890", "p%40ss"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeGH(t, `printf 'could not resolve proxy using %s\n' "$HTTPS_PROXY" >&2
exit 1
`)
			client := New(nil)
			client.Proxy = config.Proxy{URL: tc.proxyURL}
			var d Diagnostic
			client.OnDiagnostic = func(_ context.Context, diag Diagnostic) { d = diag }
			_, err := client.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh", "fixture")
			if err == nil || !strings.Contains(err.Error(), "could not resolve proxy") {
				t.Fatalf("missing proxy diagnosis: %v", err)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("local error exposed the configured credential: %v", err)
			}
			if got := d.StderrState(); got != SourceComplete {
				t.Fatalf("capture state = %q, want %q", got, SourceComplete)
			}
			source, complete := d.Stderr()
			if !complete || !strings.Contains(source, tc.proxyURL) {
				t.Fatalf("intact source not handed off: %q (complete=%v)", source, complete)
			}
		})
	}
}

// F18: cancellation during the read-only backoff keeps the context identity
// (errors.Is deadline), exactly one CLI invocation, and the latest bounded
// redacted stderr — locally in Error() and, intact and pre-redaction, only
// through Diagnostic.Stderr.
func TestReadOnlyBackoffCancellationPreservesRedactedStderr(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: temporary response (HTTP 503), Bearer syntheticBackoffCredential\n' >&2
exit 1
`)
	attemptFailed := make(chan struct{}, 1)
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) {
		events = append(events, d)
		select {
		case attemptFailed <- struct{}{}:
		default:
		}
	}
	c.retryDelays = &[2]time.Duration{5 * time.Second, 5 * time.Second}
	// Land the deadline only after the first attempt has fully failed (the
	// egress callback fires once its capture is complete) and the loop is
	// inside the 5s backoff wait: a fixed 350ms budget raced process spawn
	// latency, and on macOS it regularly fired before the fake gh had even
	// recorded the invocation.
	wc := newWindowContext()
	go func() {
		select {
		case <-attemptFailed:
		case <-time.After(10 * time.Second):
			t.Error("first read attempt never surfaced its diagnostic")
		}
		time.Sleep(50 * time.Millisecond) // let the loop enter the backoff wait
		wc.expire()
	}()
	_, err := c.Actor(wc, config.Repo{Repo: "testorg/project"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded identity, got %v", err)
	}
	if n := callCount(t, counter); n != 1 {
		t.Fatalf("backoff cancellation produced %d CLI invocations, want exactly 1", n)
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 503") {
		t.Errorf("backoff cancellation lost the last attempt's stderr: %v", err)
	}
	if strings.Contains(msg, "syntheticBackoffCredential") {
		t.Errorf("cancellation error leaked the credential: %v", err)
	}
	if runes := len([]rune(msg)); runes > stderrSummaryLimit+128 {
		t.Errorf("cancellation error is unbounded: %d runes", runes)
	}
	if rendered := fmt.Sprintf("%+v", err); strings.Contains(rendered, "syntheticBackoffCredential") {
		t.Errorf("ordinary formatting leaked the raw source: %q", rendered)
	}
	if len(events) != 2 {
		t.Fatalf("egress produced %d events, want the failed attempt plus the abort", len(events))
	}
	attempt, ok := events[0].(*commandError)
	if !ok {
		t.Fatalf("event 0 is %T, want *commandError", events[0])
	}
	if attempt.Mode() != ModeRead || attempt.Attempt() != 1 {
		t.Errorf("attempt event lost its structured source: %s/%d", attempt.Mode(), attempt.Attempt())
	}
	if code, exited := attempt.ExitCode(); !exited || code != 1 {
		t.Errorf("attempt exit = (%d, %v), want (1, true)", code, exited)
	}
	if attempt.Cancelled() != nil {
		t.Error("attempt event must not carry a cancellation")
	}
	if got, complete := attempt.Stderr(); !complete ||
		!strings.Contains(got, "HTTP 503") || !strings.Contains(got, "syntheticBackoffCredential") {
		t.Errorf("complete pre-redaction source not handed off: %q (complete=%v)", got, complete)
	}
	var abort *cliFailure
	if !errors.As(err, &abort) {
		t.Fatalf("returned error chain lost the typed cancellation: %v", err)
	}
	if abort != events[1] {
		t.Fatalf("returned cancellation %v differs from the reported abort event", err)
	}
	if !errors.Is(abort.Cancelled(), context.DeadlineExceeded) {
		t.Errorf("abort event lost the deadline cause: %v", abort.Cancelled())
	}
	if got, complete := abort.Stderr(); !complete || !strings.Contains(got, "HTTP 503") {
		t.Errorf("abort event lost the intact last-attempt source: %q (complete=%v)", got, complete)
	}
	if got := abort.PersistLabel(); got != "gh mode=read attempt=1 cancel=deadline exit=1 stderr=complete" {
		t.Errorf("persist label = %q, want the deterministic classification without stderr material", got)
	}
}

// F18: a write killed in flight keeps the context identity, is never
// replayed, keeps a redacted bounded stderr in Error(), and never hands the
// partial capture off as a complete source — in the error, its formatting,
// or its persistence label.
func TestInFlightWriteCancellationKeepsContextIdentityAndPrivacy(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	ready := counter + ".ready"
	t.Setenv("INFLIGHT_CANCEL_READY", ready)
	countingGH(t, counter, `if [ "$1 $2 $3 $4" = "api --hostname github.com repos/testorg/project/pulls/17/merge" ]; then
  printf 'gh: merge conflict after token ghs_SECRETVALUE0123456789' >&2
  : > "$INFLIGHT_CANCEL_READY"
  sleep 5
  exit 1
fi
exit 31
`)
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { events = append(events, d) }
	// Land the deadline only once the fake gh has written its stderr and is
	// parked in sleep: a fixed 300ms budget raced process spawn latency, and
	// on macOS it regularly fired before the fake gh had even recorded the
	// invocation.
	wc := newWindowContext()
	fireWhenFileAppears(t, ready, wc.expire)
	err := c.MergePR(wc, config.Repo{Repo: "testorg/project"}, 17, "exact-head")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded identity, got %v", err)
	}
	if n := callCount(t, counter); n != 1 {
		t.Fatalf("write replayed %d times, want exactly 1", n)
	}
	msg := err.Error()
	if !strings.Contains(msg, "merge conflict") || !strings.Contains(msg, "[REDACTED]") {
		t.Fatalf("in-flight cancellation lost the redacted captured stderr: %v", err)
	}
	if strings.Contains(msg, "ghs_SECRETVALUE0123456789") {
		t.Fatalf("cancellation error leaked the credential: %v", err)
	}
	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("%v", err), "%+v": fmt.Sprintf("%+v", err), "%q": fmt.Sprintf("%q", err),
	} {
		if strings.Contains(rendered, "ghs_SECRETVALUE0123456789") {
			t.Errorf("%s formatting leaked the raw in-memory source: %q", verb, rendered)
		}
	}
	var d Diagnostic
	if !errors.As(err, &d) {
		t.Fatalf("returned error is not a Diagnostic: %v", err)
	}
	if code, exited := d.ExitCode(); exited || code != 0 {
		t.Errorf("killed process reported exit (%d, %v), want none", code, exited)
	}
	if !errors.Is(d.Cancelled(), context.DeadlineExceeded) {
		t.Errorf("diagnostic lost the deadline cause: %v", d.Cancelled())
	}
	if got := d.StderrState(); got != SourceTruncated {
		t.Errorf("in-flight capture state = %q, want %q", got, SourceTruncated)
	}
	if source, complete := d.Stderr(); complete || source != "" {
		t.Errorf("partial source handed off as complete: %q", source)
	}
	if got := d.PersistLabel(); got != "gh mode=single-shot attempt=1 cancel=deadline exit=none stderr=truncated" {
		t.Errorf("persist label = %q, want the deterministic classification without stderr material", got)
	}
	if len(events) != 1 || events[0] != d {
		t.Fatalf("egress produced %d events, want exactly the returned in-flight failure", len(events))
	}
}

func TestOversizedStderrIsLabelledTruncatedNotHandedOff(t *testing.T) {
	fakeGH(t, `printf 'gh: %09000d\n' 0 >&2
exit 1
`)
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { events = append(events, d) }
	_, err := c.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh", "api", "x")
	if err == nil {
		t.Fatal("exit failure must surface as an error")
	}
	if !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("oversized stderr was not bounded in Error(): %q", err.Error())
	}
	var d Diagnostic
	if !errors.As(err, &d) {
		t.Fatalf("exit failure is not a Diagnostic: %v", err)
	}
	if got := d.StderrState(); got != SourceTruncated {
		t.Fatalf("oversized capture state = %q, want %q", got, SourceTruncated)
	}
	if _, complete := d.Stderr(); complete {
		t.Fatal("oversized capture handed off as a complete source")
	}
	if got := d.PersistLabel(); got != "gh mode=single-shot attempt=1 exit=1 stderr=truncated class=permanent" {
		t.Fatalf("persist label = %q", got)
	}
	if len(events) != 1 {
		t.Fatalf("egress produced %d events, want 1", len(events))
	}
}

func TestCheckGate(t *testing.T) {
	for _, tc := range []struct {
		name, status, raw, job   string
		empty, green, pending, e bool
	}{
		{"green result", "CLEAN", `[{"bucket":"pass"}]`, "", false, true, false, false},
		{"reported failure", "CLEAN", `[{"bucket":"fail"}]`, "", false, false, false, false},
		{"still running", "CLEAN", `[{"bucket":"pending"}]`, "", false, false, true, false},
		{"required contexts missing", "BLOCKED", "", "", true, false, true, false},
		{"no required contexts", "CLEAN", "", "", true, true, false, false},
		{"malformed evidence", "CLEAN", "garbage", "", false, false, false, true},
		{"check in progress on unstable PR", "UNSTABLE", "", "IN_PROGRESS", true, false, true, false},
		{"required failure while another check runs", "UNSTABLE", `[{"bucket":"fail"}]`, "IN_PROGRESS", false, false, false, false},
		{"unstable after all checks complete", "UNSTABLE", "", "COMPLETED", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, err := checkGate(tc.status, []byte(tc.raw), tc.empty, []merge.CheckEvidence{{Status: tc.job}})
			if green != tc.green || pending != tc.pending || (err != nil) != tc.e {
				t.Fatalf("got green=%v pending=%v error=%v", green, pending, err)
			}
		})
	}
}

func fakeGH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestListIssuesGetsNativeCrossRepoDependencies(t *testing.T) {
	fakeGH(t, `case "$4" in
  repos/testorg/project/issues)
    echo '[[{"number":113,"state":"open","created_at":"2026-12-01T00:00:01Z","title":"a"}]]';;
  repos/testorg/project/issues/113/dependencies/blocked_by)
    echo '[[{"number":17,"state":"open","repository_url":"https://api.github.com/repos/Other/Service"}]]';;
  *)
    exit 31;;
esac
`)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	issues, err := New(nil).ListIssues(context.Background(), config.Repo{Repo: "testorg/project"}, since)
	if err != nil || len(issues) != 1 || strings.Join(issues[0].Dependencies, ",") != "other/service#17" {
		t.Fatalf("unexpected discovery evidence: issues=%+v err=%v", issues, err)
	}
}

func TestGetIssueDoesNotQueryDependencies(t *testing.T) {
	// Only the base issue endpoint is served: any /dependencies/blocked_by
	// request would fall through to the failing wildcard case.
	fakeGH(t, `case "$4" in
  repos/testorg/project/issues/113)
    echo '{"number":113,"state":"open","created_at":"2026-12-01T00:00:01Z","title":"a"}';;
  *) exit 31;;
esac
`)
	issue, err := New(nil).GetIssue(context.Background(), config.Repo{Repo: "testorg/project"}, "#113")
	if err != nil || issue.Number != 113 || issue.State != "open" || len(issue.Dependencies) != 0 {
		t.Fatalf("unexpected issue: issue=%+v err=%v", issue, err)
	}
}

func TestCloseIssueSendsSinglePatchToSourceRepo(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `
[ "$#" -eq 10 ] &&
[ "$*" = 'api --hostname github.com repos/Source/Project/issues/113 --method PATCH -f state=closed -f state_reason=completed' ] &&
[ "$GH_CONFIG_DIR" = /cfg/source ] || { echo 'unexpected GitHub CLI invocation' >&2; exit 31; }
printf '%s\n' '{"number":113,"state":"closed","state_reason":"completed"}'
`)
	repo := config.Repo{Repo: "Source/Project", GHConfigDir: "/cfg/source"}
	if err := New(nil).CloseIssue(t.Context(), repo, 113); err != nil {
		t.Fatal(err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("close issue called gh %d times, want 1", calls)
	}
}

func TestCloseIssueRejectsInvalidTargets(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, "exit 0\n")
	client := New(nil)
	for _, tc := range []struct {
		name   string
		repo   string
		number int
	}{
		{"invalid repository", "testorg/..", 113},
		{"zero issue number", "testorg/project", 0},
		{"negative issue number", "testorg/project", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := client.CloseIssue(t.Context(), config.Repo{Repo: tc.repo}, tc.number); err == nil {
				t.Fatal("invalid issue target accepted")
			}
		})
	}
	if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid targets should never invoke gh, stat error = %v", err)
	}
}

func TestCloseIssueNeverRetriesTransientFailure(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: server unavailable (HTTP 503)\nAuthorization: Bearer ghs_CLOSEISSUESECRET\n%0300d\n' 0 >&2
exit 1
`)
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	err := client.CloseIssue(t.Context(), config.Repo{Repo: "testorg/project"}, 113)
	var cliErr *commandError
	if !errors.As(err, &cliErr) || !cliErr.retryable() {
		t.Fatalf("want a wrapped transient GitHub CLI error, got %v", err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("close issue called gh %d times after transient failure, want 1", calls)
	}
	msg := err.Error()
	if !strings.Contains(msg, "close issue testorg/project#113") ||
		!strings.Contains(msg, "server unavailable (HTTP 503) Authorization: Bearer [REDACTED]") {
		t.Fatalf("error lost issue context or safe diagnostic: %q", msg)
	}
	if strings.Contains(msg, "CLOSEISSUESECRET") || strings.ContainsAny(msg, "\r\n\t") {
		t.Fatalf("error exposed a secret or retained raw whitespace")
	}
	if len([]rune(cliErr.detail)) != stderrSummaryLimit+len("...") || !strings.HasSuffix(msg, "...") {
		t.Fatalf("error diagnostic was not truncated at the summary limit: %q", msg)
	}
}

// TestCLIDeadlinePreservesStderr pins the deadline contract across read and
// single-shot operations: the typed cancellation keeps the context identity
// and its operation (mode/attempt), folds the latest captured stderr — proxy
// userinfo included — into the bounded redacted single-line summary, and
// never replays the invocation inside the deadline window.
func TestCLIDeadlinePreservesStderr(t *testing.T) {
	for _, tc := range []struct {
		name, method, mode, prefix string
		call                       func(*Client, context.Context, config.Repo) error
	}{
		{"close issue", "PATCH", ModeSingle, "close issue testorg/project#113", func(c *Client, ctx context.Context, repo config.Repo) error {
			return c.CloseIssue(ctx, repo, 113)
		}},
		{"read actor", "GET", ModeRead, "github: resolve actor for testorg/project", func(c *Client, ctx context.Context, repo config.Repo) error {
			_, err := c.Actor(ctx, repo)
			return err
		}},
		{"read merged commit", "GET", ModeRead, "read merged commit", func(c *Client, ctx context.Context, repo config.Repo) error {
			_, err := c.GetCommit(ctx, repo, mergedOID)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			ready := counter + ".ready"
			t.Setenv("EXPECTED_METHOD", tc.method)
			t.Setenv("CLI_DEADLINE_READY", ready)
			countingGH(t, counter, `[ "$5 $6" = "--method $EXPECTED_METHOD" ] || exit 31
printf 'gh: connection reset while calling %s\nAuthorization: Bearer short-secret\nghp_FIXTURE_TOKEN\nproxy %s\n%0300d\n' "$6" "$HTTPS_PROXY" 0 >&2
: > "$CLI_DEADLINE_READY"
exec sleep 30
`)
			c := New(nil)
			c.Proxy = config.Proxy{URL: "http://proxy-user:proxy-secret@proxy.example:7890"}
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			// Land the deadline only once the fake gh has written its stderr
			// and is parked in exec sleep: a fixed 500ms budget raced process
			// spawn latency, and on macOS it regularly fired before the fake
			// gh had even recorded the invocation.
			wc := newWindowContext()
			fireWhenFileAppears(t, ready, wc.expire)

			err := tc.call(c, wc, config.Repo{Repo: "testorg/project"})
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Fatalf("want context deadline exceeded, got %v", err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("deadline produced %d calls, want 1", calls)
			}
			var abort *cliFailure
			if !errors.As(err, &abort) {
				t.Fatalf("deadline error lost its typed cancellation diagnostic: %v", err)
			}
			if abort.Mode() != tc.mode || abort.Attempt() != 1 {
				t.Errorf("deadline error lost its operation: mode=%s attempt=%d", abort.Mode(), abort.Attempt())
			}
			if !errors.Is(abort.Cancelled(), context.DeadlineExceeded) {
				t.Errorf("cancellation diagnostic lost the deadline cause: %v", abort.Cancelled())
			}
			wantSummary := "gh: connection reset while calling " + tc.method +
				" Authorization: Bearer [REDACTED] [REDACTED] proxy http://[REDACTED]@proxy.example:7890 "
			summary, ok := strings.CutPrefix(err.Error(),
				tc.prefix+": gh "+tc.mode+" attempt 1 interrupted: context deadline exceeded (captured stderr: ")
			if !ok || !strings.HasSuffix(summary, ")") ||
				!strings.HasPrefix(strings.TrimSuffix(summary, ")"), wantSummary) ||
				len([]rune(strings.TrimSuffix(summary, ")"))) != stderrSummaryLimit+len("...") ||
				!strings.HasSuffix(summary, "...)") {
				t.Fatal("deadline error lost its operation or bounded, sanitized CLI diagnostic")
			}
			if strings.ContainsAny(summary, "\r\n\t") ||
				strings.Contains(summary, "short-secret") || strings.Contains(summary, "FIXTURE_TOKEN") ||
				strings.Contains(summary, "proxy-user") || strings.Contains(summary, "proxy-secret") {
				t.Fatal("deadline error retained raw whitespace or exposed credentials")
			}
		})
	}
}

func TestGetIssueWithDependenciesGetsNativeCrossRepoDependencies(t *testing.T) {
	fakeGH(t, `case "$4" in
  repos/testorg/project/issues/113)
    echo '{"number":113,"state":"open","created_at":"2026-12-01T00:00:01Z","title":"a"}';;
  repos/testorg/project/issues/113/dependencies/blocked_by)
    echo '[[{"number":17,"state":"open","repository_url":"https://api.github.com/repos/Other/Service"}]]';;
  *) exit 31;;
esac
`)
	issue, err := New(nil).GetIssueWithDependencies(context.Background(), config.Repo{Repo: "testorg/project"}, "#113")
	if err != nil || issue.Number != 113 || strings.Join(issue.Dependencies, ",") != "other/service#17" {
		t.Fatalf("unexpected dependencies: issue=%+v err=%v", issue, err)
	}
	// Closed issues must not trigger a dependency query: the blocked_by
	// endpoint stays unserved and would exit 31 if requested.
	fakeGH(t, `case "$4" in
  repos/testorg/project/issues/113)
    echo '{"number":113,"state":"closed"}';;
  *) exit 31;;
esac
`)
	issue, err = New(nil).GetIssueWithDependencies(context.Background(), config.Repo{Repo: "testorg/project"}, "#113")
	if err != nil || issue.State != "closed" || len(issue.Dependencies) != 0 {
		t.Fatalf("unexpected closed issue: issue=%+v err=%v", issue, err)
	}
}

func TestGetIssueWithDependenciesPreservesResolvedCrossRepoConfig(t *testing.T) {
	// Both the base fetch and the dependency query must run under the
	// resolver-provided repository config (its GH_CONFIG_DIR credentials
	// routing), not the originally configured repo; the slug follows the
	// referenced name.
	fakeGH(t, `case "$4 $GH_CONFIG_DIR" in
  "repos/other/service/issues/17 /cfg/other")
    echo '{"number":17,"state":"open","created_at":"2026-12-01T00:00:01Z","title":"x"}';;
  "repos/other/service/issues/17/dependencies/blocked_by /cfg/other")
    echo '[[{"number":5,"state":"open","repository_url":"https://api.github.com/repos/Other/Service"}]]';;
  *) exit 31;;
esac
`)
	resolve := func(_ context.Context, _ string) (config.Repo, error) {
		return config.Repo{Repo: "Other/Service", GHConfigDir: "/cfg/other"}, nil
	}
	issue, err := New(resolve).GetIssueWithDependencies(context.Background(), config.Repo{Repo: "testorg/project"}, "other/service#17")
	if err != nil || issue.Repo != "other/service" || strings.Join(issue.Dependencies, ",") != "other/service#5" {
		t.Fatalf("unexpected cross-repo issue: issue=%+v err=%v", issue, err)
	}
}

const mergedOID = "d1ce5edcd1ce5edcd1ce5edcd1ce5edcd1ce5edc"

func TestGetPRReportsMergedCommitOID(t *testing.T) {
	repo := config.Repo{Repo: "testorg/project"}
	mergedSnapshot := fmt.Sprintf(`{"number":17,"url":"https://example.test/pull/17","state":"MERGED","title":"Candidate title","body":"","headRefName":"candidate","headRefOid":"head-sha","baseRefName":"main","baseRefOid":"base-sha","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","isDraft":false,"isCrossRepository":false,"mergeCommit":{"oid":"%s"},"statusCheckRollup":[]}`, mergedOID)
	fakeGH(t, `case "$1 $2" in
  "pr view")
    case "$*" in *mergeCommit*) ;; *) exit 32;; esac
    printf '%s\n' "$MERGED_SNAPSHOT";;
  "pr checks") printf '%s\n' '[{"bucket":"pass"}]';;
  *) exit 31;;
esac
`)
	t.Setenv("MERGED_SNAPSHOT", mergedSnapshot)
	pr, err := New(nil).GetPR(context.Background(), repo, 17)
	if err != nil || pr.State != "merged" || pr.MergeCommitOID != mergedOID {
		t.Fatalf("merged PR snapshot = %+v, error = %v", pr, err)
	}
	// Open PRs report a null mergeCommit; the OID stays empty.
	openSnapshot := strings.Replace(mergedSnapshot, `"state":"MERGED"`, `"state":"OPEN"`, 1)
	openSnapshot = strings.Replace(openSnapshot, `"mergeCommit":{"oid":"`+mergedOID+`"}`, `"mergeCommit":null`, 1)
	t.Setenv("MERGED_SNAPSHOT", openSnapshot)
	pr, err = New(nil).GetPR(context.Background(), repo, 17)
	if err != nil || pr.State != "open" || pr.MergeCommitOID != "" {
		t.Fatalf("open PR snapshot = %+v, error = %v", pr, err)
	}
}

func TestGetCommitReadsExactCommitIdentityAndOrderedParents(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	const baseSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	countingGH(t, counter, `case "$4" in
  repos/testorg/project/git/commits/$COMMIT_OID)
    [ "$5 $6" = "--method GET" ] || { echo 'commit read must be a GET' >&2; exit 32; }
    printf '{"sha":"%s","parents":[{"sha":"%s"},{"sha":"%s"}]}' "$COMMIT_OID" "$COMMIT_BASE" "$COMMIT_HEAD";;
  *) exit 31;;
esac
`)
	t.Setenv("COMMIT_OID", mergedOID)
	t.Setenv("COMMIT_BASE", baseSHA)
	t.Setenv("COMMIT_HEAD", headSHA)
	commit, err := New(nil).GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, mergedOID)
	if err != nil || commit.SHA != mergedOID || strings.Join(commit.Parents, ",") != baseSHA+","+headSHA {
		t.Fatalf("merged commit evidence = %+v, error = %v", commit, err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("exact commit GET invoked gh %d times, want 1", calls)
	}
}

func TestGetCommitRejectsInvalidTargetsAndIdentity(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	const otherOID = "0000000000000000000000000000000000000000"
	const parentlessOID = "0123456789abcdef0123456789abcdef01234567"
	const secretOID = "fedcba9876543210fedcba9876543210fedcba98"
	const secretResponse = "ghp_SECRETcredentialzz"
	countingGH(t, counter, `case "$*" in
  *git/commits/$MISMATCH_OID*)
    printf '{"sha":"%s","parents":[]}' "$OTHER_OID";;
  *git/commits/$PARENTLESS_OID*)
    printf '{"sha":"%s","parents":[{"sha":""}]}' "$PARENTLESS_OID";;
  *git/commits/$SECRET_OID*)
    printf '{"sha":"%s","parents":[]}' "$SECRET_RESPONSE";;
  *) exit 31;;
esac
`)
	t.Setenv("MISMATCH_OID", mergedOID)
	t.Setenv("OTHER_OID", otherOID)
	t.Setenv("PARENTLESS_OID", parentlessOID)
	t.Setenv("SECRET_OID", secretOID)
	t.Setenv("SECRET_RESPONSE", secretResponse)
	client := New(nil)
	// Malformed identifiers are refused before any transport call.
	if _, err := client.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, ""); err == nil ||
		!strings.Contains(err.Error(), "not a full Git OID") {
		t.Fatalf("empty merged commit oid accepted: %v", err)
	}
	if _, err := client.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, "short"); err == nil ||
		!strings.Contains(err.Error(), "not a full Git OID") {
		t.Fatalf("malformed merged commit oid accepted: %v", err)
	}
	if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malformed oids should never invoke gh, stat error = %v", err)
	}
	if _, err := client.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, mergedOID); err == nil ||
		!strings.Contains(err.Error(), "other than the requested merged commit") {
		t.Fatalf("different commit identity accepted: %v", err)
	}
	if _, err := client.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, parentlessOID); err == nil ||
		!strings.Contains(err.Error(), "malformed parent identifier") {
		t.Fatalf("empty parent SHA accepted: %v", err)
	}
	// A credential-shaped response field must never be echoed back: the wire
	// integrity failure carries only the safe mismatch context.
	_, err := client.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, secretOID)
	if err == nil || !strings.Contains(err.Error(), "other than the requested merged commit") {
		t.Fatalf("secret-shaped response mishandled: %v", err)
	}
	if strings.Contains(err.Error(), secretResponse) {
		t.Fatal("error echoed an untrusted response credential")
	}
}

func TestGetCommitRetriesTransientReadButNeverReplaysPermanent404(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$n" -eq 1 ]; then printf 'gh: server error (HTTP 502)\n' >&2; exit 1; fi
printf 'gh: Not Found (HTTP 404)\n' >&2
exit 1
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	// A well-formed but nonexistent OID exercises the read path itself.
	_, err := c.GetCommit(context.Background(), config.Repo{Repo: "testorg/project"}, "0123456789abcdef0123456789abcdef01234567")
	if err == nil {
		t.Fatal("missing merged-commit evidence must surface as an error, never as an empty result")
	}
	if !strings.Contains(err.Error(), "read merged commit") || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("error lost the operation context or safe diagnostic: %q", err)
	}
	// The first attempt fails transiently and is retried; the retry's 404 is
	// permanent, stops the read-only budget, and still surfaces as an error —
	// a missing commit never degrades into a success-shaped answer.
	if calls := callCount(t, counter); calls != 2 {
		t.Fatalf("commit GET attempts = %d, want 2", calls)
	}
}

func TestMergeUsesExactHeadAndRequiresMergedReceipt(t *testing.T) {
	fakeGH(t, `case "$*" in
  *"repos/testorg/project/pulls/17/merge --method PUT -f sha=exact-head"*)
    printf '{"sha":"merge-sha","merged":%s}\n' "$MOCK_MERGED";;
  *) exit 31;;
esac
`)
	c := New(nil)
	repo := config.Repo{Repo: "testorg/project"}
	t.Setenv("MOCK_MERGED", "false")
	if err := c.MergePR(context.Background(), repo, 17, "exact-head"); err == nil {
		t.Fatal("non-merging receipt advanced the task")
	}
	t.Setenv("MOCK_MERGED", "true")
	if err := c.MergePR(context.Background(), repo, 17, "exact-head"); err != nil {
		t.Fatal(err)
	}
}

func TestPRReadsAndUpdatesMarkdownBody(t *testing.T) {
	fakeGH(t, `case "$1 $2" in
  "pr view")
    case "$*" in *number,url,title,body,*) ;; *) exit 32;; esac
    printf '%s\n' '{"number":17,"url":"https://example.test/pull/17","state":"OPEN","title":"Candidate title","body":"Compatibility note\n\n- Test passed","headRefName":"candidate","headRefOid":"head","baseRefName":"main","baseRefOid":"base","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}';;
  "pr checks") printf '%s\n' '[{"bucket":"pass"}]';;
  "pr edit")
    [ "$#" -eq 6 ] && [ "$3" = 17 ] && [ "$4" = --repo ] &&
    [ "$5" = testorg/project ] && [ "$6" = "--body=$EXPECTED_BODY" ];;
  *) exit 31;;
esac
`)
	const body = "Compatibility note\n\n- Test passed"
	t.Setenv("EXPECTED_BODY", body)
	c := New(nil)
	repo := config.Repo{Repo: "testorg/project"}
	pr, err := c.GetPR(t.Context(), repo, 17)
	if err != nil || pr.Title != "Candidate title" || pr.Body != body || !pr.ChecksGreen {
		t.Fatalf("GitHub PR snapshot = %+v, error = %v", pr, err)
	}
	if err := c.UpdatePRBody(t.Context(), repo, pr.Number, body); err != nil {
		t.Fatal(err)
	}
}

// TestGetPRLifecycleUsesNarrowMergeEvidenceRead proves the merging-phase
// lifecycle read-back stays the upstream narrow projection plus only the
// reported mergeCommit: no body, no mergeability or gate state and no
// required-checks query — full CI evidence stays reserved for the live merge
// guard. A merged snapshot yields the merge-commit evidence the reviewed
// ordered-parent proof consumes; an open snapshot keeps the OID empty.
func TestGetPRLifecycleUsesNarrowMergeEvidenceRead(t *testing.T) {
	repo := config.Repo{Repo: "testorg/project"}
	mergedSnapshot := fmt.Sprintf(`{"number":17,"url":"https://example.test/pull/17","state":"MERGED","headRefName":"candidate","headRefOid":"head-sha","baseRefName":"main","baseRefOid":"base-sha","isCrossRepository":false,"mergeCommit":{"oid":"%s"}}`, mergedOID)
	fakeGH(t, `if [ "$1 $2" = "pr view" ]; then
  case "$*" in
    *body*|*mergeable*|*mergeStateStatus*|*statusCheckRollup*) echo "lifecycle read must stay narrow: $*" >&2; exit 33;;
    *number,url,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,mergeCommit*)
      printf '%s\n' "$LIFECYCLE_SNAPSHOT";;
    *) echo "unexpected pr view fields: $*" >&2; exit 32;;
  esac
  exit 0
fi
if [ "$1 $2" = "pr checks" ]; then
  echo "lifecycle read-back must not query required checks" >&2
  exit 34
fi
echo "unexpected call: $*" >&2
exit 31
`)
	t.Setenv("LIFECYCLE_SNAPSHOT", mergedSnapshot)
	c := New(nil)
	pr, err := c.GetPRLifecycle(context.Background(), repo, 17)
	if err != nil || pr.State != "merged" || pr.MergeCommitOID != mergedOID ||
		pr.HeadSHA != "head-sha" || pr.BaseBranch != "main" || pr.Body != "" || !pr.SameRepositoryHead {
		t.Fatalf("narrow lifecycle merged snapshot = %+v, error = %v", pr, err)
	}
	for _, snapshot := range []string{
		strings.Replace(mergedSnapshot, `"isCrossRepository":false,`, "", 1),
		strings.Replace(mergedSnapshot, `"isCrossRepository":false`, `"isCrossRepository":null`, 1),
	} {
		t.Setenv("LIFECYCLE_SNAPSHOT", snapshot)
		pr, err := c.GetPRLifecycle(t.Context(), repo, 17)
		if err != nil || pr.State != "merged" || pr.SameRepositoryHead {
			t.Fatalf("missing repository evidence must preserve lifecycle state without authorizing cleanup: %+v (%v)", pr, err)
		}
	}
	// Open PRs report a null mergeCommit; the OID stays empty.
	openSnapshot := strings.Replace(mergedSnapshot, `"state":"MERGED"`, `"state":"OPEN"`, 1)
	openSnapshot = strings.Replace(openSnapshot, `"mergeCommit":{"oid":"`+mergedOID+`"}`, `"mergeCommit":null`, 1)
	t.Setenv("LIFECYCLE_SNAPSHOT", openSnapshot)
	pr, err = c.GetPRLifecycle(context.Background(), repo, 17)
	if err != nil || pr.State != "open" || pr.MergeCommitOID != "" {
		t.Fatalf("narrow lifecycle open snapshot = %+v, error = %v", pr, err)
	}
}

func TestPRLifecycleRejectsCrossRepositoryHead(t *testing.T) {
	fakeGH(t, `[ "$1 $2" = "pr view" ] || exit 31
printf '%s\n' '{"number":17,"url":"https://example.test/pull/17","state":"MERGED","headRefName":"candidate","headRefOid":"head","baseRefName":"main","baseRefOid":"base","isCrossRepository":true}'
`)
	c := New(nil)
	if _, err := c.GetPRLifecycle(t.Context(), config.Repo{Repo: "testorg/project"}, 17); err == nil ||
		!strings.Contains(err.Error(), "PR #17 head belongs to a different repository") {
		t.Fatalf("cross-repository PR identity was not rejected: %v", err)
	}
}

// countingGH installs a fake gh that records every invocation in the file
// given by $RETRY_COUNTER_FILE. body runs after the counter is bumped.
func countingGH(t *testing.T, counter string, body string) {
	t.Helper()
	fakeGH(t, `n=0
[ -f "$RETRY_COUNTER_FILE" ] && n=$(cat "$RETRY_COUNTER_FILE")
n=$((n+1))
echo "$n" > "$RETRY_COUNTER_FILE"
`+body)
	t.Setenv("RETRY_COUNTER_FILE", counter)
}

func callCount(t *testing.T, counter string) int {
	t.Helper()
	raw, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read call counter: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse call counter %q: %v", raw, err)
	}
	return n
}

func TestReadOnlyRetriesTransientHTTPThenRecovers(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$1 $2 $3 $4" = "api --hostname github.com user" ]; then
  if [ "$n" -eq 1 ]; then printf 'gh: server error (HTTP 502)\n' >&2; exit 1; fi
  printf 'octocat\n'
  exit 0
fi
exit 31
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	login, err := c.Actor(context.Background(), config.Repo{Repo: "testorg/project"})
	if err != nil || login != "octocat" {
		t.Fatalf("actor = %q, error = %v", login, err)
	}
	if calls := callCount(t, counter); calls != 2 {
		t.Fatalf("transient HTTP 502 recovered after %d calls, want 2", calls)
	}
}

func TestViewPRRetriesTransientGraphQLThenRecovers(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$1 $2 $3" = "pr view 17" ] || exit 31
if [ "$n" -eq 1 ]; then
  printf 'GraphQL: Something went wrong\n while executing\t your query (request ID ABCD:1234)\n' >&2
  exit 1
fi
printf '%s\n' '{"number":17,"url":"https://github.com/testorg/project/pull/17","headRefName":"candidate","headRefOid":"headsha","baseRefName":"main","baseRefOid":"basesha"}'
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	pr, err := c.viewPR(t.Context(), config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
	if calls := callCount(t, counter); calls != 2 || err != nil || pr.HeadRefOid != "headsha" {
		t.Fatalf("viewPR after %d calls returned head %q and error %v; want recovery on call 2", calls, pr.HeadRefOid, err)
	}
}

func TestViewPRTransientGraphQLFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancelAt int
		calls    int
	}{
		{name: "exhaustion", calls: 3},
		{name: "cancel on second attempt", cancelAt: 2, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGraphQLFailureGH(t, counter, "pr view 17 --repo testorg/project --json "+prLifecycleFields)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			c.OnDiagnostic = func(_ context.Context, d Diagnostic) {
				// Cancel when a retried command has produced its exit evidence.
				if d.Attempt() == tc.cancelAt && d.Cancelled() == nil {
					cancel()
				}
			}
			_, err := c.viewPR(ctx, config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
			if calls := callCount(t, counter); calls != tc.calls {
				t.Fatalf("pr view ran %d times, want %d (err=%v)", calls, tc.calls, err)
			}
			if errors.Is(err, context.Canceled) != (tc.cancelAt > 0) {
				t.Fatalf("unexpected cancellation identity: %v", err)
			}
			if err == nil || !strings.HasPrefix(err.Error(), "read PR #17: ") {
				t.Fatalf("missing PR read phase: %v", err)
			}
			assertGraphQLFailure(t, err, ModeRead, tc.calls)
		})
	}
}

func TestViewPRCancellationDuringGraphQLRetry(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	ready := counter + ".ready"
	t.Setenv("RETRY_READY", ready)
	countingGH(t, counter, `
if [ "$n" -eq 1 ]; then
  printf 'GraphQL: Something went wrong\r\n while executing\t your query (request ID ABCD:1234)\nAuthorization: Bearer ghs_GRAPHQLFIXTURE\n%0300d\n' 0 >&2
  exit 1
fi
: > "$RETRY_READY"
exec sleep 20
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := os.Stat(ready); err == nil {
					cancel()
					return
				}
			}
		}
	}()

	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	var cancellations []Diagnostic
	var publishedDetail string
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) {
		if d.Cancelled() != nil {
			cancellations = append(cancellations, d)
			publishedDetail = d.Error()
		}
	}
	_, err := c.viewPR(ctx, config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
	if calls := callCount(t, counter); calls != 2 || !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancellation after two invocations, got %d invocations and %v", calls, err)
	}
	var d Diagnostic
	if !errors.As(err, &d) || d.Cancelled() != context.Canceled {
		t.Fatalf("missing typed cancellation: %v", err)
	}
	if len(cancellations) != 1 || cancellations[0] != d || publishedDetail != d.Error() {
		t.Fatalf("want one cancellation event matching the returned diagnostic, got %v for %v", cancellations, err)
	}
	if label := d.PersistLabel(); label != "gh mode=read attempt=2 cancel=canceled exit=none stderr=unavailable" {
		t.Fatalf("unexpected interrupted attempt metadata: %s", label)
	}
	if src, complete := d.Stderr(); src != "" || complete {
		t.Fatal("interrupted attempt should have no stderr source")
	}
	const prefix = "GraphQL: Something went wrong while executing your query (request ID ABCD:1234) Authorization: Bearer [REDACTED] "
	wantSummary := prefix + strings.Repeat("0", stderrSummaryLimit-len(prefix)) + "..."
	if !strings.Contains(publishedDetail, wantSummary) ||
		strings.ContainsAny(publishedDetail, "\r\n\t") ||
		strings.Contains(publishedDetail, "ghs_GRAPHQLFIXTURE") ||
		len([]rune(publishedDetail)) > stderrSummaryLimit+128 {
		t.Fatal("cancellation lost the bounded, redacted single-line GraphQL cause")
	}
}

func TestViewPRGraphQLHTTP4xxDoesNotRetry(t *testing.T) {
	// A 429 is a rate limit now: the shared classifier calls it waitable, so
	// this pure read retries it within the budget (see the 429 test below).
	for _, status := range []string{"401", "403", "422", "499"} {
		t.Run(status, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("GRAPHQL_HTTP_STATUS", status)
			countingGH(t, counter, `printf 'GraphQL: Something went wrong while executing your query\n(HTTP\t%s)\n' "$GRAPHQL_HTTP_STATUS" >&2
exit 1
`)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			_, err := c.viewPR(t.Context(), config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
			if calls := callCount(t, counter); calls != 1 || err == nil || !strings.Contains(err.Error(), "HTTP "+status) {
				t.Fatalf("HTTP %s after %d calls: %v, want an error after one call", status, calls, err)
			}
		})
	}
}

// A GraphQL record carrying HTTP 429 is a rate limit: the shared classifier
// proves it waitable, so the pure read retries within its bounded budget
// before surfacing the exhaustion error.
func TestViewPRGraphQLHTTP429RetriesWithinBudget(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("GRAPHQL_HTTP_STATUS", "429")
	countingGH(t, counter, `printf 'GraphQL: Something went wrong while executing your query\n(HTTP\t%s)\n' "$GRAPHQL_HTTP_STATUS" >&2
exit 1
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.viewPR(t.Context(), config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
	if calls := callCount(t, counter); calls != 3 || err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("HTTP 429 after %d calls: %v, want an error after the three-attempt budget", calls, err)
	}
}

func TestGraphQLServerErrorDoesNotRetryWrites(t *testing.T) {
	repo := config.Repo{Repo: "testorg/project"}
	for _, tc := range []struct {
		name, command string
		write         func(*Client) error
	}{
		{"MergePR", "api --hostname github.com repos/testorg/project/pulls/17/merge --method PUT", func(c *Client) error {
			return c.MergePR(t.Context(), repo, 17, "reviewed-head")
		}},
		{"CloseIssue", "api --hostname github.com repos/testorg/project/issues/17 --method PATCH", func(c *Client) error {
			return c.CloseIssue(t.Context(), repo, 17)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGraphQLFailureGH(t, counter, tc.command)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			err := tc.write(c)
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("write ran %d times, want 1", calls)
			}
			assertGraphQLFailure(t, err, ModeSingle, 1)
		})
	}
}

func countingGraphQLFailureGH(t *testing.T, counter, command string) {
	t.Helper()
	t.Setenv("GRAPHQL_TEST_COMMAND", command)
	countingGH(t, counter, `case "$*" in
  "$GRAPHQL_TEST_COMMAND"|"$GRAPHQL_TEST_COMMAND "*) ;;
  *) exit 31;;
esac
printf 'GraphQL: Something went wrong\r\n while executing\t your query (request ID ABCD:000%s)\nAuthorization: Bearer ghs_GRAPHQLFIXTURE\n%0300d\n' "$n" 0 >&2
exit 1
`)
}

func assertGraphQLFailure(t *testing.T, err error, mode string, attempt int) {
	t.Helper()
	var diagnostic Diagnostic
	if !errors.As(err, &diagnostic) || diagnostic.Mode() != mode || diagnostic.Attempt() != attempt {
		t.Fatalf("want a %s diagnostic from attempt %d, got %v", mode, attempt, err)
	}
	if code, ok := diagnostic.ExitCode(); !ok || code != 1 {
		t.Fatalf("want exit status 1, got %d (available=%v)", code, ok)
	}
	prefix := fmt.Sprintf("GraphQL: Something went wrong while executing your query (request ID ABCD:000%d) Authorization: Bearer [REDACTED] ", attempt)
	wantSummary := prefix + strings.Repeat("0", stderrSummaryLimit-len(prefix)) + "..."
	msg := err.Error()
	if !strings.Contains(msg, wantSummary) || strings.ContainsAny(msg, "\r\n\t") || strings.Contains(msg, "ghs_GRAPHQLFIXTURE") {
		t.Fatalf("missing bounded, redacted GraphQL cause: %q", msg)
	}
}

func TestReadOnlyRetriesTransientNetworkThenRecovers(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$n" -eq 1 ]; then
  printf 'gh: Get "https://api.github.com/repos/testorg/project/git/ref/heads/main": dial tcp 140.82.112.3:443: connection reset by peer\n' >&2
  exit 1
fi
printf '{"ref":"refs/heads/main","object":{"sha":"abc123","type":"commit"}}\n'
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	sha, found, err := c.GetBranchSHA(context.Background(), config.Repo{Repo: "testorg/project"}, "main")
	if err != nil || !found || sha != "abc123" {
		t.Fatalf("sha = %q, found = %v, error = %v", sha, found, err)
	}
	if calls := callCount(t, counter); calls != 2 {
		t.Fatalf("transient network fault recovered after %d calls, want 2", calls)
	}
}

func TestPermanentHTTPStatusStopsRetryDespiteTransientKeyword(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$n" -eq 1 ]; then
  printf 'gh: Bad credentials. The token expired.\ntoken opaqueFixtureValue01\naccess_token=qZ\ncould not resolve host api.github.com\n%0250d\n(HTTP 401)\n' 0 >&2
  exit 1
fi
printf 'octocat\n'
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.Actor(context.Background(), config.Repo{Repo: "testorg/project"})
	if err == nil {
		t.Fatal("permanent HTTP 401 must surface as an error")
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("permanent HTTP 401 replayed %d times, want exactly 1", calls)
	}
	msg := err.Error()
	if !strings.Contains(msg, "Bad credentials. The token expired. token [REDACTED] access_token=[REDACTED]") ||
		strings.ContainsAny(msg, "\r\n") || !strings.HasSuffix(msg, "...") {
		t.Fatalf("error lost sanitized stderr: %q", msg)
	}
	if strings.Contains(msg, "opaqueFixtureValue01") || strings.Contains(msg, "qZ") {
		t.Fatalf("error leaked the credential: %q", msg)
	}
}

func TestPermanentNotFoundStopsRetryAndStaysTyped(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$n" -eq 1 ]; then printf 'gh: Not Found (HTTP 404)\n' >&2; exit 1; fi
exit 31
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	sha, found, err := c.GetBranchSHA(context.Background(), config.Repo{Repo: "testorg/project"}, "main")
	if err != nil || found || sha != "" {
		t.Fatalf("sha = %q, found = %v, error = %v", sha, found, err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("permanent HTTP 404 replayed %d times, want exactly 1", calls)
	}
}

func TestMergePRNeverRetriesTransientFailure(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `case "$*" in
  *"pulls/17/merge --method PUT"*) printf 'gh: server error (HTTP 502)\n' >&2; exit 1;;
  *) exit 31;;
esac
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	err := c.MergePR(context.Background(), config.Repo{Repo: "testorg/project"}, 17, "exact-head")
	if err == nil {
		t.Fatal("transient merge failure must surface as an error")
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("merge PUT replayed %d times, want exactly 1", calls)
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("merge error lost HTTP 502 detail: %q", err)
	}
}

func TestReadOnlyRetriesExhaustAfterThreeAttempts(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: server error (HTTP 503)\n' >&2
exit 1
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	if _, err := c.Actor(context.Background(), config.Repo{Repo: "testorg/project"}); err == nil {
		t.Fatal("exhausted retries must surface as an error")
	}
	if calls := callCount(t, counter); calls != 3 {
		t.Fatalf("retry budget allowed %d calls, want exactly 3", calls)
	}
}

func TestReadOnlyRetryStopsWhenContextCancelledDuringWait(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: server error (HTTP 502)\n' >&2
echo done > "$RETRY_DONE_FILE"
exit 1
`)
	t.Setenv("RETRY_DONE_FILE", counter+".done")
	c := New(nil)
	c.retryDelays = &[2]time.Duration{5 * time.Second, 5 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan time.Time, 1)
	// Cancel only once the first attempt has fully failed (marker on disk),
	// so the abort lands inside the backoff wait regardless of spawn latency.
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(counter + ".done"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		cancel()
		cancelled <- time.Now()
	}()
	_, err := c.Actor(ctx, config.Repo{Repo: "testorg/project"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if !strings.Contains(err.Error(), "gh: server error (HTTP 502)") {
		t.Fatalf("cancelled wait lost the last CLI diagnostic: %v", err)
	}
	select {
	case at := <-cancelled:
		if elapsed := time.Since(at); elapsed > time.Second {
			t.Fatalf("cancellation during retry wait took %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel goroutine never fired")
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("cancelled wait produced %d calls, want 1", calls)
	}
}

func TestTransientCLIErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         bool
	}{
		{"http 500", "gh: server error (HTTP 500)", true},
		{"http 502", "gh: server error (HTTP 502)", true},
		{"http 503", "gh: server error (HTTP 503)", true},
		{"http 504", "gh: server error (HTTP 504)", true},
		{"http 5020 is not an outage", "gh: server error (HTTP 5020)", false},
		{"connection reset", "dial tcp 140.82.112.3:443: connection reset by peer", true},
		{"eof", "rpc error: code = Internal desc = EOF", true},
		{"io timeout", `Get "https://api.github.com/": i/o timeout`, true},
		{"tls handshake timeout", "dial tcp: TLS handshake timeout", true},
		{"temporary failure", "dial tcp: lookup api.github.com: Temporary failure in name resolution", true},
		{"could not resolve host", "curl: (6) Could not resolve host: api.github.com", true},
		{"folded whitespace still classifies", "gh: server error\t(HTTP\n503)", true},
		{"GraphQL server error", "GraphQL: Something went wrong while executing your query (request ID ABCD:1234)", true},
		{"GraphQL folded whitespace", "GraphQL:\nSomething went  wrong\twhile executing your query", true},
		{"GraphQL schema", "GraphQL: Field 'feature' doesn't exist on type 'PullRequest'", false},
		{"GraphQL permission", "GraphQL: Resource not accessible by integration", false},
		{"GraphQL syntax", "GraphQL: Expected NAME, actual: RCURLY", false},
		{"GraphQL argument", "GraphQL: Field 'repository' is missing required arguments: owner", false},
		{"GraphQL business rule", "GraphQL: Pull Request is not mergeable", false},
		{"GraphQL near match", "GraphQL: Something went wrong while executing your queryPlan", false},
		{"GraphQL and network signals yield to other 4xx", "(HTTP 408) EOF; GraphQL: Something went wrong while executing your query", false},
		{"http 401 wins over transient keyword", "Bad credentials (HTTP 401) after connection reset", false},
		// gh's own client timeout is a network timeout like i/o timeout: a
		// pure read retries it within its budget (issue #453).
		{"client timeout while awaiting headers is waitable", `Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, true},
		{"generic deadline stays out of GET classification", "context deadline exceeded", false},
		{"http 400", "gh: Unprocessable Entity (HTTP 400)", false},
		{"http 403", "gh: Forbidden (HTTP 403)", false},
		{"http 404", "gh: Not Found (HTTP 404)", false},
		{"http 422", "gh: Unprocessable Entity (HTTP 422)", false},
		{"plain exit", "repository is not writable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientCLIError(tc.stderr); got != tc.want {
				t.Fatalf("isTransientCLIError(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

// TestCredentialSpansMatchRedactDiagnostic pins the sharing contract behind
// the #224 outbound envelope: CredentialSpans exposes exactly the classes
// RedactDiagnostic applies — Authorization variants, complete quoted and
// qualified token assignments (multiword, escaped, backtick), token schemes
// (including the diagnosis-word whitelist), GitHub token prefixes and URL
// userinfo — as value-only byte ranges. The safe keys, schemes and prose
// stay outside every span, so applying the unioned spans reproduces
// RedactDiagnostic byte-for-byte and can never re-insert a safe prefix over
// a credential.
func TestCredentialSpansMatchRedactDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"authorization header", "gh: comment rejected (HTTP 502): Authorization: SynthOpaqueValue"},
		{"authorization bearer line", "Authorization: Bearer fixture-value\nAuthorization: token a"},
		{"lowercase quoted header", `error: {"authorization": "basic abc123def456"}`},
		{"quoted multiword header value", `"authorization": "Custom opaqueQuotedAuth224"`},
		{"escaped quoted header value", `"authorization": "ab\"cd opaqueEscape224"`},
		{"control-fold header", "Authorization:\vBearer\u0085opaqueControlSpace224"},
		{"unicode-fold header", "AUTHORIZATION:\n\tBearer\u00a0opaqueFold224"},
		{"qualified double-quoted assignment", `payload {"api_token": "quoted-secret-42"} failed`},
		{"qualified single-quoted assignment", "export MY_TOKEN='single-quoted-secret' and retry"},
		{"qualified backtick assignment", "service-token = `opaqueBacktick224`"},
		{"github token as qualified key", "ghp_overlapSecret224_TOKEN=opaqueValue224"},
		{"unterminated quoted header value", "Authorization: \"prefix opaqueUnterminated224"},
		{"bare value with userinfo colon", "Authorization: Basic synthetic-user:opaqueBasicSuffix224"},
		{"url-escaped assignment value", "SERVICE_TOKEN=prefix%3DopaqueAssignedSuffix224"},
		{"punctuated assignment value", "token=LOCAL!TAIL"},
		{"unicode assignment value", "access_token=秘密値"},
		{"empty chained headers across lines", "POST failed: Authorization:\nAuthorization: opaqueSecondValue"},
		{"inline adjacent chained headers", "Authorization:Authorization: inlineAdjacent224"},
		{"mixed-case chained headers", "AUTHORIZATION:authorization: mixedCaseChain224"},
		{"empty chained token assignments", "token= token= chainedTail224"},
		{"quoted qualified key chains at candidate boundary", `token="api_token": qualifiedChain224`},
		{"chained standalone scheme words", "Bearer Bearer bearerChain224"},
		{"quoted value with key-shaped prefix", `Authorization: "token: real secret" tail`},
		{"unclosed quoted assignment", `api_token="unclosed quotedChainTail`},
		{"underscore-prefixed assignment", "_token=VALUE@opaqueUnderScore"},
		{"number-prefixed quoted assignment", `export 1_token="opaqueNumberPrefix224" now`},
		{"bracketed explicit assignment value", "SERVICE_TOKEN=[opaqueBracket224] done"},
		{"angle explicit assignment value", "Authorization: <opaqueAngle224> tail"},
		{"unclosed bracketed assignment value", "token={opaqueUnclosedBrace224 tail"},
		{"plain value with inner opening punctuation", "token=prefix(opaqueParenTail) tail"},
		{"bracketed value with quoted and nested closers", `Authorization: ["opaque]first", ["opaqueSecond"], "opaqueThird"] retry later`},
		{"mismatched bracketed assignment fails closed", "token=[opaqueMismatched) tail"},
		{"hyphenated quoted qualification chains", `Bearer "svc-set-token": opaqueHyphenQual224`},
		{"bare assignment", "export GITHUB_TOKEN=abc123secret before retry"},
		{"token scheme quoted", "use token \"abc123secret\" when calling the API"},
		{"token scheme quoted multiword", `ToKeN "first-part opaqueQuotedTokenScheme224"`},
		{"token scheme single-quoted", "ToKeN 'opaqueTokenScheme224'"},
		{"token scheme prose words untouched", "the token expired, token missing, token was rejected"},
		{"github token prefixes", "creds ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456 github_pat_ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890_ end"},
		{"https userinfo", "Mirror https://fixture:credential@example.test/path"},
		{"socks5h userinfo", "proxy socks5h://user:pass@proxy.example.net:1080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans := CredentialSpans(tc.in, false)
			for _, span := range spans {
				if span.Start < 0 || span.End > len(tc.in) || span.Start >= span.End {
					t.Fatalf("span out of bounds: %+v", span)
				}
			}
			redacted := RedactDiagnostic(tc.in)
			// Unioned span application reproduces the redactor byte-for-byte:
			// one vocabulary, one edit set, no prefix re-insertion.
			if got := ApplyCredentialSpans(tc.in, spans); got != redacted {
				t.Fatalf("spans applied = %q, RedactDiagnostic = %q", got, redacted)
			}
		})
	}
}

// TestExitFailureKeepsActionableDNSWithoutCredentials pins the actionable
// failure contract for a single-shot write: the typed Error keeps the
// actionable DNS diagnosis and the framed status as one bounded redacted
// line, never the credential, while the intact source stays available for
// the egress-only hand-off.
func TestExitFailureKeepsActionableDNSWithoutCredentials(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: could not resolve host github.com (HTTP 502), Bearer syntheticDnsCredential\n' >&2
exit 1
`)
	c := New(nil)
	_, err := c.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh", "fixture")
	if err == nil || !strings.Contains(err.Error(), "could not resolve host github.com (HTTP 502)") ||
		strings.Contains(err.Error(), "syntheticDnsCredential") {
		t.Fatalf("typed error lost the actionable DNS diagnosis or leaked: %v", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("typed error is not a single line: %v", err)
	}
	var d Diagnostic
	if !errors.As(err, &d) || d.Attempt() != 1 || d.Mode() != ModeSingle {
		t.Fatalf("typed identity lost: %v", err)
	}
	code, exited := d.ExitCode()
	if !exited || code != 1 {
		t.Fatalf("exit identity = %d %v", code, exited)
	}
	source, complete := d.Stderr()
	if !complete || !strings.Contains(source, "syntheticDnsCredential") {
		t.Fatalf("complete capture must hand off the raw source to egress: %q %v", source, complete)
	}
}

func TestRedactDiagnosticPreservesMultilineWording(t *testing.T) {
	input := "The registry token expired. Rotate the token before retrying.\n" +
		"Log reported token opaqueFixtureValue01.\n" +
		"\tAlternate token xY, token 'expired', TOKEN = expired, and \"access_token\": \"a2\".\n" +
		"Authorization: Bearer fixture-value\nAuthorization: token a\n" +
		"Mirror https://fixture:credential@example.test/path"
	want := "The registry token expired. Rotate the token before retrying.\n" +
		"Log reported token [REDACTED].\n" +
		"\tAlternate token [REDACTED], token '[REDACTED]', TOKEN = [REDACTED], and \"access_token\": \"[REDACTED]\".\n" +
		"Authorization: Bearer [REDACTED]\nAuthorization: token [REDACTED]\n" +
		"Mirror https://[REDACTED]@example.test/path"
	got := RedactDiagnostic(input)
	if got != want {
		t.Fatalf("redaction = %q, want %q", got, want)
	}
	if again := RedactDiagnostic(got); again != want {
		t.Fatalf("repeated redaction = %q, want %q", again, want)
	}
}

func TestSanitizeCLIErrorRedactsAndTruncates(t *testing.T) {
	t.Run("collapses multiline whitespace", func(t *testing.T) {
		got := sanitizeCLIError("gh: request failed\n  line two\ttabbed\n\nline three")
		if strings.ContainsAny(got, "\n\t\r") {
			t.Fatalf("summary kept raw line breaks: %q", got)
		}
		if want := "gh: request failed line two tabbed line three"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("redacts gh token families", func(t *testing.T) {
		in := "creds ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456 gho_QQQQ123456 ghu_WWWW123456 ghs_EEEE123456 ghr_RRRR123456 github_pat_ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890_ end"
		got := sanitizeCLIError(in)
		for _, secret := range []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"} {
			if strings.Contains(got, secret) {
				t.Fatalf("summary leaked %q credential: %q", secret, got)
			}
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("summary lost redaction marker: %q", got)
		}
	})
	t.Run("redacts bearer and token headers", func(t *testing.T) {
		got := sanitizeCLIError("Authorization: Bearer abc123def456ghi789 and token 0123456789abcdefxyz")
		if strings.Contains(got, "abc123def456") || strings.Contains(got, "0123456789abcdef") {
			t.Fatalf("summary leaked header credentials: %q", got)
		}
		if want := "Authorization: Bearer [REDACTED] and token [REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("redacts short bearer and token headers", func(t *testing.T) {
		got := sanitizeCLIError("Authorization: Bearer ab1 token xY")
		if strings.Contains(got, "ab1") || strings.Contains(got, "xY") {
			t.Fatalf("summary leaked short header credentials: %q", got)
		}
		if want := "Authorization: Bearer [REDACTED] token [REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("redacts underscore-suffixed gh tokens", func(t *testing.T) {
		got := sanitizeCLIError("creds ghs_SECRET_VALUE_0123 ghp_A_B_C github_pat_ABC_123")
		for _, secret := range []string{"ghs_SECRET_VALUE_0123", "ghp_A_B_C", "github_pat_ABC_123", "SECRET_VALUE", "A_B_C", "ABC_123"} {
			if strings.Contains(got, secret) {
				t.Fatalf("summary partially leaked %q credential: %q", secret, got)
			}
		}
	})
	t.Run("redacts punctuation and unicode assignment values", func(t *testing.T) {
		got := sanitizeCLIError("token=LOCAL!TAIL access_token=秘密値")
		if want := "token=[REDACTED] access_token=[REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("redacts chained empty headers on the complete source before folding", func(t *testing.T) {
		got := sanitizeCLIError("POST failed: Authorization:\nAuthorization: opaqueSecondValue")
		if strings.ContainsAny(got, "\n\r") || strings.Contains(got, "opaqueSecondValue") {
			t.Fatalf("summary leaked or kept line breaks: %q", got)
		}
		if want := "POST failed: Authorization: Authorization: [REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("redacts keys split by control characters before folding", func(t *testing.T) {
		// The stripped matching view keeps the shared detectors in charge of
		// a control-split key; the folded presentation may retain the
		// space-bearing original key spelling as long as no secret survives.
		got := sanitizeCLIError("Authoriz\x02ation: opaqueCtrlKey224")
		if strings.Contains(got, "opaqueCtrlKey224") || !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("summary = %q, want the secret masked", got)
		}
		if want := "Authoriz ation: [REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("keeps the separator between prose and a control-adjacent token", func(t *testing.T) {
		// The raw separator (a NUL byte here) must survive outside the
		// masked span, so the summary reads "build windows [REDACTED]".
		got := sanitizeCLIError("build\nwindows\x00ghp_shortFixture")
		for _, forbidden := range []string{"ghp_", "windows[REDACTED]"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("summary = %q, leaked or glued %q", got, forbidden)
			}
		}
		if want := "build windows [REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("keeps the boundary when a control precedes a key", func(t *testing.T) {
		// The control-as-space view owns this boundary: the stripped view
		// concatenates prefixAuthorization and would hide the key.
		for _, sep := range []string{"\x00", "\u009f"} {
			got := sanitizeCLIError("prefix" + sep + "Authorization:\nAuthorization: opaqueSplitKey224")
			if want := "prefix Authorization: Authorization: [REDACTED]"; got != want {
				t.Fatalf("summary with separator %q = %q, want %q", sep, got, want)
			}
		}
	})
	t.Run("redacts underscore-prefixed and bracketed assignment values", func(t *testing.T) {
		got := sanitizeCLIError("_token=VALUE@opaqueUnderScore SERVICE_TOKEN=[opaqueBracket224]")
		if want := "_token=[REDACTED] SERVICE_TOKEN=[REDACTED]"; got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	})
	t.Run("truncates long unicode by runes", func(t *testing.T) {
		in := strings.Repeat("中文🎯", 500)
		got := sanitizeCLIError(in)
		runes := []rune(got)
		if len(runes) != stderrSummaryLimit+3 {
			t.Fatalf("truncated summary has %d runes, want %d", len(runes), stderrSummaryLimit+3)
		}
		if want := strings.Repeat("中文🎯", stderrSummaryLimit/3) + "..."; got != want {
			t.Fatalf("truncated summary content mismatch: %d runes", len(runes))
		}
	})
	t.Run("keeps empty stderr silent", func(t *testing.T) {
		if got := sanitizeCLIError("   \n\t  "); got != "" {
			t.Fatalf("summary = %q, want empty", got)
		}
		e := &commandError{code: 4}
		if got := e.Error(); got != "GitHub CLI exited with status 4" {
			t.Fatalf("legacy formatting = %q", got)
		}
	})
}

// TestSummarizeCauseKeepsTrailingCausePastLongPaths pins the hold-reason
// failure path: the head of a composed local cause carries the phase and the
// absolute managed path, which together fill the summary budget at
// production path lengths, so the middle is elided while the trailing cause
// recovery matches on survives.
func TestSummarizeCauseKeepsTrailingCausePastLongPaths(t *testing.T) {
	wrapper := "committed detached Reviewer CI handoff cleanup deferred: "
	t.Run("verbatim under the budget", func(t *testing.T) {
		in := wrapper + "runner: inspect managed agent temp /var/lib/clickvibe/state/agent-tmp/octo__demo/issue-431: not a directory"
		if got := SummarizeCause(in); got != in {
			t.Fatalf("short cause changed: %q", got)
		}
	})
	t.Run("elides the path middle, keeps phase and errno", func(t *testing.T) {
		head := wrapper + "runner: remove managed agent temp /var/lib/clickvibe/state"
		in := head + strings.Repeat("/segment", 40) + "/issue-431/issue-431-1738014756/task: not a directory"
		got := SummarizeCause(in)
		runes := []rune(got)
		if len(runes) > stderrSummaryLimit {
			t.Fatalf("summary has %d runes, over the %d budget", len(runes), stderrSummaryLimit)
		}
		if strings.ContainsAny(got, "\n\r\t") {
			t.Fatalf("summary kept raw line breaks: %q", got)
		}
		if !strings.HasPrefix(got, head) {
			t.Fatalf("summary lost the phase and path head: %q", got)
		}
		if !strings.HasSuffix(got, "not a directory") {
			t.Fatalf("summary dropped the trailing cause: %q", got)
		}
		if !strings.Contains(got, "…") {
			t.Fatalf("summary hides the elision: %q", got)
		}
	})
	t.Run("redacts credentials kept in the surviving tail", func(t *testing.T) {
		secret := "opaque-secret-value-8341"
		in := wrapper + "runner: remove managed agent temp " + strings.Repeat("/segment", 40) +
			"/issue-431: not a directory deployment_token=" + secret
		got := SummarizeCause(in)
		if strings.Contains(got, secret) {
			t.Fatalf("summary leaked the credential: %q", got)
		}
		if !strings.Contains(got, "deployment_token=[REDACTED]") {
			t.Fatalf("summary lost the redacted assignment: %q", got)
		}
	})
}

// TestExitFailureRedactsChainedAndOpaqueCredentials pins the issue #224
// follow-up failure path for a single-shot write: a typed gh exit failure
// whose stderr carries punctuated, Unicode and chained-header credentials
// keeps the actionable summary one line and fully redacted — through the
// actual CLI summary path — while the intact raw source stays available for
// the egress-only hand-off.
func TestExitFailureRedactsChainedAndOpaqueCredentials(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'token=LOCAL!TAIL access_token=秘密値\nAuthorization:\nAuthorization: opaqueSecondValue\n' >&2
exit 1
`)
	c := New(nil)
	_, err := c.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh", "fixture")
	if err == nil {
		t.Fatal("fixture invocation unexpectedly succeeded")
	}
	msg := err.Error()
	for _, secret := range []string{"LOCAL!TAIL", "TAIL", "秘密値", "opaqueSecondValue"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("typed error leaked %q: %v", secret, err)
		}
	}
	if strings.ContainsAny(msg, "\n\r") {
		t.Fatalf("typed error is not a single line: %v", err)
	}
	for _, frame := range []string{
		"GitHub CLI exited with status 1",
		"token=[REDACTED] access_token=[REDACTED]",
		"Authorization: Authorization: [REDACTED]",
	} {
		if !strings.Contains(msg, frame) {
			t.Fatalf("typed error lost the %q framing: %v", frame, err)
		}
	}
	var d Diagnostic
	if !errors.As(err, &d) || d.Mode() != ModeSingle || d.Attempt() != 1 {
		t.Fatalf("typed identity lost: %v", err)
	}
	if code, exited := d.ExitCode(); !exited || code != 1 {
		t.Fatalf("exit identity = %d %v", code, exited)
	}
	source, complete := d.Stderr()
	if !complete || !strings.Contains(source, "opaqueSecondValue") {
		t.Fatalf("complete capture must hand off the raw source to egress: %q %v", source, complete)
	}
}

// windowContext is a minimal test context whose Err flips only when expire
// runs, so a deadline can be landed deterministically inside the gap between
// command() returning and runReadOnly's context check (triggered from the
// egress callback, which fires just before command() returns).
type windowContext struct {
	mu   sync.Mutex
	done chan struct{}
	err  error
}

func newWindowContext() *windowContext { return &windowContext{done: make(chan struct{})} }

func (c *windowContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *windowContext) Done() <-chan struct{}       { return c.done }
func (c *windowContext) Value(any) any               { return nil }

func (c *windowContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *windowContext) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = context.DeadlineExceeded
		close(c.done)
	}
}

// fireWhenFileAppears lands a triggered deadline deterministically once the
// fake gh process signals it is in place: its ready marker file exists. A
// fixed sub-second timeout instead races process spawn latency, which on
// macOS regularly outlasts those budgets and leaves the fake process killed
// before it recorded the invocation or wrote its stderr. The wait is
// bounded, names the missing signal when it expires, and ends with the test,
// so it never reports after the test has completed.
func fireWhenFileAppears(t *testing.T, path string, fire func()) {
	t.Helper()
	over := make(chan struct{})
	t.Cleanup(func() { close(over) })
	go func() {
		deadline := time.After(10 * time.Second)
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-over:
				return
			default:
			}
			if _, err := os.Stat(path); err == nil {
				select {
				case <-over:
					return
				default:
				}
				fire()
				return
			}
			select {
			case <-over:
				return
			case <-deadline:
				select {
				case <-over:
					return
				default:
				}
				t.Errorf("fake gh never signaled readiness at %s; landing the deadline anyway", path)
				fire()
				return
			case <-tick.C:
			}
		}
	}()
}

// F18 window A: when the parent deadline lands after command() returned an
// exit failure, runReadOnly must surface a typed abort with context identity
// and the latest attempt's evidence — never the bare uncanceled commandError
// — and report at most one abort event.
func TestReadOnlyDeadlineWindowKeepsIdentityAndSingleAbort(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `if [ "$1 $2 $3 $4" = "api --hostname github.com user" ]; then
  printf 'gh: temporary response (HTTP 503)\n' >&2
  exit 1
fi
exit 31
`)
	wc := newWindowContext()
	var events []Diagnostic
	c := New(nil)
	c.retryDelays = &[2]time.Duration{5 * time.Second, 5 * time.Second}
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) {
		events = append(events, d)
		wc.expire() // land the deadline where command() reports its attempt event
	}
	_, err := c.runReadOnly(wc, config.Repo{Repo: "testorg/project"},
		"api", "--hostname", "github.com", "user")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("window abort lost the context identity: %v", err)
	}
	var uncanceled *commandError
	if errors.As(err, &uncanceled) {
		t.Fatalf("window surfaced the bare uncanceled exit failure: %v", err)
	}
	var abort *cliFailure
	if !errors.As(err, &abort) {
		t.Fatalf("window abort is not typed: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want the attempt plus exactly one abort", len(events))
	}
	if attempt, ok := events[0].(*commandError); !ok || attempt.Cancelled() != nil {
		t.Fatalf("event 0 is not the plain attempt: %v", events[0])
	}
	if abort != events[1] {
		t.Fatal("returned abort differs from the single reported abort event")
	}
	if code, exited := abort.ExitCode(); !exited || code != 1 {
		t.Errorf("abort lost the last exit: (%d, %v)", code, exited)
	}
	if got, complete := abort.Stderr(); !complete || !strings.Contains(got, "HTTP 503") {
		t.Errorf("abort lost the last attempt's source: %q (complete=%v)", got, complete)
	}
	if got := abort.PersistLabel(); got != "gh mode=read attempt=1 cancel=deadline exit=1 stderr=complete" {
		t.Errorf("persist label = %q", got)
	}
	if n := callCount(t, counter); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
}

// Cancellation before any attempt runs composes a metadata-only abort with
// context identity, zero invocations, and exactly one abort event.
func TestRunReadOnlyAbortsBeforeFirstAttempt(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, "exit 0\n")
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { events = append(events, d) }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.runReadOnly(ctx, config.Repo{Repo: "testorg/project"},
		"api", "--hostname", "github.com", "user")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want canceled identity, got %v", err)
	}
	var abort *cliFailure
	if !errors.As(err, &abort) {
		t.Fatalf("abort is not typed: %v", err)
	}
	if code, exited := abort.ExitCode(); exited || code != 0 {
		t.Errorf("abort claimed an exit: (%d, %v)", code, exited)
	}
	if got := abort.StderrState(); got != SourceUnavailable {
		t.Errorf("state = %q, want %q", got, SourceUnavailable)
	}
	if got := abort.PersistLabel(); got != "gh mode=read attempt=1 cancel=canceled exit=none stderr=unavailable" {
		t.Errorf("persist label = %q", got)
	}
	if len(events) != 1 || events[0] != Diagnostic(abort) {
		t.Fatalf("events = %d, want exactly one abort and no attempt events", len(events))
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatalf("pre-cancelled loop still invoked gh: %v", err)
	}
}

// F7/F10 consumers of in-flight kills: a bounded capture that ends in a
// newline is a complete record and composes a full source hand-off, while
// the error text stays redacted.
func TestInFlightTerminatedCaptureComposesCompleteRecord(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	ready := counter + ".ready"
	t.Setenv("INFLIGHT_CANCEL_READY", ready)
	countingGH(t, counter, `if [ "$1 $2 $3 $4" = "api --hostname github.com repos/testorg/project/pulls/17/merge" ]; then
  printf 'gh: merge aborted after token ghs_SECRETVALUE0123456789\n' >&2
  : > "$INFLIGHT_CANCEL_READY"
  exec sleep 5
  exit 1
fi
exit 31
`)
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { events = append(events, d) }
	// Land the deadline only once the fake gh has written its complete,
	// newline-terminated stderr and is parked in exec sleep: a fixed 300ms
	// budget raced process spawn latency, and on macOS it regularly fired
	// before the fake gh had even recorded the invocation.
	wc := newWindowContext()
	fireWhenFileAppears(t, ready, wc.expire)
	err := c.MergePR(wc, config.Repo{Repo: "testorg/project"}, 17, "exact-head")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline identity, got %v", err)
	}
	if n := callCount(t, counter); n != 1 {
		t.Fatalf("write replayed %d times, want exactly 1", n)
	}
	var d Diagnostic
	if !errors.As(err, &d) {
		t.Fatalf("returned error is not a Diagnostic: %v", err)
	}
	if got := d.StderrState(); got != SourceComplete {
		t.Fatalf("line-terminated capture state = %q, want %q", got, SourceComplete)
	}
	source, complete := d.Stderr()
	if !complete || !strings.HasSuffix(source, "\n") || !strings.Contains(source, "ghs_SECRETVALUE0123456789") {
		t.Fatalf("complete pre-redaction record not composed: %q (complete=%v)", source, complete)
	}
	if msg := err.Error(); !strings.Contains(msg, "[REDACTED]") || strings.Contains(msg, "ghs_SECRETVALUE0123456789") {
		t.Fatalf("error text lost redaction: %v", err)
	}
	if got := d.PersistLabel(); got != "gh mode=single-shot attempt=1 cancel=deadline exit=none stderr=complete" {
		t.Fatalf("persist label = %q", got)
	}
	if len(events) != 1 || events[0] != d {
		t.Fatalf("events = %d, want exactly the returned in-flight failure", len(events))
	}
}

func TestReadAbortFailureComposition(t *testing.T) {
	t.Run("composes latest attempt evidence", func(t *testing.T) {
		last := &commandError{
			mode: ModeRead, attempt: 2, code: 1,
			detail: "gh: server error (HTTP 502)", transient: true,
			capture: ProcessCapture{state: SourceComplete, source: "gh: server error (HTTP 502)\n"},
		}
		abort := readAbortFailure(3, context.Canceled, last, "")
		if abort.Mode() != ModeRead || abort.Attempt() != 2 {
			t.Fatalf("abort lost the evidence attempt: %s/%d", abort.Mode(), abort.Attempt())
		}
		if code, exited := abort.ExitCode(); !exited || code != 1 {
			t.Fatalf("exit = (%d, %v), want (1, true)", code, exited)
		}
		if source, complete := abort.Stderr(); !complete || source != "gh: server error (HTTP 502)\n" {
			t.Fatalf("source = %q (complete=%v)", source, complete)
		}
		if got := abort.PersistLabel(); got != "gh mode=read attempt=2 cancel=canceled exit=1 stderr=complete" {
			t.Fatalf("persist label = %q", got)
		}
	})
	t.Run("stays metadata-only without attempt evidence", func(t *testing.T) {
		abort := readAbortFailure(1, context.DeadlineExceeded, nil, "start GitHub CLI: exec failure")
		if code, exited := abort.ExitCode(); exited || code != 0 {
			t.Fatalf("exit = (%d, %v), want none", code, exited)
		}
		if abort.StderrState() != SourceUnavailable {
			t.Fatalf("state = %q, want %q", abort.StderrState(), SourceUnavailable)
		}
		if got := abort.PersistLabel(); got != "gh mode=read attempt=1 cancel=deadline exit=none stderr=unavailable" {
			t.Fatalf("persist label = %q", got)
		}
	})
}

// PersistLabel is fixed vocabulary even when the public Command gets a
// non-gh executable: neither its path nor any free-form stderr material may
// reach durable records.
func TestPersistLabelStaysFixedVocabularyForForeignExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gh-weird-1.2.3")
	script := "#!/bin/sh\nprintf 'secretary output from %s\\n' \"$0\" >&2\nexit 7\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var d Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, dg Diagnostic) { d = dg }
	_, err := c.Command(context.Background(), config.Repo{Repo: "testorg/project"}, path, "anything")
	if err == nil {
		t.Fatal("exit failure must surface as an error")
	}
	if !errors.As(err, &d) {
		t.Fatalf("exit failure is not a Diagnostic: %v", err)
	}
	label := d.PersistLabel()
	if label != "gh mode=single-shot attempt=1 exit=7 stderr=complete class=permanent" {
		t.Fatalf("persist label = %q, want fixed vocabulary", label)
	}
	if strings.Contains(label, path) || strings.Contains(label, "secretary") || strings.Contains(label, "gh-weird") {
		t.Fatalf("persist label emitted free-form material: %q", label)
	}
}

func TestPRBodyUpdateClassifiesSingleShotFailures(t *testing.T) {
	for _, tc := range []struct {
		stderr    string
		transient bool
		readback  bool
	}{
		{"connection reset by peer", true, false},
		{"server unavailable (HTTP 499)", true, false},
		{"upstream failure (HTTP 520)", true, false},
		{`Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, true, false},
		{`Post "https://api.github.com/graphql": net/http: request canceled (Client.Timeout exceeded while awaiting headers)`, true, false},
		{`Post "https://api.github.com/graphql": net/http: timeout awaiting response headers`, true, false},
		{"server unavailable (HTTP 499) with Client.Timeout exceeded while awaiting headers", true, false},
		{"deadline without awaiting-headers qualifier: context deadline exceeded", false, false},
		{"generic client timeout outside the header phase: Client.Timeout exceeded", false, false},
		{"forbidden (HTTP 403) after Client.Timeout exceeded while awaiting headers", false, false},
		{"bad credentials (HTTP 401) then context deadline exceeded (Client.Timeout exceeded while awaiting headers)", false, false},
		{"forbidden (HTTP 403): connection reset", false, false},
		{"not found (HTTP 404)", false, false},
		{"unprocessable (HTTP 422)", false, false},
		// The HTTP/2 status spelling is the same explicit rejection token.
		{"unprocessable (HTTP/2 422) with Client.Timeout exceeded while awaiting headers", false, false},
		{"server unavailable (HTTP/2 503)", true, false},
		{"server unavailable (HTTP/2 499)", true, false},
		{"rate limited (HTTP 429) after EOF", false, false},
		{"rate limited (HTTP/2 429) after EOF", false, false},
		{"GraphQL: Something went wrong while executing your query", false, true},
		{"GraphQL: Something went wrong while executing your query\nHTTP 200", false, false},
		{"GraphQL: Something went wrong while executing your query\nHTTP 302", false, false},
		{"GraphQL: Something went wrong while executing your query\nHTTP/2 403", false, false},
		{"GraphQL: Something went wrong while executing your query\nBad credentials", false, false},
		{"GraphQL: Something went wrong while executing your query\nGraphQL: Resource not accessible by integration", false, false},
		{"GraphQL: Something went wrong while executing your query (HTTP 499)", true, false},
		{"GraphQL: Something went wrong while executing your query (HTTP 499) (HTTP 429)", false, false},
		{"GraphQL: Something went wrong while executing your query on 2026-12-10T17:10:31Z. Please include EXAMPLE:REQ when reporting this issue.", false, true},
		{"GraphQL: Something went wrong while executing your query (HTTP 503)", true, false},
		{"note: the server replied: GraphQL: Something went wrong while executing your query", false, false},
		{"GraphQL: Something went wrong while executing your query, then connection reset", true, false},
		{"GraphQL: Something went wrong while executing your query (HTTP 403)", false, false},
		{"GraphQL: Something went wrong while executing your query (HTTP 429)", false, false},
		{"GraphQL: Something went wrong while executing your query on 2026-12-10T17:10:31Z. Please include EXAMPLE:REQ when reporting this issue.\nforbidden (HTTP 403)", false, false},
	} {
		t.Run(tc.stderr, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "count")
			countingGH(t, counter, `printf '%s\n' "$CV_PR_BODY_STDERR" >&2; exit 1
`)
			t.Setenv("CV_PR_BODY_STDERR", tc.stderr)
			err := New(nil).UpdatePRBody(t.Context(), config.Repo{Repo: "testorg/project"}, 17, "body")
			folded := strings.Join(strings.Fields(tc.stderr), " ")
			recovery := codehost.BodyWriteRecoveryFor(err)
			if err == nil || (recovery == codehost.BodyWriteReconcileAndRetry) != tc.transient ||
				(recovery == codehost.BodyWriteReadbackOnly) != tc.readback ||
				!strings.Contains(err.Error(), folded) {
				t.Fatalf("unexpected classification for %q: %v", tc.stderr, err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("PR body edit invoked gh %d times, want once", calls)
			}
		})
	}
}

// TestFindPRUsesNarrowDeliveryRead proves the branch-discovery read-back is
// the narrow delivery read (identity, state, body): no required-checks
// query, no mergeability polling — CI gate evidence stays reserved for the
// review and merge boundaries.
func TestFindPRUsesNarrowDeliveryRead(t *testing.T) {
	fakeGH(t, `if [ "$1" = "api" ]; then
  case "$*" in
    *"repos/testorg/project/pulls"*)
      printf '%s\n' '[[{"number":21,"html_url":"https://example.test/pull/21","title":"T","body":"B","state":"open","head":{"ref":"candidate","sha":"headsha","repo":{"full_name":"testorg/project"}},"base":{"ref":"main","sha":"basesha","repo":{"full_name":"testorg/project"}}}]]'
      exit 0;;
    *) echo "unexpected api call: $*" >&2; exit 31;;
  esac
fi
if [ "$1 $2" = "pr view" ]; then
  case "$*" in
    *statusCheckRollup*|*mergeable*) echo "delivery read must stay narrow: $*" >&2; exit 33;;
    *number,url,body,state,headRefName,headRefOid,baseRefName,baseRefOid*)
      printf '%s\n' '{"number":21,"url":"https://example.test/pull/21","body":"B","state":"OPEN","headRefName":"candidate","headRefOid":"headsha","baseRefName":"main","baseRefOid":"basesha"}'
      exit 0;;
    *) echo "unexpected pr view fields: $*" >&2; exit 32;;
  esac
fi
if [ "$1 $2" = "pr checks" ]; then
  echo "delivery read-back must not query required checks" >&2
  exit 34
fi
echo "unexpected call: $*" >&2
exit 31
`)
	c := New(nil)
	pr, found, err := c.FindPR(t.Context(), config.Repo{Repo: "testorg/project", BaseBranch: "main"}, "candidate")
	if err != nil || !found || pr.Number != 21 || pr.Body != "B" || pr.State != "open" ||
		pr.HeadSHA != "headsha" || pr.BaseBranch != "main" {
		t.Fatalf("FindPR narrow delivery read: found=%t pr=%+v err=%v", found, pr, err)
	}
}

// TestFindPRMergedPRIsDelivered proves a recovered unrecorded creation can
// observe the merged state through the narrow delivery read, which is the
// evidence the runner needs to settle a proven merge without any write.
func TestFindPRMergedPRIsDelivered(t *testing.T) {
	fakeGH(t, `if [ "$1" = "api" ]; then
  case "$*" in
    *"repos/testorg/project/pulls"*)
      printf '%s\n' '[[{"number":22,"html_url":"https://example.test/pull/22","title":"T","body":"B","state":"closed","head":{"ref":"candidate","sha":"headsha","repo":{"full_name":"testorg/project"}},"base":{"ref":"main","sha":"basesha","repo":{"full_name":"testorg/project"}}}]]'
      exit 0;;
  esac
fi
if [ "$1 $2" = "pr view" ]; then
  printf '%s\n' '{"number":22,"url":"https://example.test/pull/22","body":"B","state":"MERGED","headRefName":"candidate","headRefOid":"headsha","baseRefName":"main","baseRefOid":"basesha"}'
  exit 0
fi
exit 31
`)
	c := New(nil)
	pr, found, err := c.FindPR(t.Context(), config.Repo{Repo: "testorg/project", BaseBranch: "main"}, "candidate")
	if err != nil || !found || pr.State != "merged" || pr.Number != 22 {
		t.Fatalf("FindPR merged delivery read: found=%t pr=%+v err=%v", found, pr, err)
	}
}

// A nonzero exit with a newline-terminated capture still proves nothing
// when WaitDelay force-closed the pipe (a forked child kept holding
// stderr): the sink never drained, so the record can not hand off as
// complete even though its bytes look intact.
func TestStderrForcedCloseIsNeverComplete(t *testing.T) {
	fakeGH(t, `printf 'looks like a complete record\n' >&2
sleep 3 &
exit 1
`)
	var events []Diagnostic
	c := New(nil)
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { events = append(events, d) }
	_, err := c.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh", "fixture")
	var d Diagnostic
	if !errors.As(err, &d) {
		t.Fatalf("exit failure is not a Diagnostic: %v", err)
	}
	if code, exited := d.ExitCode(); !exited || code != 1 {
		t.Errorf("exit = (%d, %v), want (1, true)", code, exited)
	}
	if got := d.StderrState(); got != SourceTruncated {
		t.Errorf("force-closed capture state = %q, want %q", got, SourceTruncated)
	}
	if source, complete := d.Stderr(); complete || source != "" {
		t.Errorf("force-closed capture handed off: %q (complete=%v)", source, complete)
	}
	if got := d.PersistLabel(); got != "gh mode=single-shot attempt=1 exit=1 stderr=truncated class=permanent" {
		t.Errorf("persist label = %q", got)
	}
	if len(events) != 1 || events[0] != d {
		t.Errorf("egress produced %d events, want exactly the typed failure", len(events))
	}
}

// The shared sink and capture render fixed safe metadata under ordinary and
// recursive formatting: neither the collected bytes nor the intact source
// can leak through %v, %+v, %q or %#v, including through an exported field
// on an owning struct (unexported fields skip Formatters entirely, which is
// why the sink never rides them with ordinary data).
func TestCaptureFormattingNeverLeaksSource(t *testing.T) {
	var sink StderrCapture
	sink.ReadFrom(strings.NewReader("secret-fixture-user:secret-fixture-pass\n"))
	capture := sink.Capture(false)
	owner := struct{ Capture ProcessCapture }{capture}
	for name, subject := range map[string]any{
		"capture": capture, "sink": sink, "owner": owner,
	} {
		for _, verb := range []string{"%v", "%+v", "%q", "%#v"} {
			if rendered := fmt.Sprintf(verb, subject); strings.Contains(rendered, "secret-fixture") {
				t.Errorf("%s with %s leaked the source: %q", name, verb, rendered)
			}
		}
	}
	if got := fmt.Sprintf("%v", capture); got != "stderr complete" {
		t.Errorf("capture metadata = %q, want the fixed token", got)
	}
	if got := fmt.Sprintf("%v", sink); got != "stderr capture" {
		t.Errorf("sink metadata = %q, want the fixed token", got)
	}
}

func TestRedactDiagnosticAPIKeyAssignments(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`received API_KEY = "first second" then retried`, `received API_KEY = "[REDACTED]" then retried`},
		{`received "service-api-key" : 'first\' second' then retried`, `received "service-api-key" : '[REDACTED]' then retried`},
		{`received 'SERVICE_APIKEY' = "ghp_overlapSecret288 \"rest` + "\n" + `tail" done`, `received 'SERVICE_APIKEY' = "[REDACTED]" done`},
		{`received apikey = "clipped assignment`, `received apikey = [REDACTED]`},
		{`API_KEY= "service_api-key": 'first second' next`, `API_KEY= "service_api-key": '[REDACTED]' next`},
		{`API_KEY = opaque then continue`, `API_KEY = [REDACTED] then continue`},
		{`rotate the API key before retrying`, `rotate the API key before retrying`},
	} {
		got := RedactDiagnostic(tc.input)
		if got != tc.want {
			t.Errorf("RedactDiagnostic(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if twice := RedactDiagnostic(got); twice != got {
			t.Errorf("redaction changed on replay: %q → %q", got, twice)
		}
	}
}

func TestExternalMergeLifecycleRetriesOnlyTheNarrowRead(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$*" = "pr view 616 --repo fixture/mamamate --json number,url,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,mergeCommit" ] || exit 31
if [ "$n" -lt 3 ]; then
  printf 'gh: server error (HTTP 503)\n' >&2
  exit 1
fi
printf '%s\n' '{"number":616,"url":"https://github.com/fixture/mamamate/pull/616","state":"MERGED","headRefName":"cv/608","headRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","baseRefName":"main","baseRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","isCrossRepository":false,"mergeCommit":{"oid":"cccccccccccccccccccccccccccccccccccccccc"}}'
`)
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	pr, err := client.GetPRLifecycle(t.Context(), config.Repo{Repo: "fixture/mamamate"}, 616)
	if err != nil || pr.State != "merged" || !pr.SameRepositoryHead || pr.HeadSHA != strings.Repeat("a", 40) ||
		pr.MergeCommitOID != strings.Repeat("c", 40) || callCount(t, counter) != 3 {
		t.Fatalf("lifecycle read=%+v, calls=%d, error=%v", pr, callCount(t, counter), err)
	}
}

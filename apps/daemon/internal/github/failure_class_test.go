package github

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// TestTransientCLIErrorAddsRateLimitStatuses covers the waitable records the
// shared classifier adds to the GET transiency decision: HTTP 429, a
// rate-limited HTTP 403 and gh's own client timeout, unlike a plain
// forbidden 403, which only a human can repair.
func TestTransientCLIErrorAddsRateLimitStatuses(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         bool
	}{
		{"secondary rate limit 429", "gh: You have exceeded a secondary rate limit. (HTTP 429)", true},
		{"secondary rate limit 403", "gh: You have exceeded a secondary rate limit. (HTTP 403)", true},
		{"primary rate limit 403", "gh: API rate limit exceeded for 203.0.113.7. (HTTP 403)", true},
		{"client timeout", `Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, true},
		{"forbidden without a rate limit stays permanent", "gh: Resource not accessible by integration (HTTP 403)", false},
		{"canceled call stays permanent", `Get "https://api.github.com/": context canceled`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientCLIError(tc.stderr); got != tc.want {
				t.Fatalf("isTransientCLIError(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

// gh's own client timeout on a pure read is waitable evidence: the read
// retries within its bounded budget and the exhausted error keeps the class.
func TestReadOnlyClientTimeoutRetriesWithinBudget(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\n' >&2
exit 1
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.viewPR(t.Context(), config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
	if calls := callCount(t, counter); calls != 3 || err == nil || !strings.Contains(err.Error(), "Client.Timeout exceeded") {
		t.Fatalf("client timeout after %d calls: %v, want an error after the three-attempt budget", calls, err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("FailureClassOf(%v) = %q, %t; want waitable", err, class, ok)
	}
}

// failingGH installs a fake gh that always fails with the given stderr.
func failingGH(t *testing.T, stderr string) {
	t.Helper()
	fakeGH(t, `printf '%s\n' "$FIXTURE_STDERR" >&2
exit 1
`)
	t.Setenv("FIXTURE_STDERR", stderr)
}

// hangingGH installs a fake gh that never finishes on its own.
func hangingGH(t *testing.T) {
	t.Helper()
	fakeGH(t, "exec sleep 20\n")
}

// TestCommandFailureCarriesItsClass reads the failure class of a failed
// Client.command invocation, straight from the typed exit failure and through
// any wrapping, so every layer between the call and a pause sees one
// classification instead of re-deriving its own from the stderr.
func TestCommandFailureCarriesItsClass(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         gitexec.FailureClass
	}{
		// Waiting resolves these on their own.
		{"secondary rate limit 429", "gh: You have exceeded a secondary rate limit. (HTTP 429)", gitexec.FailureWaitable},
		{"secondary rate limit 403", "gh: You have exceeded a secondary rate limit. (HTTP 403)", gitexec.FailureWaitable},
		{"http 500", "gh: server error (HTTP 500)", gitexec.FailureWaitable},
		{"http 502", "gh: server error (HTTP 502)", gitexec.FailureWaitable},
		{"http 503", "gh: server error (HTTP 503)", gitexec.FailureWaitable},
		{"http 504", "gh: server error (HTTP 504)", gitexec.FailureWaitable},
		{"connection reset", "dial tcp 140.82.112.3:443: connection reset by peer", gitexec.FailureWaitable},
		{"io timeout", `Get "https://api.github.com/": i/o timeout`, gitexec.FailureWaitable},
		{"client timeout", `Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, gitexec.FailureWaitable},
		{"tls handshake timeout", "dial tcp: TLS handshake timeout", gitexec.FailureWaitable},
		{"graphql server error", "GraphQL: Something went wrong while executing your query (request ID ABCD:1234)", gitexec.FailureWaitable},
		// Explicit transport evidence without any status (#491).
		{"historical two-line connect failure", "error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com", gitexec.FailureWaitable},
		{"connection refused", "dial tcp 140.82.112.3:443: connect: connection refused", gitexec.FailureWaitable},
		{"broken pipe", "error posting to api.github.com/incomings/abc: write |1: broken pipe", gitexec.FailureWaitable},
		{"http2 goaway", `http2: server sent GOAWAY and closed the connection; LastStreamID=199, ErrCode=NO_ERROR, debug=""`, gitexec.FailureWaitable},
		{"response header timeout", `Post "https://api.github.com/graphql": net/http: timeout awaiting response headers`, gitexec.FailureWaitable},
		{"http 408", "gh: request timed out (HTTP 408)", gitexec.FailureWaitable},
		// The rest of the 5xx range answers like any server error.
		{"http 501", "gh: not implemented (HTTP 501)", gitexec.FailureWaitable},
		// Any structured ordinary 4xx is a rejected request (#491): the
		// status vetoes the transport phrases beside it, GraphQL string or
		// not. Before this fix, a 409 with connection refused was waitable.
		{"http 409 with connection refused", "gh: merge conflict (HTTP 409) dial tcp 140.82.112.3:443: connect: connection refused", gitexec.FailureDeterministic},
		// A structured statusless GraphQL rejection proves a refused request.
		{"statusless graphql rejection", "GraphQL: Could not resolve to a PullRequest with the number of 17.", gitexec.FailureDeterministic},
		// A Go HTTP/2 stream reset is transport evidence, with the http2
		// record naming it.
		{"http2 stream error", `Post "https://api.github.com/graphql": http2: stream error: stream ID 5; PROTOCOL_ERROR`, gitexec.FailureWaitable},
		// Generic advice about the network is not gh's diagnostic.
		{"bare internet-connection advice", "please check your internet connection and try again", gitexec.FailureDeterministic},
		// Attribution: rate-limit words away from the status cannot turn a
		// clear 403 rejection into a retry.
		{"clear 403 beside unrelated rate-limit words", "gh: Resource not accessible by integration (HTTP 403); endpoint history mentions rate limit", gitexec.FailureNeedsHuman},
		// Attribution is per diagnostic record (#491): rate-limit words on
		// another record of the same capture cannot attribute this 403.
		{"rate-limit words on another record", "rate limit reset scheduled\ngh: Resource not accessible by integration (HTTP 403)", gitexec.FailureNeedsHuman},

		// Only a human can repair these.
		{"bad credentials", "gh: Bad credentials (HTTP 401)", gitexec.FailureNeedsHuman},
		{"integration forbidden", "gh: Resource not accessible by integration (HTTP 403)", gitexec.FailureNeedsHuman},
		{"proxy authentication", "CONNECT tunnel failed, response 407", gitexec.FailureNeedsHuman},
		{"unknown certificate authority", `gh: Post "https://api.github.com/graphql": tls: failed to verify certificate: x509: certificate signed by unknown authority`, gitexec.FailureNeedsHuman},

		// Everything else keeps its existing handling.
		{"not found", "gh: Not Found (HTTP 404)", gitexec.FailureDeterministic},
		// A normal 499 stays deterministic: ordinary reads must not replay it.
		{"http 499", "gh: server unavailable (HTTP 499)", gitexec.FailureDeterministic},
		// Explicit rejections keep their class even with misleading network words.
		{"graphql rejection with 499 beats network words", "GraphQL: Something went wrong while executing your query (HTTP 499) connection reset", gitexec.FailureDeterministic},
		{"credentials beat network words", "gh: Bad credentials (HTTP 401) after GOAWAY and broken pipe", gitexec.FailureNeedsHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failingGH(t, tc.stderr)
			c := New(nil)
			_, err := c.Command(t.Context(), config.Repo{Repo: "testorg/project"}, "gh", "api", "user")
			if err == nil {
				t.Fatal("the failed command must surface an error")
			}
			var failure *commandError
			if !errors.As(err, &failure) {
				t.Fatalf("want a typed command failure, got %T: %v", err, err)
			}
			wrapped := fmt.Errorf("repos: %w", err)
			for _, candidate := range []error{failure, err, wrapped} {
				class, ok := gitexec.FailureClassOf(candidate)
				if !ok || class != tc.want {
					t.Fatalf("FailureClassOf(%v) = %q, %t; want %q, true — the class must survive wrapping", candidate, class, ok, tc.want)
				}
			}
		})
	}
}

// A call a caller deadline ended is a remote call that ran out of time: it
// must carry the waitable class, like any read that resolves by waiting.
func TestDeadlineEndedCommandIsWaitable(t *testing.T) {
	hangingGH(t)
	c := New(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	_, err := c.Command(ctx, config.Repo{Repo: "testorg/project"}, "gh", "api", "user")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a deadline, got %v", err)
	}
	var failure *cliFailure
	if !errors.As(err, &failure) {
		t.Fatalf("want a typed cancellation diagnostic, got %T: %v", err, err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("FailureClassOf(%v) = %q, %t; want %q, true for a call that ran out of time", err, class, ok, gitexec.FailureWaitable)
	}
}

// An ordinary execution PR read that first hits the historical gh two-line
// connect failure recovers on its second attempt within the bounded budget:
// the lifecycle read continues and nothing replays the failed attempt.
func TestViewPRTwoLineConnectFailureRetriesThenRecovers(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$1 $2 $3" = "pr view 17" ] || exit 31
if [ "$n" -eq 1 ]; then
  printf 'error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com\n' >&2
  exit 1
fi
printf '%s\n' '{"number":17,"url":"https://github.com/testorg/project/pull/17","state":"open","headRefName":"candidate","headRefOid":"headsha","baseRefName":"main","baseRefOid":"basesha","isCrossRepository":false}'
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	pr, err := c.GetPRLifecycle(t.Context(), config.Repo{Repo: "testorg/project"}, 17)
	if calls := callCount(t, counter); calls != 2 || err != nil || pr.Number != 17 {
		t.Fatalf("lifecycle read after %d calls: pr=%v err=%v; want recovery on call 2", calls, pr, err)
	}
}

// A persistently refused connection exhausts the read budget: the surfaced
// error, the retry decision and the persisted label all share the waitable
// classification of the same complete stderr evidence.
func TestViewPRConnectionRefusedExhaustionKeepsWaitableClass(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$1 $2 $3" = "pr view 17" ] || exit 31
printf 'dial tcp 140.82.112.3:443: connect: connection refused\n' >&2
exit 1
`)
	var labels []string
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	c.OnDiagnostic = func(_ context.Context, d Diagnostic) { labels = append(labels, d.PersistLabel()) }
	_, err := c.GetPRLifecycle(t.Context(), config.Repo{Repo: "testorg/project"}, 17)
	if calls := callCount(t, counter); calls != 3 || err == nil {
		t.Fatalf("connection refused after %d calls: %v; want exhaustion at the three-attempt budget", calls, err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("FailureClassOf(%v) = %q, %t; want waitable", err, class, ok)
	}
	for _, label := range labels {
		if !strings.Contains(label, "class=transient") {
			t.Fatalf("diagnostic label %q does not share the waitable classification", label)
		}
	}
}

// A plain HTTP 499 on an ordinary PR read names no transient transport
// evidence: the read runs once and the failure stays deterministic.
func TestViewPRPlainHTTP499DoesNotRetry(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$1 $2 $3" = "pr view 17" ] || exit 31
printf 'gh: server unavailable (HTTP 499)\n' >&2
exit 1
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.GetPRLifecycle(t.Context(), config.Repo{Repo: "testorg/project"}, 17)
	if calls := callCount(t, counter); calls != 1 || err == nil {
		t.Fatalf("HTTP 499 after %d calls: %v; want a single deterministic failure", calls, err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureDeterministic {
		t.Fatalf("FailureClassOf(%v) = %q, %t; want deterministic", err, class, ok)
	}
}

// An incomplete capture proves nothing: killed mid-line, its transport words
// authorize no retry and carry no failure class, even though the visible
// text would have been waitable evidence on a complete capture.
func TestTruncatedCaptureDoesNotAuthorizeRetry(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'connection refused' >&2
kill -TERM $$
`)
	c := New(nil)
	c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := c.viewPR(t.Context(), config.Repo{Repo: "testorg/project"}, 17, prLifecycleFields)
	if calls := callCount(t, counter); calls != 1 || err == nil {
		t.Fatalf("truncated evidence after %d calls: %v; want a single attempt", calls, err)
	}
	var failure *commandError
	if !errors.As(err, &failure) {
		t.Fatalf("want a typed command failure, got %T: %v", err, err)
	}
	if failure.StderrState() != SourceTruncated {
		t.Fatalf("capture state = %q, want %q", failure.StderrState(), SourceTruncated)
	}
	if class, ok := gitexec.FailureClassOf(failure); ok {
		t.Fatalf("FailureClassOf(%v) = %q, %t; an incomplete capture must carry no class", failure, class, ok)
	}
}

// An explicitly canceled call carries no failure class: cancellation is a
// decision, not evidence of an external failure.
func TestCanceledCommandCarriesNoClass(t *testing.T) {
	hangingGH(t)
	c := New(nil)
	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	_, err := c.Command(ctx, config.Repo{Repo: "testorg/project"}, "gh", "api", "user")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancellation, got %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); ok {
		t.Fatalf("FailureClassOf(%v) = %q, %t; a cancellation must carry no failure class", err, class, ok)
	}
}

// TestCLIShimEvidencePrecedence drives the real gh shim end to end with the
// stderr shapes #491 cares about, and checks both the retry decision and the
// surfaced class: unknown prose alone never retries; unknown prose beside a
// structured transient status retries within the bounded budget; mixed
// rejection evidence (a structured 4xx beside transport phrases) runs once
// and stays deterministic.
func TestCLIShimEvidencePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		wantCalls    int
		want         gitexec.FailureClass
	}{
		{"unknown prose alone", "gh: something quite unexpected happened to this call\n", 1, gitexec.FailureDeterministic},
		{"unknown prose with structured transient status", "gh: something quite unexpected happened to this call (HTTP 503)\n", 3, gitexec.FailureWaitable},
		{"unknown prose with structured timeout status", "gh: something quite unexpected happened to this call (HTTP 408)\n", 3, gitexec.FailureWaitable},
		{"mixed rejection: 4xx beside transport phrases", "gh: validation failed for this call (HTTP 422) with connection refused and early eof\n", 1, gitexec.FailureDeterministic},
		{"mixed rejection: graphql rejection beside reset", "GraphQL: Could not resolve to a PullRequest with the number of 17. connection reset by peer\n", 1, gitexec.FailureDeterministic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGH(t, counter, `[ "$1 $2 $3" = "pr view 17" ] || exit 31
printf '%s\n' "$FIXTURE_STDERR" >&2
exit 1
`)
			t.Setenv("FIXTURE_STDERR", tc.stderr)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			_, err := c.GetPRLifecycle(t.Context(), config.Repo{Repo: "testorg/project"}, 17)
			if calls := callCount(t, counter); calls != tc.wantCalls || err == nil {
				t.Fatalf("after %d calls: %v; want %d attempts and an error", calls, err, tc.wantCalls)
			}
			if class, ok := gitexec.FailureClassOf(err); !ok || class != tc.want {
				t.Fatalf("FailureClassOf(%v) = %q, %t; want %q", err, class, ok, tc.want)
			}
		})
	}
}

package github

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// ghIncludeResponse renders the structured stdout gh v2.96+ prints with
// --include even when it exits non-zero: a real status line, headers, the
// mixed LF/CRLF header-body separator and the JSON body from $RESPONSE_BODY.
func ghIncludeResponse(statusLine string) string {
	return "printf 'HTTP/1.1 " + statusLine +
		"\\ncontent-type: application/json; charset=utf-8\\nx-github-request-id: FIXTURE\\n\\r\\n%s\\n' \"$RESPONSE_BODY\"\nexit 1\n"
}

func TestListRepositoryLabelsPaginatesEveryPage(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `case "$*" in
  "api --hostname github.com repos/testorg/project/labels --method GET --paginate --slurp -f per_page=100")
    printf '%s\n' '[[{"name":"bug"},{"name":"p1"}],[{"name":"p2"}]]';;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 31;;
esac
`)
	labels, err := New(nil).ListRepositoryLabels(t.Context(), config.Repo{Repo: "testorg/project"})
	if err != nil || strings.Join(labels, ",") != "bug,p1,p2" {
		t.Fatalf("repository labels = %v, error = %v", labels, err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("paginated read invoked gh %d times, want 1", calls)
	}
}

func TestListIssueLabelsPaginatesEveryPage(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `case "$*" in
  "api --hostname github.com repos/testorg/project/issues/113/labels --method GET --paginate --slurp -f per_page=100")
    printf '%s\n' '[[{"name":"bug"}],[{"name":"needs triage"}]]';;
  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 31;;
esac
`)
	labels, err := New(nil).ListIssueLabels(t.Context(), config.Repo{Repo: "testorg/project"}, 113)
	if err != nil || strings.Join(labels, ",") != "bug,needs triage" {
		t.Fatalf("issue labels = %v, error = %v", labels, err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("paginated read invoked gh %d times, want 1", calls)
	}
}

func TestEnsureLabelSendsOneCreatePOSTWithIsolatedEnv(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("GH_HOST", "ambient.example")
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$#" -eq 13 ] &&
[ "$*" = 'api --hostname github.com repos/Org/Repo/labels --method POST --include -f name=clickvibe -f color=d73a4a -f description=Managed by clickvibe' ] &&
[ "$GH_CONFIG_DIR" = /cfg/repo ] && [ -z "$GH_TOKEN" ] && [ -z "$GH_HOST" ] &&
[ "$GH_PROMPT_DISABLED" = 1 ] && [ "$LC_ALL" = C ] || { echo 'unexpected gh invocation or environment' >&2; exit 31; }
printf '%s\n' '{"name":"clickvibe","color":"d73a4a","description":"Managed by clickvibe"}'
`)
	repo := config.Repo{Repo: "Org/Repo", GHConfigDir: "/cfg/repo"}
	if err := New(nil).EnsureLabel(t.Context(), repo, "clickvibe", "d73a4a", "Managed by clickvibe"); err != nil {
		t.Fatal(err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("ensure label invoked gh %d times, want exactly one single-shot POST", calls)
	}
}

func TestEnsureLabelOmitsEmptyOptionalFieldsAndPassesValuesUntrimmed(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$#" -eq 11 ] &&
[ "$*" = 'api --hostname github.com repos/testorg/project/labels --method POST --include -f name=clickvibe -f color= d73a4a ' ] || { echo 'unexpected gh invocation' >&2; exit 31; }
printf '%s\n' '{"name":"clickvibe"}'
`)
	if err := New(nil).EnsureLabel(t.Context(), config.Repo{Repo: "testorg/project"}, "clickvibe", " d73a4a ", ""); err != nil {
		t.Fatal(err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("ensure label invoked gh %d times, want 1", calls)
	}
}

// TestEnsureLabelStructuredAlreadyExistsIsBenign: an actual HTTP 422 whose
// structured JSON errors consist solely of resource Label, field name, code
// already_exists is the one benign create outcome — exactly one gh call,
// never another POST, no verification read, no PATCH.
func TestEnsureLabelStructuredAlreadyExistsIsBenign(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RESPONSE_BODY", `{"message":"Validation Failed","errors":[{"resource":"Label","field":"name","code":"already_exists"}],"documentation_url":"https://docs.github.com/rest"}`)
	countingGH(t, counter, ghIncludeResponse("422 Unprocessable Entity"))
	err := New(nil).EnsureLabel(t.Context(), config.Repo{Repo: "testorg/project"}, "bug", "d73a4a", "")
	if err != nil {
		t.Fatalf("structured already_exists must be benign, got %v", err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("confirmed already_exists invoked gh %d times, want exactly 1", calls)
	}
}

// TestEnsureLabelUnrelated422StaysActionable: every 422 without the exact
// structured duplicate evidence must stay actionable — misleading
// "already exists" text, unrelated validation entries, duplicate evidence
// mixed with unrelated entries, duplicate codes on non-label resources,
// generic payloads without an errors array, and unparseable stdout all
// surface as one redacted, single-line failure after exactly one POST.
func TestEnsureLabelUnrelated422StaysActionable(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		hideBody   bool
	}{
		{
			name: "misleading already-exists message with unrelated color validation",
			body: `{"message":"Validation Failed: name already exists","errors":[{"resource":"Label","field":"color","code":"custom","message":"color is invalid"}],"documentation_url":"https://docs.github.com/rest"}`,
		},
		{
			name: "duplicate evidence mixed with unrelated validation",
			body: `{"message":"Validation Failed","errors":[{"resource":"Label","field":"name","code":"already_exists"},{"resource":"Label","field":"description","code":"too_long","message":"description is too long"}]}`,
		},
		{
			name: "duplicate code on a non-label resource",
			body: `{"message":"Validation Failed","errors":[{"resource":"Repository","field":"name","code":"already_exists"}]}`,
		},
		{
			name: "generic payload without structured errors",
			body: `{"message":"Validation Failed","documentation_url":"https://docs.github.com/rest"}`,
		},
		{
			name:     "no parseable HTTP response on stdout",
			hideBody: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			if tc.hideBody {
				countingGH(t, counter, `[ "$#" -eq 11 ] &&
[ "$*" = 'api --hostname github.com repos/testorg/project/labels --method POST --include -f name=bug -f color=d73a4a' ] || exit 31
printf 'gh: Validation Failed (HTTP 422)\n' >&2
exit 1
`)
			} else {
				t.Setenv("RESPONSE_BODY", tc.body)
				countingGH(t, counter, `[ "$#" -eq 11 ] &&
[ "$*" = 'api --hostname github.com repos/testorg/project/labels --method POST --include -f name=bug -f color=d73a4a' ] || exit 31
printf 'gh: Validation Failed (HTTP 422)\n' >&2
`+ghIncludeResponse("422 Unprocessable Entity"))
			}
			err := New(nil).EnsureLabel(t.Context(), config.Repo{Repo: "testorg/project"}, "bug", "d73a4a", "")
			if err == nil {
				t.Fatal("unrelated 422 validation failure must stay actionable")
			}
			msg := err.Error()
			if !strings.Contains(msg, `ensure label "bug" in testorg/project`) ||
				!strings.Contains(msg, "Validation Failed (HTTP 422)") ||
				strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("failure lost phase context, fixture stderr evidence, or kept raw whitespace: %q", msg)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("unconfirmed 422 invoked gh %d times, want exactly 1 (never another POST, never a masking GET)", calls)
			}
		})
	}
}

// TestEnsureLabelOtherFailuresStayActionable: an actual 401 is never benign,
// keeps the redacted CLI evidence, and triggers exactly one POST.
func TestEnsureLabelOtherFailuresStayActionable(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RESPONSE_BODY", `{"message":"Bad credentials","documentation_url":"https://docs.github.com/rest"}`)
	countingGH(t, counter, `printf 'Authorization: Bearer ghs_LABELSECRET\n' >&2
`+ghIncludeResponse("401 Unauthorized"))
	err := New(nil).EnsureLabel(t.Context(), config.Repo{Repo: "testorg/project"}, "bug", "d73a4a", "")
	if err == nil {
		t.Fatal("non-validation create failure must stay actionable")
	}
	msg := err.Error()
	if !strings.Contains(msg, `ensure label "bug" in testorg/project`) || !strings.Contains(msg, "Bearer [REDACTED]") {
		t.Fatalf("failure lost phase context or redacted evidence: %q", msg)
	}
	if strings.Contains(msg, "ghs_LABELSECRET") || strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("failure exposed a secret or retained raw whitespace: %q", msg)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("non-422 failure invoked gh %d times, want exactly 1", calls)
	}
}

func TestEnsureLabelRejectsInvalidInputWithoutInvokingGH(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, "exit 0\n")
	client := New(nil)
	for _, tc := range []struct {
		name, repo, label string
	}{
		{"invalid repository", "testorg/..", "bug"},
		{"empty label name", "testorg/project", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := client.EnsureLabel(t.Context(), config.Repo{Repo: tc.repo}, tc.label, "d73a4a", ""); err == nil {
				t.Fatal("invalid ensure-label input accepted")
			}
		})
	}
	if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid inputs should never invoke gh, stat error = %v", err)
	}
}

func TestAddIssueLabelSendsArrayFieldWithIsolatedEnv(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("GH_CONFIG_DIR", "/ambient/gh")
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `[ "$#" -eq 8 ] &&
[ "$*" = 'api --hostname github.com repos/Org/Repo/issues/113/labels --method POST -f labels[]=bug' ] &&
[ "$GH_CONFIG_DIR" = /cfg/repo ] && [ -z "$GH_TOKEN" ] || { echo 'unexpected gh invocation or environment' >&2; exit 31; }
printf '%s\n' '[{"name":"bug"},{"name":"p1"}]'
`)
	repo := config.Repo{Repo: "Org/Repo", GHConfigDir: "/cfg/repo"}
	if err := New(nil).AddIssueLabel(t.Context(), repo, 113, "bug"); err != nil {
		t.Fatal(err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("add label invoked gh %d times, want exactly one single-shot POST", calls)
	}
}

// TestAddIssueLabelFailureIsActionableAndNeverRetried: a transient-looking
// write failure surfaces once, redacted and single-line, keeping the label
// and issue context — and is replayed zero times.
func TestAddIssueLabelFailureIsActionableAndNeverRetried(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'gh: server unavailable (HTTP 503)\nAuthorization: Bearer ghs_ADDSECRET\n' >&2
exit 1
`)
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	err := client.AddIssueLabel(t.Context(), config.Repo{Repo: "testorg/project"}, 113, "bug")
	if err == nil {
		t.Fatal("write failure must surface as an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `add label "bug" to testorg/project#113`) ||
		!strings.Contains(msg, "server unavailable (HTTP 503)") {
		t.Fatalf("failure lost phase or cause context: %q", msg)
	}
	if strings.Contains(msg, "ghs_ADDSECRET") || strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("failure exposed a secret or retained raw whitespace: %q", msg)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("add label replayed a write %d times, want exactly 1", calls)
	}
}

// TestRemoveIssueLabelEscapesLabelPerSegment pins the exact per-segment
// escaping of the DELETE path: the exact supplied value keeps its
// surrounding spaces, spaces stay in one segment, and colons, slashes and
// whole-segment dotdot forms are escaped so gh placeholders and server path
// normalization can never redirect or split the segment.
func TestRemoveIssueLabelEscapesLabelPerSegment(t *testing.T) {
	for _, tc := range []struct {
		name, label, segment string
	}{
		{"space stays one segment", "help wanted", "help%20wanted"},
		{"surrounding spaces are preserved exactly", " help wanted ", "%20help%20wanted%20"},
		{"slash is escaped not split", "needs/triage", "needs%2Ftriage"},
		{"colon is escaped for gh placeholders", "ci:blocked", "ci%3Ablocked"},
		{"whole-segment dotdot is encoded", "..", "%2E%2E"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGH(t, counter, `[ "$#" -eq 7 ] &&
[ "$*" = 'api --hostname github.com repos/testorg/project/issues/113/labels/`+tc.segment+` --method DELETE --include' ] || { echo 'unexpected gh invocation' >&2; exit 31; }
printf 'HTTP/1.1 204 No Content\nx-github-request-id: 204A\n\r\n'
`)
			if err := New(nil).RemoveIssueLabel(t.Context(), config.Repo{Repo: "testorg/project"}, 113, tc.label); err != nil {
				t.Fatal(err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("remove label invoked gh %d times, want exactly one single-shot DELETE", calls)
			}
		})
	}
}

// TestRemoveIssueLabelMissingLabelIsBenign: an actual HTTP 404 means the
// label was not on the issue — the desired end state already holds — so it
// is not an error and never replayed.
func TestRemoveIssueLabelMissingLabelIsBenign(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RESPONSE_BODY", `{"message":"Label does not exist","documentation_url":"https://docs.github.com/rest"}`)
	countingGH(t, counter, ghIncludeResponse("404 Not Found"))
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	if err := client.RemoveIssueLabel(t.Context(), config.Repo{Repo: "testorg/project"}, 113, "bug"); err != nil {
		t.Fatalf("404 on deletion must be benign, got %v", err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("benign 404 invoked gh %d times, want exactly 1", calls)
	}
}

// TestRemoveIssueLabelMissingLabel404ConfirmedByTruncatedBody: the verified
// status line alone confirms benign deletion — a body truncated against its
// declared Content-Length never blocks the 404, because remove reads no body.
func TestRemoveIssueLabelMissingLabel404ConfirmedByTruncatedBody(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `printf 'HTTP/1.1 404 Not Found\ncontent-type: application/json; charset=utf-8\ncontent-length: 999\n\r\n{"message":"Label does not exist"\n'
exit 1
`)
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	if err := client.RemoveIssueLabel(t.Context(), config.Repo{Repo: "testorg/project"}, 113, "bug"); err != nil {
		t.Fatalf("header-verified 404 with truncated body must be benign, got %v", err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("benign 404 invoked gh %d times, want exactly 1", calls)
	}
}

// TestRemoveIssueLabelNon404WithMisleadingStderrStaysActionable: a 500
// response whose stderr merely embeds "HTTP 404" text must stay an error —
// the actual structured status governs, never stderr scraping.
func TestRemoveIssueLabelNon404WithMisleadingStderrStaysActionable(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	t.Setenv("RESPONSE_BODY", `{"message":"Server Error"}`)
	countingGH(t, counter, `printf 'gh: server error (HTTP 404)\n' >&2
`+ghIncludeResponse("500 Internal Server Error"))
	err := New(nil).RemoveIssueLabel(t.Context(), config.Repo{Repo: "testorg/project"}, 113, "bug")
	if err == nil {
		t.Fatal("a misleading stderr 404 must never mask an actual non-404 failure")
	}
	msg := err.Error()
	if !strings.Contains(msg, `remove label "bug" from testorg/project#113`) {
		t.Fatalf("failure lost phase context: %q", msg)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("non-404 deletion failure replayed %d times, want exactly 1", calls)
	}
}

func TestIssueLabelInputValidationSkipsGH(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, "exit 0\n")
	client := New(nil)
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"list labels zero number", func() error {
			_, err := client.ListIssueLabels(ctx, config.Repo{Repo: "testorg/project"}, 0)
			return err
		}},
		{"list labels negative number", func() error {
			_, err := client.ListIssueLabels(ctx, config.Repo{Repo: "testorg/project"}, -1)
			return err
		}},
		{"list labels invalid repository", func() error {
			_, err := client.ListIssueLabels(ctx, config.Repo{Repo: "testorg/.."}, 113)
			return err
		}},
		{"add label zero number", func() error {
			return client.AddIssueLabel(ctx, config.Repo{Repo: "testorg/project"}, 0, "bug")
		}},
		{"add label empty name", func() error {
			return client.AddIssueLabel(ctx, config.Repo{Repo: "testorg/project"}, 113, " ")
		}},
		{"add label invalid repository", func() error {
			return client.AddIssueLabel(ctx, config.Repo{Repo: "bad/../repo"}, 113, "bug")
		}},
		{"remove label negative number", func() error {
			return client.RemoveIssueLabel(ctx, config.Repo{Repo: "testorg/project"}, -2, "bug")
		}},
		{"remove label empty name", func() error {
			return client.RemoveIssueLabel(ctx, config.Repo{Repo: "testorg/project"}, 113, "")
		}},
		{"remove label invalid repository", func() error {
			return client.RemoveIssueLabel(ctx, config.Repo{Repo: "testorg/.."}, 113, "bug")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil {
				t.Fatal("invalid label input accepted")
			}
		})
	}
	if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid inputs should never invoke gh, stat error = %v", err)
	}
}

// TestLabelMutationsNeverRetryAfterDeadline pins the write contract under
// cancellation: every label mutation is single-shot — a context deadline
// produces exactly one gh invocation, one typed abort keeping the
// single-shot mode, the deadline cause and the prior attempt's redacted
// stderr cause.
func TestLabelMutationsNeverRetryAfterDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		call         func(*Client, context.Context, config.Repo) error
	}{
		{"ensure label", `ensure label "bug" in testorg/project`, func(c *Client, ctx context.Context, repo config.Repo) error {
			return c.EnsureLabel(ctx, repo, "bug", "d73a4a", "")
		}},
		{"add issue label", `add label "bug" to testorg/project#113`, func(c *Client, ctx context.Context, repo config.Repo) error {
			return c.AddIssueLabel(ctx, repo, 113, "bug")
		}},
		{"remove issue label", `remove label "bug" from testorg/project#113`, func(c *Client, ctx context.Context, repo config.Repo) error {
			return c.RemoveIssueLabel(ctx, repo, 113, "bug")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			ready := counter + ".ready"
			t.Setenv("LABEL_DEADLINE_READY", ready)
			countingGH(t, counter, `printf 'gh: server unavailable (HTTP 503)\nAuthorization: Bearer ghs_DEADLINESECRET\n' >&2
: > "$LABEL_DEADLINE_READY"
exec sleep 30
`)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			// Land the deadline only once the fake gh has written its stderr
			// and is parked in exec sleep: a fixed 300ms budget raced process
			// spawn latency, and on macOS it regularly fired before the fake
			// gh had even recorded the invocation.
			wc := newWindowContext()
			fireWhenFileAppears(t, ready, wc.expire)

			err := tc.call(c, wc, config.Repo{Repo: "testorg/project"})
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Fatalf("want context deadline exceeded, got %v", err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("deadline produced %d calls, want 1 (writes are never retried)", calls)
			}
			var abort *cliFailure
			if !errors.As(err, &abort) {
				t.Fatalf("deadline error lost its typed cancellation diagnostic: %v", err)
			}
			if abort.Mode() != ModeSingle || abort.Attempt() != 1 {
				t.Errorf("deadline error lost its operation: mode=%s attempt=%d", abort.Mode(), abort.Attempt())
			}
			if !errors.Is(abort.Cancelled(), context.DeadlineExceeded) {
				t.Errorf("cancellation diagnostic lost the deadline cause: %v", abort.Cancelled())
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, tc.prefix+": gh single-shot attempt 1 interrupted: context deadline exceeded") {
				t.Fatalf("deadline error lost the phase prefix %q: %q", tc.prefix, msg)
			}
			if !strings.Contains(msg, "captured stderr: gh: server unavailable (HTTP 503)") {
				t.Fatalf("deadline error lost the prior attempt's stderr cause: %q", msg)
			}
			if strings.Contains(msg, "ghs_DEADLINESECRET") || strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("deadline error exposed a secret or retained raw whitespace: %q", msg)
			}
		})
	}
}

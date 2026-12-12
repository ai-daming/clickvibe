package github

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// auditCommentGH installs a fake gh serving the audit comment lookup. The
// script rejects every invocation that is not exactly the bounded paginated
// comments listing or the phase-local publishing-identity read, so the
// lookup can never smuggle in a write, an extra listing or an unbounded
// pagination run.
func auditCommentGH(t *testing.T, counter, evidence string) {
	t.Helper()
	countingGH(t, counter, `
if [ "$#" -eq 10 ] && [ "$1 $2 $3" = 'api --hostname github.com' ] &&
   [ "$4" = 'repos/example/repo/issues/7/comments' ] &&
   [ "$5 $6" = '--method GET' ] &&
   [ "$7 $8" = '--paginate --slurp' ] &&
   [ "${9} ${10}" = '-f per_page=100' ]; then
	printf '%s' "$AUDIT_COMMENTS_EVIDENCE"
	exit 0
fi
if [ "$#" -eq 8 ] && [ "$*" = 'api --hostname github.com user --method GET --jq .login' ]; then
	printf 'daemon-actor\n'
	exit 0
fi
printf 'fake gh: unexpected audit comment lookup arguments\n' >&2
exit 50
`)
	t.Setenv("AUDIT_COMMENTS_EVIDENCE", evidence)
}

// auditCommentFixture renders one listing row for the target issue with the
// canonical issue identity.
func auditCommentFixture(id int64, login, body string) string {
	return fmt.Sprintf(`{"id":%d,"user":{"login":%q},"body":%q,"created_at":"2026-12-12T00:00:00Z","issue_url":"https://api.github.com/repos/example/repo/issues/7"}`,
		id, login, body)
}

// auditCommentEvidence renders one slurped pagination document: an outer
// array of comment pages around the given rows.
func auditCommentEvidence(rows ...string) string {
	return "[[" + strings.Join(rows, ",") + "]]"
}

func auditCommentLookup(t *testing.T, counter string) (AuditCommentLookup, error) {
	t.Helper()
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client.FindAuditCommentForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, 7, auditReviewMarker)
}

// assertAuditLookupDiagnostic keeps every lookup failure a bounded redacted
// single line that names its phase and never carries the marker.
func assertAuditLookupDiagnostic(t *testing.T, phase string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want a lookup failure")
	}
	message := err.Error()
	if !strings.HasPrefix(message, phase+":") {
		t.Fatalf("diagnostic lost the lookup phase: %q", message)
	}
	assertBoundedRedactedLine(t, message)
	assertAuditMarkerNeverLeaked(t, message)
}

func TestFindAuditCommentFindsExactOwnedMilestoneComment(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	// The publisher's rendering shape: prose, blank line, marker line, and
	// the trailing newline the milestone renderer appends.
	body := "🤖 ClickVibe — merged, awaiting acceptance\n\nPlease verify.\n\n" + auditReviewMarker + "\n"
	evidence := auditCommentEvidence(auditCommentFixture(91, auditFixtureActor, body))
	auditCommentGH(t, counter, evidence)

	got, err := auditCommentLookup(t, counter)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Comment.ID != 91 || got.Comment.Author != auditFixtureActor ||
		got.Comment.Body != body || got.Comment.CreatedAt.IsZero() {
		t.Fatalf("unexpected lookup evidence: %+v", got)
	}
	if calls := callCount(t, counter); calls != 2 {
		t.Fatalf("gh calls = %d, want the listing plus the ownership read", calls)
	}
}

func TestFindAuditCommentProvesAbsenceWithoutOwnershipRead(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
	}{
		{"no comments at all", "[]"},
		{"empty pagination evidence", "null"},
		{"only unrelated replies", auditCommentEvidence(
			auditCommentFixture(31, "collaborator", "a plain reply\n"),
			auditCommentFixture(32, auditFixtureActor, "another milestone body without a marker\n"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			auditCommentGH(t, counter, tc.evidence)
			got, err := auditCommentLookup(t, counter)
			if err != nil || got.Found || got.Comment.ID != 0 {
				t.Fatalf("got %+v, %v; want proven absence", got, err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("gh calls = %d, want only the listing read on absence", calls)
			}
		})
	}
}

func TestFindAuditCommentRejectsNearMissBodies(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"different task", "<!-- clickvibe:audit task=other kind=review key=review/run=7 -->"},
		{"different run", auditMarkerLine("review", "review/run=8")},
		{"different kind", auditMarkerLine("reconcile", "reconcile/rev=7")},
		{"marker embedded in a longer line", "text " + auditReviewMarker + " suffix"},
		{"prefix glued", "text" + auditReviewMarker},
		{"marker quoted inline", "the milestone marker is " + auditReviewMarker + " inside prose"},
		{"marker missing from every comment", "a milestone reply without any marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			auditCommentGH(t, counter, auditCommentEvidence(auditCommentFixture(41, auditFixtureActor, tc.body+"\n")))
			got, err := auditCommentLookup(t, counter)
			if err != nil || got.Found {
				t.Fatalf("got %+v, %v; want absence for %q", got, err, tc.body)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("gh calls = %d, want only the listing read", calls)
			}
		})
	}
}

func TestFindAuditCommentFailsClosedOnConflictingOrMalformedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		wantCalls      int
	}{
		{"two comments carry one marker", auditCommentEvidence(
			auditCommentFixture(51, auditFixtureActor, auditReviewMarker+"\n"),
			auditCommentFixture(52, auditFixtureActor, "intro\n"+auditReviewMarker+"\n")), 1},
		{"unidentifiable matched comment",
			auditCommentEvidence(auditCommentFixture(0, auditFixtureActor, auditReviewMarker+"\n")), 1},
		{"match bound to another issue", auditCommentEvidence(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"https://api.github.com/repos/example/repo/issues/9"}`), 1},
		{"match from another repository", auditCommentEvidence(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"https://api.github.com/repos/other/repo/issues/7"}`), 1},
		{"match without issue identity", auditCommentEvidence(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `"}`), 1},
		{"match over plain http", auditCommentEvidence(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"http://api.github.com/repos/example/repo/issues/7"}`), 1},
		{"foreign author of a copied marker",
			auditCommentEvidence(auditCommentFixture(54, "someone-else", auditReviewMarker+"\n")), 2},
		{"matched comment without an author",
			auditCommentEvidence(auditCommentFixture(55, "", auditReviewMarker+"\n")), 2},
		{"object instead of array", `{"id":9,"body":"x"}`, 1},
		{"malformed json", `[{broken`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			auditCommentGH(t, counter, tc.evidence)
			got, err := auditCommentLookup(t, counter)
			if got.Found || got.Comment.ID != 0 {
				t.Fatalf("got %+v; want a fail-closed lookup", got)
			}
			assertAuditLookupDiagnostic(t, "audit comment lookup", err)
			if calls := callCount(t, counter); calls != tc.wantCalls {
				t.Fatalf("gh calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestFindAuditCommentFailsClosedBeyondThePageBound(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	pages := make([]string, 0, auditCommentMaxPages+1)
	for i := 0; i <= auditCommentMaxPages; i++ {
		pages = append(pages, "["+auditCommentFixture(int64(i+1), auditFixtureActor, "unrelated\n")+"]")
	}
	auditCommentGH(t, counter, "["+strings.Join(pages, ",")+"]")
	got, err := auditCommentLookup(t, counter)
	if got.Found || got.Comment.ID != 0 {
		t.Fatalf("got %+v; want a fail-closed lookup", got)
	}
	assertAuditLookupDiagnostic(t, "audit comment lookup", err)
	if !strings.Contains(err.Error(), fmt.Sprint(auditCommentMaxPages)) {
		t.Fatalf("diagnostic lost the page bound: %q", err.Error())
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want the single listing read", calls)
	}
}

func TestFindAuditCommentBoundedReadRetriesThenFailsTyped(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		retryable    bool
	}{
		{"transient listing failure", "gh: HTTP 502\n", true},
		{"permanent listing failure", "gh: HTTP 404 Not Found\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGH(t, counter, `
[ "$#" -eq 10 ] && [ "$4" = 'repos/example/repo/issues/7/comments' ] || exit 60
printf '%s' "$AUDIT_LOOKUP_STDERR" >&2
exit 1
`)
			t.Setenv("AUDIT_LOOKUP_STDERR", tc.stderr)
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindAuditCommentForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, 7, auditReviewMarker)
			if got.Found || got.Comment.ID != 0 {
				t.Fatalf("got %+v; want a failed lookup", got)
			}
			want := 3
			if !tc.retryable {
				want = 1
			}
			if calls := callCount(t, counter); calls != want {
				t.Fatalf("gh calls = %d, want %d", calls, want)
			}
			var cli *commandError
			if !errors.As(err, &cli) {
				t.Fatalf("err lost the typed CLI cause: %v", err)
			}
			if cli.retryable() != tc.retryable {
				t.Fatalf("retryable = %v, want %v", cli.retryable(), tc.retryable)
			}
			if RetryableAuditRead(err) != tc.retryable {
				t.Fatalf("RetryableAuditRead = %v, want %v", RetryableAuditRead(err), tc.retryable)
			}
			message := err.Error()
			if strings.Contains(message, "fixtureCommentCredential") {
				t.Fatalf("diagnostic leaked a credential: %q", message)
			}
			assertAuditLookupDiagnostic(t, "audit comment lookup", err)
		})
	}
}

func TestFindAuditCommentValidatesInputsBeforeAnyCall(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	countingGH(t, counter, "exit 0")
	client := New(nil)
	for _, marker := range []string{
		"",
		"review/run=7",
		"<!-- clickvibe:audit task=t kind=review key=review/run=0 -->",
		"<!-- clickvibe:audit task=t kind=review key=review/run=07 -->",
		"<!-- clickvibe:audit task=t kind=unknown key=review/run=7 -->",
		"<!-- clickvibe:audit task=t kind=review key=reconcile/rev=7 -->",
	} {
		got, err := client.FindAuditCommentForReconciliation(t.Context(),
			config.Repo{Repo: "example/repo"}, 7, marker)
		if err == nil || got.Found {
			t.Fatalf("marker %q: got %+v, %v; want a rejected marker", marker, got, err)
		}
		assertAuditLookupDiagnostic(t, "audit comment lookup", err)
	}
	if got, err := client.FindAuditCommentForReconciliation(t.Context(),
		config.Repo{Repo: "invalid"}, 7, auditReviewMarker); err == nil || got.Found {
		t.Fatalf("invalid repository identity must fail: %+v, %v", got, err)
	}
	if got, err := client.FindAuditCommentForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, 0, auditReviewMarker); err == nil || got.Found {
		t.Fatalf("zero issue number must fail: %+v, %v", got, err)
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("gh calls = %d, want zero calls for invalid inputs", calls)
	}
}

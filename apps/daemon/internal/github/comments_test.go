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
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// auditCommentGH installs a fake gh serving the audit comment lookup's
// listing one explicit per_page/page GET at a time, one fixture page per
// requested page number (AUDIT_COMMENTS_PAGE1, ...; later pages default to
// the documented valid empty response). The script rejects every invocation
// that is not exactly the bounded listing read or the phase-local
// publishing-identity read, so the lookup can never smuggle in a write, an
// extra listing or an unbounded pagination run.
func auditCommentGH(t *testing.T, pages ...string) string {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `
if [ "$#" -eq 6 ] && [ "$1 $2 $3" = 'api --hostname github.com' ] &&
   case "$4" in 'repos/example/repo/issues/7/comments?per_page=100&page='[0-9]|'repos/example/repo/issues/7/comments?per_page=100&page='[0-9][0-9]) true;; *) false;; esac &&
   [ "$5 $6" = '--method GET' ]; then
	p=${4##*page=}
	eval "e=\${AUDIT_COMMENTS_PAGE$p:-[]}"
	printf '%s' "$e"
	exit 0
fi
if [ "$#" -eq 8 ] && [ "$*" = 'api --hostname github.com user --method GET --jq .login' ]; then
	printf 'daemon-actor\n'
	exit 0
fi
printf 'fake gh: unexpected audit comment lookup arguments\n' >&2
exit 50
`)
	for i, page := range pages {
		t.Setenv(fmt.Sprintf("AUDIT_COMMENTS_PAGE%d", i+1), page)
	}
	return counter
}

// auditCommentPage renders one listing page from rows.
func auditCommentPage(rows ...string) string {
	return "[" + strings.Join(rows, ",") + "]"
}

// auditCommentFixture renders one listing row for the target issue with the
// canonical issue identity.
func auditCommentFixture(id int64, login, body string) string {
	return fmt.Sprintf(`{"id":%d,"user":{"login":%q},"body":%q,"created_at":"2026-12-12T00:00:00Z","issue_url":"https://api.github.com/repos/example/repo/issues/7"}`,
		id, login, body)
}

func auditCommentLookup(t *testing.T, counter string) (AuditCommentLookup, error) {
	t.Helper()
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client.FindAuditCommentForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, 7, auditReviewMarker)
}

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

// assertDefinitiveAuditEvidence pins the classification half of the handoff:
// conflicting or malformed evidence explicitly carries the deterministic
// class, so no replay candidate can hide behind an unclassified error.
func assertDefinitiveAuditEvidence(t *testing.T, err error) {
	t.Helper()
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureDeterministic {
		t.Fatalf("FailureClassOf = %q, %v; want definitive deterministic evidence", class, ok)
	}
}

func TestFindAuditCommentFindsExactOwnedMilestoneComment(t *testing.T) {
	// The publisher's rendering shape: prose, blank line, marker line, and
	// the trailing newline the milestone renderer appends.
	body := "🤖 ClickVibe — merged, awaiting acceptance\n\nPlease verify.\n\n" + auditReviewMarker + "\n"
	counter := auditCommentGH(t, auditCommentPage(auditCommentFixture(91, auditFixtureActor, body)))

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
		name  string
		pages []string
	}{
		{"documented valid empty response", []string{"[]"}},
		{"only unrelated replies", []string{auditCommentPage(
			auditCommentFixture(31, "collaborator", "a plain reply\n"),
			auditCommentFixture(32, auditFixtureActor, "another milestone body without a marker\n"))}},
		{"short page after a full page", []string{
			auditCommentPage(fullAuditCommentRows(auditCommentPageSize, 1)...), "[]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := auditCommentGH(t, tc.pages...)
			got, err := auditCommentLookup(t, counter)
			if err != nil || got.Found || got.Comment.ID != 0 {
				t.Fatalf("got %+v, %v; want proven absence", got, err)
			}
			want := len(tc.pages)
			if calls := callCount(t, counter); calls != want {
				t.Fatalf("gh calls = %d, want %d", calls, want)
			}
		})
	}
}

// fullAuditCommentRows renders count unrelated, identifiable rows whose IDs
// start at base.
func fullAuditCommentRows(count int, base int64) []string {
	rows := make([]string, 0, count)
	for i := int64(0); i < int64(count); i++ {
		rows = append(rows, auditCommentFixture(base+i, "collaborator", "unrelated reply\n"))
	}
	return rows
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
			counter := auditCommentGH(t, auditCommentPage(auditCommentFixture(41, auditFixtureActor, tc.body+"\n")))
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
		name      string
		pages     []string
		wantCalls int
	}{
		{"two comments carry one marker", []string{auditCommentPage(
			auditCommentFixture(51, auditFixtureActor, auditReviewMarker+"\n"),
			auditCommentFixture(52, auditFixtureActor, "intro\n"+auditReviewMarker+"\n"))}, 1},
		{"unidentifiable matched comment", []string{auditCommentPage(
			auditCommentFixture(0, auditFixtureActor, auditReviewMarker+"\n"))}, 1},
		{"identity-less row cannot rule out a marker", []string{auditCommentPage(
			`{"state":"open","body":"a reply without an id"}`)}, 1},
		{"json null row cannot rule out a marker", []string{auditCommentPage(
			auditCommentFixture(56, auditFixtureActor, "real reply\n"), "null")}, 1},
		{"match bound to another issue", []string{auditCommentPage(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"https://api.github.com/repos/example/repo/issues/9"}`)}, 1},
		{"match from another repository", []string{auditCommentPage(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"https://api.github.com/repos/other/repo/issues/7"}`)}, 1},
		{"match without issue identity", []string{auditCommentPage(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `"}`)}, 1},
		{"match over plain http", []string{auditCommentPage(
			`{"id":53,"user":{"login":"daemon-actor"},"body":"` + auditReviewMarker + `","issue_url":"http://api.github.com/repos/example/repo/issues/7"}`)}, 1},
		{"foreign author of a copied marker", []string{auditCommentPage(
			auditCommentFixture(54, "someone-else", auditReviewMarker+"\n"))}, 2},
		{"matched comment without an author", []string{auditCommentPage(
			auditCommentFixture(55, "", auditReviewMarker+"\n"))}, 2},
		{"json null envelope", []string{"null"}, 1},
		{"object instead of array", []string{`{"id":9,"body":"x"}`}, 1},
		{"malformed json", []string{`[{broken`}, 1},
		{"invalid utf-8 in the page", []string{"[" + string([]byte{0xff, 0xfe}) + "]"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := auditCommentGH(t, tc.pages...)
			got, err := auditCommentLookup(t, counter)
			if got.Found || got.Comment.ID != 0 {
				t.Fatalf("got %+v; want a fail-closed lookup", got)
			}
			assertAuditLookupDiagnostic(t, "audit comment lookup", err)
			assertDefinitiveAuditEvidence(t, err)
			if calls := callCount(t, counter); calls != tc.wantCalls {
				t.Fatalf("gh calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestFindAuditCommentPageLimitIsInconclusive(t *testing.T) {
	fullPage := auditCommentPage(fullAuditCommentRows(auditCommentPageSize, 1)...)
	pages := make([]string, 0, auditCommentMaxPages)
	for i := 0; i < auditCommentMaxPages; i++ {
		pages = append(pages, fullPage)
	}
	counter := auditCommentGH(t, pages...)
	got, err := auditCommentLookup(t, counter)
	if got.Found || got.Comment.ID != 0 {
		t.Fatalf("got %+v; want a fail-closed lookup", got)
	}
	assertAuditLookupDiagnostic(t, "audit comment lookup", err)
	assertDefinitiveAuditEvidence(t, err)
	if !strings.Contains(err.Error(), "page limit") {
		t.Fatalf("diagnostic lost the page-limit cause: %q", err.Error())
	}
	if calls := callCount(t, counter); calls != auditCommentMaxPages {
		t.Fatalf("gh calls = %d, want %d", calls, auditCommentMaxPages)
	}
}

func TestFindAuditCommentBoundedReadRetriesThenFailsTyped(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		wantClass    gitexec.FailureClass
	}{
		{"transient listing failure", "gh: HTTP 502\n", gitexec.FailureWaitable},
		{"needs human listing failure", "gh: HTTP 401\n", gitexec.FailureNeedsHuman},
		{"permanent listing failure", "gh: HTTP 404 Not Found\n", gitexec.FailureDeterministic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
				t.Fatal(err)
			}
			countingGH(t, counter, `
[ "$#" -eq 6 ] && case "$4" in 'repos/example/repo/issues/7/comments?per_page=100&page='[0-9]|'repos/example/repo/issues/7/comments?per_page=100&page='[0-9][0-9]) true;; *) false;; esac || exit 60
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
			wantCalls := 3
			if tc.wantClass != gitexec.FailureWaitable {
				wantCalls = 1
			}
			if calls := callCount(t, counter); calls != wantCalls {
				t.Fatalf("gh calls = %d, want %d", calls, wantCalls)
			}
			var cli *commandError
			if !errors.As(err, &cli) {
				t.Fatalf("err lost the typed CLI cause: %v", err)
			}
			class, ok := gitexec.FailureClassOf(err)
			if !ok || class != tc.wantClass {
				t.Fatalf("FailureClassOf = %q, %v; want %q with evidence", class, ok, tc.wantClass)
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

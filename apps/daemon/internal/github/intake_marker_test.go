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

const intakeFixtureMarker = "<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->"

// intakeFixtureStartedAt is the persisted dispatch time every lookup fixture
// uses; the fake asserts the request subtracts exactly the documented skew.
var intakeFixtureStartedAt = time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

func intakeFixtureSince() string {
	return intakeFixtureStartedAt.UTC().Add(-intakeMarkerWindowSkew).Format(time.RFC3339)
}

// intakeMarkerGH installs a fake gh serving one authoritative single-page
// issues listing from the INTAKE_ISSUES_EVIDENCE fixture. The script rejects
// any invocation that is not exactly the bounded state=all listing read, so
// the lookup can never smuggle in a write or an unbounded pagination run.
func intakeMarkerGH(t *testing.T, counter, evidence string) {
	t.Helper()
	countingGH(t, counter, `
[ "$#" -eq 16 ] || exit 50
[ "$1" = 'api' ] && [ "$2" = '--hostname' ] && [ "$3" = 'github.com' ] || exit 51
[ "$4" = 'repos/example/repo/issues' ] || exit 52
[ "$5 $6" = '--method GET' ] || exit 53
[ "$7 $8" = '-f state=all' ] || exit 54
[ "$9 ${10}" = '-f sort=updated' ] || exit 55
[ "${11} ${12}" = '-f direction=desc' ] || exit 56
[ "${13} ${14}" = "-f since=$INTAKE_EXPECTED_SINCE" ] || exit 57
[ "${15} ${16}" = '-f per_page=100' ] || exit 58
printf '%s' "$INTAKE_ISSUES_EVIDENCE"
`)
	t.Setenv("INTAKE_EXPECTED_SINCE", intakeFixtureSince())
	t.Setenv("INTAKE_ISSUES_EVIDENCE", evidence)
}

func intakeIssueFixture(number int, state, body string) string {
	return intakeIssueFixtureFromRepo(number, state, body, "example/repo")
}

func intakeIssueFixtureFromRepo(number int, state, body, repoSlug string) string {
	return fmt.Sprintf(`{"number":%d,"state":%q,"title":"Issue %d","body":%q,"repository_url":"https://api.github.com/repos/%s"}`,
		number, state, number, body, repoSlug)
}

func intakePRIssueFixture(number int, state, body string) string {
	return fmt.Sprintf(`{"number":%d,"state":%q,"title":"Issue %d","body":%q,"repository_url":"https://api.github.com/repos/example/repo","pull_request":{"url":"https://api.github.com/repos/example/repo/pulls/%d"}}`,
		number, state, number, body, number)
}

func intakeMarkerLookup(t *testing.T, counter string) ([]IntakeIssue, error) {
	t.Helper()
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client.FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, intakeFixtureMarker, intakeFixtureStartedAt)
}

func assertMarkerNeverLeaked(t *testing.T, message string) {
	t.Helper()
	if strings.Contains(message, intakeFixtureMarker) || strings.Contains(message, "0123456789abcdef") ||
		strings.Contains(message, "clickvibe-intake-create") {
		t.Fatalf("failure diagnostic exposed the private marker: %q", message)
	}
}

func TestFindIntakeIssuesMatchesExactStandaloneLines(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	longBody := strings.Repeat("filler ", 120) + "\n" + intakeFixtureMarker
	evidence := "[" +
		intakeIssueFixture(9, "closed", longBody) + "," +
		strings.TrimSuffix(intakeIssueFixture(7, "open", "intro\n\n"+intakeFixtureMarker+"\n\noutro"), "}") + `,"labels":[{"name":"clickvibe:ignore"}]},` +
		`{"number":5,"state":"open","title":"inline only","body":"prefix ` + intakeFixtureMarker + ` suffix"}` + "," +
		intakePRIssueFixture(4, "open", intakeFixtureMarker) + "]"
	intakeMarkerGH(t, counter, evidence)

	got, err := intakeMarkerLookup(t, counter)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Number != 9 || got[1].Number != 7 {
		t.Fatalf("unexpected matches: %+v", got)
	}
	if len(got[1].Labels) != 1 || got[1].Labels[0] != "clickvibe:ignore" {
		t.Fatalf("reconciliation lost confirmed labels: %v", got[1].Labels)
	}
	if got[0].State != "closed" || got[1].State != "open" {
		t.Fatalf("lookup must cover open and closed: %+v", got)
	}
	if !strings.Contains(got[0].Body, intakeFixtureMarker) || len([]rune(got[0].Body)) < 700 {
		t.Fatalf("match body was truncated: %d runes", len([]rune(got[0].Body)))
	}
	if got[0].URL != "https://github.com/example/repo/issues/9" || got[1].URL != "https://github.com/example/repo/issues/7" {
		t.Fatalf("unexpected URLs: %+v", got)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want exactly the single authoritative listing", calls)
	}
}

func TestFindIntakeIssuesRejectsNearMissBodies(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"different hex", "<!-- clickvibe-intake-create:ffffffffffffffffffffffffffffffff -->"},
		{"uppercase hex", "<!-- clickvibe-intake-create:0123456789ABCDEF0123456789ABCDEF -->"},
		{"marker embedded in a longer line", "text " + intakeFixtureMarker + " more"},
		{"prefix glued", "text" + intakeFixtureMarker},
		{"suffix glued", intakeFixtureMarker + "text"},
		{"missing space before arrow", "<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef-->"},
		{"marker only in title", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			evidence := "[" + intakeIssueFixture(9, "open", tc.body) + "]"
			intakeMarkerGH(t, counter, evidence)
			got, err := intakeMarkerLookup(t, counter)
			if err != nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v; want no match for %q", len(got), err, tc.body)
			}
		})
	}
}

func TestFindIntakeIssuesReturnsWindowInEvidenceOrder(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	evidence := "[" + intakeIssueFixture(7, "open", intakeFixtureMarker) + "," +
		intakeIssueFixture(12, "closed", intakeFixtureMarker) + "]"
	intakeMarkerGH(t, counter, evidence)
	got, err := intakeMarkerLookup(t, counter)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d matches, %v; want every exact match, not just one", len(got), err)
	}
	if got[0].Number != 7 || got[1].Number != 12 {
		t.Fatalf("matches lost the authoritative listing order: %+v", got)
	}
}

func TestFindIntakeIssuesFailsClosedOnPartialOrMalformedEvidence(t *testing.T) {
	capEvidence := make([]string, 0, intakeMarkerPageCap)
	for i := 0; i < intakeMarkerPageCap; i++ {
		capEvidence = append(capEvidence, intakeIssueFixture(i+1, "open", "noise"))
	}
	for _, tc := range []struct {
		name, evidence string
	}{
		{"at the page cap", "[" + strings.Join(capEvidence, ",") + "]"},
		{"object instead of array", `{"number":9,"body":"x"}`},
		{"malformed json", `[{broken`},
		{"unidentifiable issue", "[" + intakeIssueFixture(0, "open", "x") + "]"},
		{"match without repository identity", `[{"number":9,"state":"open","body":"` + intakeFixtureMarker + `"}]`},
		{"match from another repository", "[" + intakeIssueFixtureFromRepo(9, "open", intakeFixtureMarker, "other/repo") + "]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			intakeMarkerGH(t, counter, tc.evidence)
			got, err := intakeMarkerLookup(t, counter)
			if err == nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v; want a fail-closed lookup", len(got), err)
			}
			assertMarkerNeverLeaked(t, err.Error())
			assertBoundedRedactedLine(t, err.Error())
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("gh calls = %d, want only the single listing with no fallbacks", calls)
			}
		})
	}
}

func TestFindIntakeIssuesBoundedReadRetriesThenFailsTyped(t *testing.T) {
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
[ "$1 $2 $3 $4" = 'api --hostname github.com repos/example/repo/issues' ] || exit 61
printf '%s' "$INTAKE_STDERR" >&2
exit 1
`)
			t.Setenv("INTAKE_STDERR", tc.stderr)
			t.Setenv("INTAKE_EXPECTED_SINCE", intakeFixtureSince())
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, intakeFixtureMarker, intakeFixtureStartedAt)
			if err == nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v", len(got), err)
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
			assertBoundedRedactedLine(t, err.Error())
			assertMarkerNeverLeaked(t, err.Error())
		})
	}
}

func TestFindIntakeIssuesValidatesInputsBeforeAnyCall(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	countingGH(t, counter, "exit 0")
	client := New(nil)
	for _, marker := range []string{
		"",
		"0123456789abcdef0123456789abcdef",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcde -->",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef-->",
		"<!--clickvibe-intake-create:0123456789abcdef0123456789abcdef-->",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdeff -->",
		"clickvibe-intake-create:0123456789abcdef0123456789abcdef",
	} {
		got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
			config.Repo{Repo: "example/repo"}, marker, intakeFixtureStartedAt)
		if err == nil || len(got) != 0 {
			t.Fatalf("marker %q: got %d matches, %v; want a rejected marker", marker, len(got), err)
		}
	}
	if _, err := client.FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "invalid"}, intakeFixtureMarker, intakeFixtureStartedAt); err == nil {
		t.Fatal("invalid repository identity must fail")
	}
	got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, intakeFixtureMarker, time.Time{})
	if err == nil || len(got) != 0 {
		t.Fatalf("zero dispatch time: got %d matches, %v; want a rejected window", len(got), err)
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("gh calls = %d, want zero calls for invalid inputs", calls)
	}
}

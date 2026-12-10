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

// intakeMarkerGH installs a fake gh serving a single-page search evidence and
// per-candidate issue bodies from INTAKE_* fixtures. The script rejects any
// non-read invocation shape, so the lookup can never smuggle in a write.
func intakeMarkerGH(t *testing.T, counter, searchEvidence string) {
	t.Helper()
	countingGH(t, counter, `
[ "$1" = 'api' ] && [ "$2" = '--hostname' ] && [ "$3" = 'github.com' ] || exit 51
if [ "$4" = 'search/issues' ]; then
  [ "$5 $6" = '--method GET' ] || exit 52
  [ "$7" = '-f' ] || exit 53
  case "$8" in
    "q=repo:example/repo is:issue in:title,body 0123456789abcdef0123456789abcdef") ;;
    *) exit 54 ;;
  esac
  [ "$9" = '-f' ] && [ "${10}" = 'per_page=100' ] || exit 55
  printf '%s' "$INTAKE_SEARCH_EVIDENCE"
  exit 0
fi
case "$4" in
  repos/example/repo/issues/9) printf '%s' "$INTAKE_ISSUE_9"; exit 0;;
  repos/example/repo/issues/8) printf '%s' "$INTAKE_ISSUE_8"; exit 0;;
  repos/example/repo/issues/7) printf '%s' "$INTAKE_ISSUE_7"; exit 0;;
  repos/example/repo/issues/5) printf '%s' "$INTAKE_ISSUE_5"; exit 0;;
  repos/example/repo/issues/4) printf '%s' "$INTAKE_ISSUE_4"; exit 0;;
  *) printf 'gh: HTTP 502\n' >&2; exit 1;;
esac
`)
	t.Setenv("INTAKE_SEARCH_EVIDENCE", searchEvidence)
}

func intakeIssueFixture(number int, state, body string) string {
	return fmt.Sprintf(`{"number":%d,"state":%q,"title":"Issue %d","body":%q}`, number, state, number, body)
}

func intakePRIssueFixture(number int, state, body string) string {
	return fmt.Sprintf(`{"number":%d,"state":%q,"title":"Issue %d","body":%q,"pull_request":{"url":"https://api.github.com/repos/example/repo/pulls/%d"}}`,
		number, state, number, body, number)
}

func TestFindIntakeIssuesMatchesExactStandaloneLines(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	longBody := strings.Repeat("filler ", 120) + "\n" + intakeFixtureMarker
	intakeMarkerGH(t, counter, `{"total_count":4,"incomplete_results":false,"items":[
		{"number":9,"state":"closed","title":"closed hit","body":"search evidence is not trusted"},
		{"number":7,"state":"open","title":"open hit","body":""},
		{"number":5,"state":"open","title":"inline only","body":"ignored"},
		{"number":4,"state":"open","title":"pull request","body":"ignored"}]}`)
	t.Setenv("INTAKE_ISSUE_9", intakeIssueFixture(9, "closed", longBody))
	t.Setenv("INTAKE_ISSUE_7", intakeIssueFixture(7, "open", "intro\n\n"+intakeFixtureMarker+"\n\noutro"))
	t.Setenv("INTAKE_ISSUE_5", intakeIssueFixture(5, "open", "prefix "+intakeFixtureMarker+" suffix"))
	t.Setenv("INTAKE_ISSUE_4", intakePRIssueFixture(4, "open", intakeFixtureMarker))

	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Number != 9 || got[1].Number != 7 {
		t.Fatalf("unexpected matches: %+v", got)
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
	if calls := callCount(t, counter); calls != 5 { // one search + four candidate fetches
		t.Fatalf("gh calls = %d, want 1 search + 4 candidate fetches", calls)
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
			intakeMarkerGH(t, counter, `{"total_count":1,"incomplete_results":false,"items":[
				{"number":9,"state":"open","title":"`+intakeFixtureMarker+`","body":"ignored"}]}`)
			t.Setenv("INTAKE_ISSUE_9", intakeIssueFixture(9, "open", tc.body))
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
			if err != nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v; want no match for %q", len(got), err, tc.body)
			}
		})
	}
}

func TestFindIntakeIssuesFailsClosedOnIncompleteSearchEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
	}{
		{"incomplete results flag", `{"total_count":1,"incomplete_results":true,"items":[{"number":9,"state":"open","body":"x"}]}`},
		{"matches beyond the page", `{"total_count":2,"incomplete_results":false,"items":[{"number":9,"state":"open","body":"x"}]}`},
		{"zeroed total", `{"total_count":0,"incomplete_results":false,"items":[{"number":9,"state":"open","body":"x"}]}`},
		{"malformed response", `{"total_count":1,"incomplete_results":false}`},
		{"unidentifiable candidate", `{"total_count":1,"incomplete_results":false,"items":[{"number":0,"state":"open","body":"x"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			intakeMarkerGH(t, counter, tc.evidence)
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
			if err == nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v; want a fail-closed lookup", len(got), err)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("gh calls = %d, want only the single search with no candidate fetches", calls)
			}
		})
	}
}

func TestFindIntakeIssuesFailsClosedOnUnverifiableCandidate(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		fetches        int // candidate fetch attempts after the successful search
	}{
		// Issue 7's fetch exits 0 with an empty body: the lookup must fail
		// closed immediately on the unparseable receipt, without retries and
		// without returning the verified match for issue 9.
		{"malformed candidate receipt", `{"total_count":2,"incomplete_results":false,"items":[
			{"number":9,"state":"open","body":"x"},{"number":7,"state":"open","body":"x"}]}`, 1},
		// Issue 3 hits the fake's transient HTTP 502 wildcard: the bounded
		// read retry budget applies, then the lookup fails closed.
		{"transient candidate failure", `{"total_count":2,"incomplete_results":false,"items":[
			{"number":9,"state":"open","body":"x"},{"number":3,"state":"open","body":"x"}]}`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			intakeMarkerGH(t, counter, tc.evidence)
			t.Setenv("INTAKE_ISSUE_9", intakeIssueFixture(9, "open", intakeFixtureMarker))
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
			if err == nil || len(got) != 0 {
				t.Fatalf("got %d matches, %v; want fail-closed when a candidate cannot be verified", len(got), err)
			}
			if calls := callCount(t, counter); calls != 1+1+tc.fetches {
				t.Fatalf("gh calls = %d, want the search plus %d fetch attempts", calls, tc.fetches)
			}
		})
	}
}

func TestFindIntakeIssuesBoundedReadRetriesThenFailsTyped(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		retryable    bool
	}{
		{"transient search failure", "gh: HTTP 502\n", true},
		{"permanent search failure", "gh: HTTP 404 Not Found\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			countingGH(t, counter, `
[ "$1 $2 $3 $4" = 'api --hostname github.com search/issues' ] || exit 61
printf '%s' "$INTAKE_STDERR" >&2
exit 1
`)
			t.Setenv("INTAKE_STDERR", tc.stderr)
			client := New(nil)
			client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
				config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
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
		})
	}
}

func TestFindIntakeIssuesValidatesMarkerBeforeAnyCall(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	countingGH(t, counter, "exit 0")
	for _, marker := range []string{
		"",
		"0123456789abcdef0123456789abcdef",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcde -->",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef-->",
		"<!--clickvibe-intake-create:0123456789abcdef0123456789abcdef-->",
		"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdeff -->",
		"clickvibe-intake-create:0123456789abcdef0123456789abcdef",
	} {
		client := New(nil)
		got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
			config.Repo{Repo: "example/repo"}, marker)
		if err == nil || len(got) != 0 {
			t.Fatalf("marker %q: got %d matches, %v; want a rejected marker", marker, len(got), err)
		}
	}
	if _, err := New(nil).FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "invalid"}, intakeFixtureMarker); err == nil {
		t.Fatal("invalid repository identity must fail")
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("gh calls = %d, want zero calls for invalid markers", calls)
	}
}

func TestFindIntakeIssuesReturnsAllExactMatches(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	intakeMarkerGH(t, counter, `{"total_count":2,"incomplete_results":false,"items":[
		{"number":7,"state":"open","body":"x"},{"number":9,"state":"open","body":"x"}]}`)
	t.Setenv("INTAKE_ISSUE_9", intakeIssueFixture(9, "open", intakeFixtureMarker))
	t.Setenv("INTAKE_ISSUE_7", intakeIssueFixture(7, "open", intakeFixtureMarker))
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	got, err := client.FindIntakeIssuesForReconciliation(t.Context(),
		config.Repo{Repo: "example/repo"}, intakeFixtureMarker)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d matches, %v; want every exact match, not just one", len(got), err)
	}
	if got[0].Number != 9 || got[1].Number != 7 {
		t.Fatalf("matches lost their deterministic order: %+v", got)
	}
}

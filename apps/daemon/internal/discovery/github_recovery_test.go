package discovery_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// installGHShim places one compact fake gh on an isolated PATH. Scripts read
// only the endpoints they intend to serve and exit 81 for any other call, so
// unexpected writes or out-of-scope reads fail the scan.
func installGHShim(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return dir
}

func scanCalls(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

func assertDiscoveryReadScope(t *testing.T, calls []string, wantList int, dependencyPath string, wantDependencies int) {
	t.Helper()
	var list, dependencies int
	for _, call := range calls {
		switch call {
		case "repos/Acme/Project/issues:GET":
			list++
		case dependencyPath:
			dependencies++
		default:
			t.Fatalf("unexpected GitHub CLI invocation %q", call)
		}
	}
	if list != wantList || dependencies != wantDependencies {
		t.Fatalf("GitHub reads = %d lists, %d blocked_by; want %d and %d (calls=%v)",
			list, dependencies, wantList, wantDependencies, calls)
	}
}

// The historical two-line gh connect failure is bounded waitable evidence: the
// first issue list retries within the same scan, admits the issue exactly once,
// and the overlap-window re-list on the next scan keeps one row while advancing
// the cursor. Only issue-list and blocked_by reads run, each as a GET.
func TestDiscoveryRecoversFromTwoLineConnectFailureWithoutDuplicate(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	next := started.Add(time.Minute)
	repo := config.Repo{Repo: "Acme/Project"}

	dir := installGHShim(t, `printf '%s:%s\n' "$4" "$6" >> "$FIXTURE_CALLS"
case "$4:$6" in
  'repos/Acme/Project/issues:GET')
    n=0
    if [ -f "$FIXTURE_STATE" ]; then read n < "$FIXTURE_STATE"; fi
    n=$((n+1))
    printf '%s\n' "$n" > "$FIXTURE_STATE"
    if [ "$n" -eq 1 ]; then
      printf 'error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com\n' >&2
      exit 1
    fi
    printf '%s\n' '[[{"number":7,"title":"Recovered issue","body":"## Dependencies\n- None","labels":[],"state":"open","created_at":"2026-12-01T10:00:01Z"}]]' ;;
  'repos/Acme/Project/issues/7/dependencies/blocked_by:GET')
    printf '%s\n' '[[]]' ;;
  *) exit 81 ;;
esac
`)
	calls := filepath.Join(dir, "calls")
	state := filepath.Join(dir, "state")
	t.Setenv("FIXTURE_CALLS", calls)
	t.Setenv("FIXTURE_STATE", state)

	db, err := store.Open(filepath.Join(dir, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := started
	client := github.New(func(context.Context, string) (config.Repo, error) { return repo, nil })
	scanner := discovery.Scanner{Source: client, Store: db, Now: func() time.Time { return now }}

	if err := scanner.Scan(t.Context(), repo); err != nil {
		t.Fatalf("first scan after retry recovery: %v", err)
	}
	tasks, _, err := db.Tasks(t.Context(), store.Filter{Repo: repo.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].IssueKey != "acme/project#7" || tasks[0].IssueNumber != 7 || tasks[0].State != store.Queued {
		t.Fatalf("first scan admitted rows = %+v, want one queued issue #7", tasks)
	}
	firstID := tasks[0].ID
	cursor, err := db.GetOrStartCursor(t.Context(), repo.Repo, started)
	if err != nil {
		t.Fatal(err)
	}
	if !cursor.StartedAt.Equal(started) || !cursor.Cursor.Equal(started) {
		t.Fatalf("cursor after first scan = %+v, want started/cursor at %v", cursor, started)
	}

	// The overlap window lists issue #7 again; the cursor advances but the
	// already admitted task must not be duplicated.
	now = next
	if err := scanner.Scan(t.Context(), repo); err != nil {
		t.Fatalf("second scan over the overlap window: %v", err)
	}
	tasks, _, err = db.Tasks(t.Context(), store.Filter{Repo: repo.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != firstID || tasks[0].IssueKey != "acme/project#7" {
		t.Fatalf("second scan rows = %+v, want the single original task %s", tasks, firstID)
	}
	cursor, err = db.GetOrStartCursor(t.Context(), repo.Repo, next)
	if err != nil {
		t.Fatal(err)
	}
	if !cursor.StartedAt.Equal(started) || !cursor.Cursor.Equal(next) {
		t.Fatalf("cursor after second scan = %+v, want started %v and cursor %v", cursor, started, next)
	}
	assertDiscoveryReadScope(t, scanCalls(t, calls), 3, "repos/Acme/Project/issues/7/dependencies/blocked_by:GET", 2)
}

// A sustained list failure (bounded to the three-attempt read budget) with a
// misleading JSON issue on stdout must commit neither the rows nor the cursor.
// The surfaced discovery phase cause stays single-line, redacted and bounded
// while keeping its waitable evidence; the next scan then recovers cleanly.
func TestDiscoverySustainedListFailureCommitsNothingUntilRecovery(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	failedAt := started.Add(time.Minute)
	recoveredAt := started.Add(2 * time.Minute)
	repo := config.Repo{Repo: "Acme/Project"}

	dir := installGHShim(t, `printf '%s:%s\n' "$4" "$6" >> "$FIXTURE_CALLS"
case "$4:$6" in
  'repos/Acme/Project/issues:GET')
    if [ -e "$FIXTURE_RECOVER" ]; then
      printf '%s\n' '[[{"number":8,"title":"Recovered issue","body":"## Dependencies\n- None","labels":[],"state":"open","created_at":"2026-12-01T10:01:00Z"}]]'
      exit 0
    fi
    printf '%s\n' '[[{"number":99,"title":"Misleading stdout issue","body":"","labels":[],"state":"open","created_at":"2026-12-01T10:01:00Z"}]]'
    {
      printf '%s\n' 'error connecting to api.github.com'
      printf '%s\n' 'check your internet connection or https://githubstatus.com'
      printf 'connection trace ghp_SUSTAINEDSECRET '
      printf '%0400d\n' 0
    } >&2
    exit 1 ;;
  'repos/Acme/Project/issues/8/dependencies/blocked_by:GET')
    printf '%s\n' '[[]]' ;;
  *) exit 81 ;;
esac
`)
	calls := filepath.Join(dir, "calls")
	recoverMarker := filepath.Join(dir, "recover")
	t.Setenv("FIXTURE_CALLS", calls)
	t.Setenv("FIXTURE_RECOVER", recoverMarker)

	db, err := store.Open(filepath.Join(dir, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.GetOrStartCursor(t.Context(), repo.Repo, started); err != nil {
		t.Fatal(err)
	}
	now := failedAt
	client := github.New(func(context.Context, string) (config.Repo, error) { return repo, nil })
	scanner := discovery.Scanner{Source: client, Store: db, Now: func() time.Time { return now }}

	err = scanner.Scan(t.Context(), repo)
	if err == nil {
		t.Fatal("sustained list failure must surface an error")
	}
	cause := err.Error()
	if !strings.Contains(cause, "discovery: list issues for Acme/Project:") ||
		!strings.Contains(cause, "error connecting to api.github.com") ||
		!strings.Contains(cause, "check your internet connection") {
		t.Fatalf("discovery phase cause lost the list context or transport evidence: %q", cause)
	}
	if !strings.Contains(cause, "[REDACTED]") || strings.Contains(cause, "SUSTAINEDSECRET") {
		t.Fatalf("discovery phase cause did not redact the fixture credential: %q", cause)
	}
	if strings.ContainsAny(cause, "\r\n\t") || len([]rune(cause)) > 360 || !strings.HasSuffix(cause, "...") {
		t.Fatalf("discovery phase cause was not bounded to one line: %q", cause)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("FailureClassOf(%v) = %q, %t; want waitable", err, class, ok)
	}
	if callsAfterFailure := scanCalls(t, calls); len(callsAfterFailure) != 3 {
		t.Fatalf("sustained read failure took %d calls, want the bounded 3-attempt budget: %v", len(callsAfterFailure), callsAfterFailure)
	}
	tasks, _, err := db.Tasks(t.Context(), store.Filter{Repo: repo.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("failed scan committed misleading rows: %+v", tasks)
	}
	cursor, err := db.GetOrStartCursor(t.Context(), repo.Repo, recoveredAt)
	if err != nil {
		t.Fatal(err)
	}
	if !cursor.StartedAt.Equal(started) || !cursor.Cursor.Equal(started) {
		t.Fatalf("failed scan advanced cursor to %+v, want started/cursor at %v", cursor, started)
	}

	if err := os.WriteFile(recoverMarker, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = recoveredAt
	if err := scanner.Scan(t.Context(), repo); err != nil {
		t.Fatalf("recovery scan: %v", err)
	}
	tasks, _, err = db.Tasks(t.Context(), store.Filter{Repo: repo.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].IssueKey != "acme/project#8" || tasks[0].IssueNumber != 8 || tasks[0].State != store.Queued {
		t.Fatalf("recovery scan admitted rows = %+v, want only issue #8 queued", tasks)
	}
	cursor, err = db.GetOrStartCursor(t.Context(), repo.Repo, recoveredAt)
	if err != nil {
		t.Fatal(err)
	}
	if !cursor.StartedAt.Equal(started) || !cursor.Cursor.Equal(recoveredAt) {
		t.Fatalf("recovery cursor = %+v, want started %v and cursor %v", cursor, started, recoveredAt)
	}
	assertDiscoveryReadScope(t, scanCalls(t, calls), 4, "repos/Acme/Project/issues/8/dependencies/blocked_by:GET", 1)
}

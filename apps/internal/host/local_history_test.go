package host

import (
	"context"
	"fmt"
	"testing"

	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// setExternalIssueState writes a pm state change into the project
// repository the way an outside tool would; the caller has just created
// the issue through the same external cache.
func setExternalIssueState(t *testing.T, p protocol.Project, issue gspm.Issue, state gspm.State) {
	t.Helper()
	res := gspm.UpdateIssue(gsgitmsg.ReadWorkspace(p.Path), issue.ID, gspm.UpdateIssueOptions{State: &state})
	if !res.Success {
		t.Fatalf("update issue state: %s: %s", res.Error.Code, res.Error.Message)
	}
}

// The local GitSocial source pages every host state through the pm store
// with an opaque cursor, so history covers old issues without a local
// session, distinguishes the native canceled state from a plain closure,
// and rejects a broken cursor instead of reading from the start.
func TestLocalHistoryIssuesPagesAllStates(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir).(*localHost)
	ctx := context.Background()

	// One issue per host state plus enough bulk issues to span two pages
	// of 50: closed through the host, natively canceled by an outside
	// write, and open work that never reads as historical.
	closed, err := h.Create(ctx, "closed issue", "body", "req-closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(ctx, closed.ID); err != nil {
		t.Fatal(err)
	}
	ext, err := createExternalIssue(t, p, "natively canceled", nil)
	if err != nil {
		t.Fatal(err)
	}
	setExternalIssueState(t, p, ext, gspm.StateCancelled)
	if _, err := h.Create(ctx, "open issue", "body", "req-open"); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 52; n++ {
		if _, err := createExternalIssue(t, p, fmt.Sprintf("bulk %02d", n), nil); err != nil {
			t.Fatal(err)
		}
	}

	page1, next, err := h.HistoryIssues(ctx, "")
	if err != nil || len(page1) != 50 || next == "" {
		t.Fatalf("page1: %d items next=%q err=%v", len(page1), next, err)
	}
	page2, next2, err := h.HistoryIssues(ctx, next)
	if err != nil || next2 != "" {
		for _, i := range page2 {
			t.Logf("p2 %q closed=%v cancelled=%v", i.Title, i.Closed, i.Cancelled)
		}
		t.Fatalf("page2: %d items next=%q err=%v", len(page2), next2, err)
	}
	// Pages do not overlap and together cover every non-open issue.
	seen := map[string]bool{}
	for _, i := range append(append([]protocol.Issue{}, page1...), page2...) {
		if seen[i.ID] {
			t.Fatalf("issue %s appears on both pages", i.ID)
		}
		seen[i.ID] = true
	}
	states := map[string]protocol.Issue{}
	for _, i := range append(append([]protocol.Issue{}, page1...), page2...) {
		states[i.Title] = i
	}
	if got := states["closed issue"]; !got.Closed || got.Cancelled {
		t.Fatalf("closed issue: %+v", got)
	}
	got := states["natively canceled"]
	if !got.Closed || !got.Cancelled {
		t.Fatalf("native cancel lost: %+v", got)
	}
	// The raw source includes still-open work; the Server keeps only
	// issues with a verified terminal outcome out of these pages.
	if got := states["open issue"]; got.Closed || got.Cancelled {
		t.Fatalf("open issue state: %+v", got)
	}
	if len(seen) != 55 {
		for _, i := range append(append([]protocol.Issue{}, page1...), page2...) {
			t.Logf("item %q closed=%v cancelled=%v", i.Title, i.Closed, i.Cancelled)
		}
		t.Fatalf("covered %d issues, want 55", len(seen))
	}
	if _, _, err := h.HistoryIssues(ctx, "!!!not-base64"); err == nil {
		t.Fatal("invalid cursor accepted")
	}
}

// The project's required-label filter applies to the history pages too, so
// a history view stays scoped to the project's own issues.
func TestLocalHistoryIssuesRequiredLabel(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	p.RequiredLabel = "clickvibe"
	h := openHost(t, p, dataDir).(*localHost)
	ctx := context.Background()

	mine, err := createExternalIssue(t, p, "labeled closed", []string{"clickvibe"})
	if err != nil {
		t.Fatal(err)
	}
	setExternalIssueState(t, p, mine, gspm.StateClosed)
	if _, err := createExternalIssue(t, p, "stray closed", nil); err != nil {
		t.Fatal(err)
	}

	issues, next, err := h.HistoryIssues(ctx, "")
	if err != nil || len(issues) != 1 || next != "" {
		t.Fatalf("history: %d items next=%q err=%v", len(issues), next, err)
	}
	if issues[0].Title != "labeled closed" || !issues[0].Closed {
		t.Fatalf("label filter: %+v", issues[0])
	}
}

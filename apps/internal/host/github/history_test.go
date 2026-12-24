package github

import (
	"strings"
	"testing"
)

func closedIssue(number int) string {
	return strings.Replace(strings.Replace(graphIssue, `"number":7`, `"number":`+string(rune('0'+number)), 1), `"state":"OPEN","url"`, `"state":"CLOSED","url"`, 1)
}

func TestHistoryIssuesPages(t *testing.T) {
	second := strings.Replace(graphIssue, `"number":7`, `"number":9`, 1)
	fakeBin(t,
		fakeRule{"api graphql *after=c2*", "0", graphPage(second, ""), ""},
		fakeRule{"api graphql *", "0", graphPage(graphIssue+","+closedIssue(8), "c2"), ""},
	)
	h := testHost(t)
	page, next, err := h.HistoryIssues(t.Context(), "")
	if err != nil || len(page) != 2 || page[0].ID != "7" || !page[1].Closed || page[1].ID != "8" || next == "" {
		t.Fatalf("page1: %+v next=%q %v", page, next, err)
	}
	page2, next2, err := h.HistoryIssues(t.Context(), next)
	if err != nil || len(page2) != 1 || page2[0].ID != "9" || next2 != "" {
		t.Fatalf("page2: %+v next=%q %v", page2, next2, err)
	}
	// The cursor round-trips opaquely; the host query covers both states
	// and stays scoped to this project's repository.
	if !graphCall(t, "states: [OPEN, CLOSED]") || !graphCall(t, "after=c2") || !graphCall(t, "name=demo") {
		t.Fatalf("missing query fragments in %v", logLines(t))
	}
}

func TestHistoryIssuesFailures(t *testing.T) {
	const secret = "ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP"
	fakeBin(t,
		fakeRule{"api graphql *after=good*", "1", "", "HTTP 503: unavailable " + secret},
		fakeRule{"api graphql *", "0", graphPage(graphIssue, "good"), ""},
	)
	h := testHost(t)
	if _, _, err := h.HistoryIssues(t.Context(), "!!!not-cursor!!!"); err == nil || !strings.Contains(err.Error(), "history cursor") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("invalid cursor: %v", err)
	}
	_, next, err := h.HistoryIssues(t.Context(), "")
	if err != nil || next == "" {
		t.Fatalf("first page: %q %v", next, err)
	}
	issues, _, err := h.HistoryIssues(t.Context(), next)
	if len(issues) != 0 || err == nil || !strings.Contains(err.Error(), "list issues") || strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), secret) {
		t.Fatalf("failed continuation: %+v %v", issues, err)
	}
}

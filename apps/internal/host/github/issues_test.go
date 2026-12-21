package github

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const graphIssue = `{"number":7,"title":"Add fizz","createdAt":"2026-01-02T00:00:00Z","body":"do it","state":"OPEN","url":"https://github.com/acme/demo/issues/7","labels":{"nodes":[{"name":"clickvibe"}]},"blockedBy":{"nodes":[{"state":"OPEN","number":4,"repository":{"nameWithOwner":"other/repo"}},{"state":"CLOSED","number":5}],"pageInfo":{"hasNextPage":false}}}`

func graphPage(nodes, next string) string {
	return fmt.Sprintf(`{"data":{"repository":{"issues":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":%q}}}}}`, nodes, next != "", next)
}

func TestGraphOpenPages(t *testing.T) {
	second := strings.Replace(strings.Replace(graphIssue, `"number":7`, `"number":8`, 1), `"state":"OPEN","number":4`, `"state":"CLOSED","number":4`, 1)
	fakeBin(t, fakeRule{"api graphql *after=page2*", "0", graphPage(second, ""), ""}, fakeRule{"api graphql *", "0", graphPage(graphIssue, "page2"), ""})
	h := testHost(t)
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var got []protocol.Issue
	for page, err := range h.OpenIssues(t.Context(), since, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 && graphCall(t, "after=page2") {
			t.Fatal("prefetched next page")
		}
		got = append(got, page...)
	}
	if len(got) != 2 || got[0].ID != "7" || got[1].ID != "8" || !got[0].CreatedAt.Equal(since.Add(24*time.Hour)) || strings.Join(got[0].Labels, ",") != "clickvibe" || strings.Join(got[0].OpenBlockers, ",") != "other/repo#4" || got[1].OpenBlockers == nil || len(got[1].OpenBlockers) != 0 {
		t.Fatalf("issues %+v", got)
	}
	for _, want := range []string{"owner=acme", "name=demo", "field: CREATED_AT, direction: ASC", "since: $since", "since=2026-01-01T00:00:00Z", "blockedBy(", "after=page2"} {
		if !graphCall(t, want) {
			t.Errorf("missing %q in %v", want, logLines(t))
		}
	}
}

func TestGraphListFailures(t *testing.T) {
	const secret = "ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP"
	for _, tc := range []struct {
		name, out, stderr string
		transient         bool
	}{
		{"partial", `{"errors":[{"type":"RATE_LIMITED","message":"slow down ` + secret + `"}],"data":{"repository":null}}`, "", true},
		{"cli", "", "HTTP 429: rate limit exceeded " + secret, true},
		{"auth", "", "HTTP 401: bad credentials " + secret, false},
		{"authorization", "", "HTTP 401: Authorization: Bearer sensitive-value", false},
		{"missing", `{"data":{"repository":null}}`, "", false},
		{"cursor", strings.Replace(graphPage("", ""), "false", "true", 1), "", false},
		{"invalid blocker", graphPage(strings.Replace(graphIssue, `"OPEN","number":4`, `"UNKNOWN","number":4`, 1), ""), "", false},
		{"invalid json", secret, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := "0"
			if tc.stderr != "" {
				exit = "1"
			}
			fakeBin(t, fakeRule{"api graphql *", exit, tc.out, tc.stderr})
			got, err := testHost(t).List(t.Context())
			if err == nil || len(got) != 0 || !strings.Contains(err.Error(), "list issues") || strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "sensitive-value") || protocol.IsTransient(err) != tc.transient {
				t.Fatalf("list: %+v %v", got, err)
			}
		})
	}
}

func graphCall(t *testing.T, fragment string) bool {
	return strings.Contains(strings.Join(logLines(t), "\n"), fragment)
}

func TestGraphEnrollmentAndPrior(t *testing.T) {
	fakeBin(t, fakeRule{"api graphql *direction: DESC*", "0", graphPage(graphIssue, ""), ""}, fakeRule{"api graphql *i7: issue(number: 7)*", "0", `{"data":{"repository":{"i7":` + graphIssue + `}}}`, ""})
	h := testHost(t)
	at, err := h.LatestOpen(t.Context())
	if err != nil || at.Format(time.RFC3339) != "2026-01-02T00:00:00Z" || !graphCall(t, "first: 1, states: [OPEN]") {
		t.Fatal(at, err, logLines(t))
	}
	seen := false
	for page, err := range h.OpenIssues(t.Context(), at, []string{"7"}) {
		seen = true
		if err != nil || len(page) != 1 || page[0].ID != "7" {
			t.Fatal(page, err)
		}
		break
	}
	if !seen || graphCall(t, "direction: ASC") {
		t.Fatal("fetched beyond resumed issue")
	}
}

func TestGraphPartialBlockersAndLaterPageError(t *testing.T) {
	closed := strings.Replace(graphIssue, `"state":"OPEN","number":4`, `"state":"CLOSED","number":4`, 1)
	truncated := strings.Replace(closed, `"hasNextPage":false`, `"hasNextPage":true`, 1)
	fakeBin(t, fakeRule{"api graphql *after=next*", "1", "", "HTTP 503: unavailable"}, fakeRule{"api graphql *", "0", graphPage(truncated, "next"), ""})
	h := testHost(t)
	page, next, err := h.openPage(t.Context(), time.Time{}, "")
	if err != nil || len(page) != 1 || next != "next" || page[0].OpenBlockers != nil {
		t.Fatalf("truncated data incorrectly proved eligibility: %+v %v", page, err)
	}
	if list, err := h.List(t.Context()); len(list) != 0 || !protocol.IsTransient(err) {
		t.Fatal(list, err)
	}
}

func TestGraphLatestOpenMissingAndEmpty(t *testing.T) {
	fakeBin(t, fakeRule{"@1:api graphql *", "0", graphPage("", ""), ""}, fakeRule{"api graphql *", "0", graphPage("{}", ""), ""})
	h := testHost(t)
	if latest, err := h.LatestOpen(t.Context()); err != nil || !latest.IsZero() {
		t.Fatal(latest, err)
	}
	if _, err := h.LatestOpen(t.Context()); err == nil {
		t.Fatal("missing creation time accepted")
	}
}

package runner

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
)

func TestSafeAttentionReportPreservesFullContentAndStripsControlChars(t *testing.T) {
	tail := "FINAL_ACTIONABLE_REASON"
	long := "  " + strings.Repeat("证据", 1500) + "\x00\x07\n\t" + tail + "  " // > 3000 runes

	got := safeAttentionReport(long)
	if strings.ContainsAny(got, "\x00\x07") {
		t.Fatalf("control chars were not stripped: %q", got)
	}
	if !strings.HasSuffix(got, "\n\t"+tail) {
		t.Fatalf("long attention report was truncated or malformed; tail=%q", got[len(got)-40:])
	}
}

func TestLeadPromptDocumentsNoChangesClosure(t *testing.T) {
	repo := config.Repo{Repo: "test/prompts", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 7, Title: "Fixture", Body: "Fix it.", State: "open"}
	// The prompt is hard-wrapped; match guidance on normalized whitespace.
	prompt := strings.Join(strings.Fields(leadPrompt(repo, issue, "base-sha", nil, "", "")), " ")
	for _, want := range []string{
		`{"status":"no_changes","summary":`,
		"explicitly states that no further code changes are wanted",
		"authorized human answer to a previous needs_input",
		"no new commits",
		"staged, unstaged or untracked edits",
		"no worker is running",
		"A worker result, a review finding or your own judgement is never that authorization",
		"Keep private human replies and steering out of the summary",
		"Only done enters daemon delivery and review",
		"recorded as merged",
		"otherwise cancelled",
		// The established verdicts stay documented.
		`{"status":"done","summary":`,
		`{"status":"needs_input","question":`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("lead prompt is missing no_changes guidance %q", want)
		}
	}
}

package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// TestCardSummaryLeadsWithWaitSummary keeps the parked external-wait line of
// issue #455 at the top of the card body: it precedes any worker summary,
// is sanitized like every execution surface, and a card without one renders
// exactly as before.
func TestCardSummaryLeadsWithWaitSummary(t *testing.T) {
	card := &store.IntakeCard{
		Anchor: execCardAnchor, Phase: "queued",
		WaitSummary: "自动等待中：push to remote timed out after 90s · 第 2 次 · 下次 16:05（北京时间）",
		Workers: []store.ExecutionWorker{
			{RunID: 7, Title: "Worker #7", Status: "done"},
		},
	}
	lines := cardSummaryLines(card)
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "自动等待中：") ||
		!strings.Contains(lines[1], "本轮已派发 1 个 Worker") {
		t.Fatalf("summary lines = %q", lines)
	}

	// The rendered wait line is execution-safe: private-looking payloads
	// keep the same filtering as worker rows.
	card.WaitSummary = "自动等待中：ghp_SECRETVALUE123456789 · 第 1 次"
	lines = cardSummaryLines(card)
	if strings.Contains(lines[0], "ghp_SECRETVALUE123456789") {
		t.Fatalf("wait summary leaked a credential-shaped token: %q", lines[0])
	}

	// Legacy cards without the overlay keep their exact lines.
	legacy := &store.IntakeCard{Anchor: execCardAnchor, Phase: "running"}
	if got := cardSummaryLines(legacy); got != nil {
		t.Fatalf("legacy summary = %q, want nil", got)
	}
	if slices.Contains(cardSummaryLines(card), "") {
		t.Fatal("empty wait summary rendered a blank line")
	}
}

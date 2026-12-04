package bridge

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionSearchShowsTheCommandArguments(t *testing.T) {
	for _, tc := range []struct{ action, want string }{
		{`bash cd web && rg -n 'onOpenAutoFocus|Drawer' src/ -A 3 | head -30`, `查找项目文件 · rg -n 'onOpenAutoFocus|Drawer' src/ -A 3`},
		{`bash ls -la "src/components/ui" 2>/dev/null; echo private; grep -in "A  B" src/theme.ts`, `查找项目文件 · ls -la "src/components/ui"；grep -in "A  B" src/theme.ts`},
		{`bash find src -name '*.tsx' -exec echo private '{}' \;`, `查找项目文件 · find src -name '*.tsx' …`},
		{`bash rg "$(echo private)" src`, `查找项目文件 · rg … src`},
		{`bash /bin/bash -lc 'rg -n "AppShell" src'`, `查找项目文件 · rg -n "AppShell" src`},
		{`bash echo 'rg -n fake src'`, ""},
	} {
		if got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action}); got != tc.want {
			t.Errorf("activity for %q = %q, want %q", tc.action, got, tc.want)
		}
	}
}

func TestExecutionCardResumesFromLegacyWaitingSnapshot(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	previous, err := json.Marshal(store.OutboundPayload{Text: executionWaitingText, IntakeCard: &store.IntakeCard{
		Anchor: anchor, Finished: true, Timeline: []string{"Lead 已开始"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor + "/update/state/needs_input/44", Payload: previous}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	for _, event := range []string{"state/running/46", "state/running/46"} {
		if err := svc.recordExecutionLine(ctx, ref, event, "", "", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	card := decodePayload(t, item).IntakeCard
	if card.Anchor != item.Key || card.Finished || countKeys(t, st, anchor+"/resume/") != 1 ||
		len(card.ExecutionSteps) != 1 || card.ExecutionSteps[0].Text != executionResumedText {
		t.Fatalf("legacy waiting snapshot produced unexpected cards: %+v, %v", card, pendingKeys(t, st))
	}
}

// TestExecutionCardPhasePersistsFinalStates: the open running card carries
// the running phase; a cancelled final snapshot persists the cancelled phase
// and stays idempotent on replay.
func TestExecutionCardPhasePersistsFinalStates(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	if err := svc.recordExecutionLine(ctx, ref, "7", "Lead 已开始", "", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	anchor := executionCardKey(testIssue)
	open, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	if card := decodePayload(t, open).IntakeCard; card == nil || card.Finished || card.Phase != stateRunning {
		t.Fatalf("open running card = %+v", card)
	}
	cancelled := ref
	cancelled.state = stateCancelled
	event := "state/cancelled/3"
	for i := range 2 {
		if err := svc.recordExecutionLine(ctx, cancelled, event, "", "任务已取消", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
		final, err := st.LatestExecutionCardProgress(ctx, anchor)
		if err != nil {
			t.Fatal(err)
		}
		card := decodePayload(t, final).IntakeCard
		if !card.Finished || card.Phase != stateCancelled || final.Key != anchor+"/update/"+event {
			t.Fatalf("cancelled card (round %d) = %+v, key = %s", i, card, final.Key)
		}
		if n := countKeys(t, st, anchor+"/update/"); n != 1 {
			t.Fatalf("cancelled replay must stay idempotent, update items = %d (%v)", n, pendingKeys(t, st))
		}
	}
}

func TestExecutionTimelineRetainsMoreStepsAndGroupsRepeats(t *testing.T) {
	var card store.IntakeCard
	at := time.Date(2026, 12, 2, 15, 49, 55, 0, time.UTC)
	for i := range 65 {
		appendExecutionStep(&card, fmt.Sprintf("step %02d", i), at.Add(time.Duration(i)*time.Second))
	}
	lastAt := at.Add(64 * time.Second)
	appendExecutionStep(&card, "step 64", lastAt.Add(time.Second))
	appendExecutionStep(&card, "step 64", lastAt.Add(2*time.Second))
	if card.OmittedSteps != 49 || len(card.ExecutionSteps) != 16 || card.ExecutionSteps[0].Text != "step 49" {
		t.Fatalf("unexpected retained window: %d, %d, %+v", card.OmittedSteps, len(card.ExecutionSteps), card.ExecutionSteps[0])
	}
	last := card.ExecutionSteps[len(card.ExecutionSteps)-1]
	if last.Count != 3 || !last.Since.Equal(lastAt) || !last.At.Equal(lastAt.Add(2*time.Second)) {
		t.Fatalf("repeat grouping lost its time range: %+v", last)
	}
}

package bridge

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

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

func TestExecutionTimelineRetainsMoreStepsAndGroupsRepeats(t *testing.T) {
	var card store.IntakeCard
	at := time.Date(2026, 12, 2, 15, 49, 55, 0, time.UTC)
	for i := range 65 {
		appendExecutionStep(&card, fmt.Sprintf("step %02d", i), at.Add(time.Duration(i)*time.Second))
	}
	lastAt := at.Add(64 * time.Second)
	appendExecutionStep(&card, "step 64", lastAt.Add(time.Second))
	appendExecutionStep(&card, "step 64", lastAt.Add(2*time.Second))
	if card.OmittedSteps != 5 || len(card.ExecutionSteps) != 60 || card.ExecutionSteps[0].Text != "step 05" {
		t.Fatalf("unexpected retained window: %d, %d, %+v", card.OmittedSteps, len(card.ExecutionSteps), card.ExecutionSteps[0])
	}
	last := card.ExecutionSteps[len(card.ExecutionSteps)-1]
	if last.Count != 3 || !last.Since.Equal(lastAt) || !last.At.Equal(lastAt.Add(2*time.Second)) {
		t.Fatalf("repeat grouping lost its time range: %+v", last)
	}
}

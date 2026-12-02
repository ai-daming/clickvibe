package bridge

import (
	"fmt"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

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

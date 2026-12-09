package bridge

import (
	"encoding/json"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/internal/reviewwait"
)

func TestReviewWaitLeadReplyNotice(t *testing.T) {
	const blocker = "验收正文仍是旧版本。"
	for _, heading := range []string{reviewWaitHeading, reviewwait.LeadReplyHeading} {
		phase, body := detectReviewPause(heading + "\n \n" + blocker)
		if phase != feishu.PhaseReviewWait || body != blocker {
			t.Errorf("unexpected review notice: phase=%q body=%q", phase, body)
		}
	}
}

func TestTaskDiscussionReachesLeadReplyEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     string
		attention *daemonclient.Attention
	}{
		{name: "running", state: stateRunning},
		{name: "reviewing", state: stateReviewing},
		{name: "waiting for merge", state: stateReadyMerge, attention: testAttention(kindReadyToMerge, 9, 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, _, daemon := boundRoutingHarness(t, tc.state, tc.attention)
			deliver(t, service, testApprover, "可以合并吗？")
			calls := daemon.recorded()
			if len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/reply" {
				t.Fatalf("question did not use task reply: %+v", calls)
			}
			var command daemonclient.Command
			if err := json.Unmarshal([]byte(calls[0].Body), &command); err != nil {
				t.Fatal(err)
			}
			if command.Text != "可以合并吗？" || (tc.attention != nil && command.AttentionID != tc.attention.ID) {
				t.Fatalf("reply did not preserve discussion text or current question: %+v", command)
			}
		})
	}
}

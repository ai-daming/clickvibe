package intake

import (
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestPausedDiscussionAction(t *testing.T) {
	for i := 0; i < 2; i++ {
		offer := i == 1
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		if offer {
			offerConfirmation(t, s, session, nowMilli()-1000)
			deliverConfirmation(t, s, session, nowMilli()-500, "current")
			if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "supplement", Kind: "message", Actor: "requester", Text: "改下范围", SentAt: nowMilli()}); err != nil {
				t.Fatal(err)
			}
		}
		row, _ := loadIntakeRecord(t, db, session.ID)
		if err := s.failRead(t.Context(), row, "讨论", store.ErrConflict, false); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "resume", Kind: "message", Actor: "requester", Text: "继续处理", SentAt: nowMilli()}); err != nil {
			t.Fatal(err)
		}
		row, r := loadIntakeRecord(t, db, session.ID)
		actions, _ := discussionActions(r, true)
		if !slices.Contains(actions, "resume") || slices.Contains(actions, "direct") || slices.Contains(actions, "confirm") {
			t.Fatalf("actions = %v", actions)
		}
		if err := s.executeIntake(t.Context(), WorkerOptions{Agent: &observeAgent{result: &intakeagent.Result{Action: "resume", DecisionMessageID: "resume", DecisionSenderOpenID: "requester"}}}, row, r); err != nil {
			t.Fatal(err)
		}
		row, r = loadIntakeRecord(t, db, session.ID)
		wantMessageID := "original"
		if offer {
			wantMessageID = "supplement"
		}
		lastMessage := r.Messages[len(r.Messages)-1]
		if lastMessage.ID != wantMessageID || lastMessage.Actor != "requester" {
			t.Fatalf("last message = %+v", lastMessage)
		}
		if r.Pending != pendingDiscussion || row.Status != statusProcessing || row.NextAt <= 0 || r.ApprovedID != "" {
			t.Fatalf("row = %+v, discussion = %+v", row, r)
		}
	}
}

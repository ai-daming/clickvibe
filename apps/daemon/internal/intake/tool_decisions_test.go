package intake

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestAgentApprovedPauseResume(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	for _, action := range []string{"pause", "resume", "cancel"} {
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: action, Kind: "message", Actor: "requester", Text: "测试", SentAt: nowMilli()}); err != nil {
			t.Fatal(err)
		}
		s.runDue(t.Context(), WorkerOptions{Agent: &observeAgent{result: &intakeagent.Result{Action: action, DecisionMessageID: action, DecisionSenderOpenID: "requester"}}})
		row, r := loadIntakeRecord(t, db, session.ID)
		switch action {
		case "pause":
			if r.Status != statusPaused || r.ApprovedID != "original" || row.NextAt != 0 {
				t.Fatalf("pause: %+v next=%d", r, row.NextAt)
			}
		case "resume":
			if r.Status != statusProcessing || r.ApprovedID != "original" || r.Pending != pendingSummary || row.NextAt <= 0 {
				t.Fatalf("resume: %+v next=%d", r, row.NextAt)
			}
		case "cancel":
			if r.Status != statusCancelled || r.Pending != "" || r.ApprovedID != "" {
				t.Fatalf("cancel: %+v", r)
			}
		}
	}
}

func TestAgentOfferControls(t *testing.T) {
	for _, action := range []string{"confirm", "reuse", "new"} {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		row, r := loadIntakeRecord(t, db, session.ID)
		if action == "confirm" {
			r.Status = statusAwaitingConfirmation
			r.SpecEnabled = true
		} else {
			r.Status = statusAwaitingDuplicate
		}
		r.DuplicateNumber = 42
		r.Pending = ""
		r.UnanalyzedInputs = 0
		r.DeliveryID = "prompt"
		r.OfferAt, r.DeliveredAt = 1, 2
		r.DeliveredMessageID = "anchor"
		if err := addDiscussionInput(&r, &row, Input{ID: "choice", Actor: "requester", Kind: "message", Text: "测试", SentAt: 3, ParentMessageID: "anchor"}, true); err != nil {
			t.Fatal(err)
		}
		r.Status, r.Pending = statusCollecting, ""
		if err := applyAgentAction(&r, &row, intakeagent.Result{Action: action, DecisionMessageID: "choice", DecisionSenderOpenID: "requester"}); err != nil {
			t.Fatal(err)
		}
		if r.ApprovedID != "choice" {
			t.Fatalf("%s approved=%q", action, r.ApprovedID)
		}
		if action == "confirm" {
			if r.Pending != pendingSummary {
				t.Fatalf("confirm did not proceed to issue draft: %s", r.Pending)
			}
		} else if r.DuplicateChoice != action {
			t.Fatalf("%s duplicate choice=%q", action, r.DuplicateChoice)
		}
	}
}

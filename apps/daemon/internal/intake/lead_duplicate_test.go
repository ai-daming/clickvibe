package intake

import (
	"context"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

type duplicateLeadGitHub struct {
	nativeFlowGitHub
	gets int
}

func (g *duplicateLeadGitHub) GetIntakeIssue(_ context.Context, _ config.Repo, n int) (github.IntakeIssue, error) {
	g.gets++
	return github.IntakeIssue{Number: n, State: "open", URL: "https://github.com/acme/app/issues/19"}, nil
}

func TestLeadDuplicateUsesRealCandidatesAndSavedDraft(t *testing.T) {
	for _, choice := range []string{"new", "reuse", "forged"} {
		t.Run(choice, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "room/topic", nil)
			g := &duplicateLeadGitHub{}
			number := 19
			if choice == "forged" {
				number = 51
			}
			a := &recoveryAgent{results: []intakeagent.Result{{
				Intent:         intakeagent.IntentComplete,
				Draft:          summaryDraft(),
				DuplicateIssue: number,
			}, {
				Action:               choice,
				DecisionMessageID:    "choice",
				DecisionSenderOpenID: "requester",
			}}}
			opts := WorkerOptions{Agent: a, GitHub: g}
			s.runDue(t.Context(), opts)
			_, r := loadIntakeRecord(t, db, session.ID)
			if choice == "forged" {
				if g.posts != 0 || g.gets != 0 || r.ApprovedID != "" || r.DuplicateNumber != 0 || r.LeadDraft != nil || r.Status != statusPaused {
					t.Fatalf("forged choice: status=%v err=%q posts=%d gets=%d lists=%d approved=%q dup=%d draftNil=%v",
						r.Status, r.Error, g.posts, g.gets, g.lists, r.ApprovedID, r.DuplicateNumber, r.LeadDraft == nil)
				}
				return
			}
			if r.Status != statusAwaitingDuplicate || r.DuplicateNumber != 19 || r.LeadDraft == nil || r.ApprovedID != "" || g.posts != 0 {
				t.Fatalf("before choice: status=%v err=%q dup=%d draftNil=%v approved=%q posts=%d gets=%d lists=%d",
					r.Status, r.Error, r.DuplicateNumber, r.LeadDraft == nil, r.ApprovedID, g.posts, g.gets, g.lists)
			}
			if _, err := s.Add(t.Context(), "", session.ID, Input{
				ID:                 "delivery/reply",
				Kind:               "delivered",
				Actor:              "requester",
				DeliveryID:         r.DeliveryID,
				DeliveredMessageID: "anchor",
				SentAt:             r.OfferAt + 1,
			}); err != nil {
				t.Fatalf("add delivery: %v", err)
			}
			if _, err := s.Add(t.Context(), "", session.ID, Input{
				ID:              "choice",
				Kind:            "message",
				Actor:           "requester",
				ParentMessageID: "anchor",
				Text:            "选择" + choice,
				SentAt:          r.OfferAt + 2,
			}); err != nil {
				t.Fatalf("add choice: %v", err)
			}
			s.runDue(t.Context(), opts)
			s.runDue(t.Context(), opts)
			_, r = loadIntakeRecord(t, db, session.ID)
			if g.lists != 1 || a.intakes != 2 || a.dedupe != 0 || r.Status != statusCompleted {
				t.Fatalf("after choice: status=%v err=%q lists=%d intakes=%d dedupe=%d posts=%d gets=%d dup=%d reused=%v approved=%q draftNil=%v",
					r.Status, r.Error, g.lists, a.intakes, a.dedupe, g.posts, g.gets, r.DuplicateNumber, r.IssueReused, r.ApprovedID, r.LeadDraft == nil)
			}
			if choice == "new" {
				var title string
				if len(g.postTitles) > 0 {
					title = g.postTitles[0]
				}
				if g.posts != 1 || g.gets != 0 || r.IssueReused || title != summaryDraft().Title {
					t.Fatalf("new: status=%v err=%q posts=%d gets=%d reused=%v title=%q want=%q",
						r.Status, r.Error, g.posts, g.gets, r.IssueReused, title, summaryDraft().Title)
				}
				return
			}
			if g.posts != 0 || g.gets != 1 || !r.IssueReused {
				t.Fatalf("reuse: status=%v err=%q posts=%d gets=%d lists=%d reused=%v",
					r.Status, r.Error, g.posts, g.gets, g.lists, r.IssueReused)
			}
		})
	}
}

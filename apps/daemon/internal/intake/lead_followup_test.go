package intake

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestLeadPlainFollowupKeepsOfferUntilRequesterConfirms(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "room/topic", nil)
	shown := nowMilli() - 1000
	offerConfirmation(t, s, session, shown)
	deliverConfirmation(t, s, session, shown+1, "anchor")
	_, err := s.Add(t.Context(), "", session.ID, Input{
		Kind:   "message",
		ID:     "q",
		Actor:  "requester",
		Text:   "为什么",
		SentAt: shown + 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	g := &recoveryGitHub{}
	a := &recoveryAgent{results: []intakeagent.Result{
		{Reply: "是为了支持按项目筛选。"},
		{Intent: intakeagent.IntentComplete, Draft: summaryDraft()},
	}}
	opts := WorkerOptions{Agent: a, GitHub: g}
	s.runDue(t.Context(), opts)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation {
		t.Fatalf("status = %v, want %v (r.Error=%v)", r.Status, statusAwaitingConfirmation, r.Error)
	}
	if r.ApprovedID != "" {
		t.Fatalf("ApprovedID = %q, want empty (r.Error=%v)", r.ApprovedID, r.Error)
	}
	if r.DeliveredMessageID != "anchor" {
		t.Fatalf("DeliveredMessageID = %q, want %q (r.Error=%v)", r.DeliveredMessageID, "anchor", r.Error)
	}
	if r.LeadDraft != nil {
		t.Fatalf("LeadDraft = %v, want nil (r.Error=%v)", r.LeadDraft, r.Error)
	}
	if g.posts != 0 {
		t.Fatalf("posts = %d, want 0 (r.Error=%v)", g.posts, r.Error)
	}
	if a.intakes != 1 {
		t.Fatalf("intakes = %d, want 1 (r.Error=%v)", a.intakes, r.Error)
	}

	_, err = s.Add(t.Context(), "", session.ID, Input{
		Kind:            "message",
		ID:              "confirm-it",
		Actor:           "requester",
		Text:            "可以安排",
		ParentMessageID: "anchor",
		SentAt:          shown + 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.runDue(t.Context(), opts)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.LeadDraft == nil {
		t.Fatalf("LeadDraft = nil, want non-nil (r.Error=%v)", r.Error)
	}
	if r.ApprovedID != "confirm-it" {
		t.Fatalf("ApprovedID = %q, want %q (r.Error=%v)", r.ApprovedID, "confirm-it", r.Error)
	}
	if g.posts != 0 {
		t.Fatalf("posts = %d, want 0 (r.Error=%v)", g.posts, r.Error)
	}

	s.runDue(t.Context(), opts)
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 {
		t.Fatalf("posts = %d, want 1 (r.Error=%v)", g.posts, r.Error)
	}
	if g.lists != 1 {
		t.Fatalf("lists = %d, want 1 (r.Error=%v)", g.lists, r.Error)
	}
	if a.intakes != 2 {
		t.Fatalf("intakes = %d, want 2 (r.Error=%v)", a.intakes, r.Error)
	}
	if a.dedupe != 0 {
		t.Fatalf("dedupe = %d, want 0 (r.Error=%v)", a.dedupe, r.Error)
	}
}

func TestLeadDirectAfterPlainDiscussion(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "board/owner", nil)
	g := &recoveryGitHub{}
	agent := &recoveryAgent{results: []intakeagent.Result{
		{Reply: "可按认证名字、任务标签、编号的顺序显示。"},
		{Reply: "标签由 Lead 派工时指定。在留言板显示函数里改。"},
		{Intent: intakeagent.IntentComplete, Draft: summaryDraft()},
	}}
	for i, text := range []string{"", "谁起的？改在哪里？", "没错，就这样，先改成这样我看看"} {
		if i > 0 {
			_, r := loadIntakeRecord(t, db, session.ID)
			if !r.Proposal.empty() || r.DeliveryID != "" || r.Status != statusCollecting || g.posts != 0 {
				t.Fatal(r.Status, g.posts)
			}
			msg := Input{ID: text, Kind: "message", Actor: "requester", SentAt: nowMilli() + 1, Text: text}
			for range 2 {
				if _, err := s.Add(t.Context(), "", session.ID, msg); err != nil {
					t.Fatal(err)
				}
			}
		}
		runRecoveryWorker(t, s, g, agent)
	}
	for range 2 {
		runRecoveryWorker(t, s, g, agent)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCompleted || g.posts != 1 || g.lists != 1 || agent.intakes != 3 {
		t.Fatalf("state=%s error=%s posts=%d lists=%d turns=%d", r.Status, r.Error, g.posts, g.lists, agent.intakes)
	}
}

func TestLeadDirectAfterPlainDiscussionExcludesStaleInput(t *testing.T) {
	r := record{Session: Session{Origin: &Origin{Requester: "owner"}, UnanalyzedInputs: 1, Messages: []Message{
		{Role: intakeagent.RoleUser, ID: "q", Actor: "owner", SentAt: 1},
		{Role: intakeagent.RoleAssistant, ID: "a", SentAt: 2},
		{Role: intakeagent.RoleUser, ID: "request", Actor: "owner", SentAt: 3},
	}}}
	if a, _ := discussionActions(r, true); !hasAction(a, "direct") {
		t.Fatalf("no direct action: %v", a)
	}
	for _, change := range []func(*record){
		func(r *record) { r.Messages[2].Actor = "other" },
		func(r *record) { r.Messages[2].ParentMessageID = "old" },
		func(r *record) { r.Messages[2].ReplacesMessageID = "q" },
		func(r *record) { r.Messages[2].SentAt = 1 },
		func(r *record) { r.UnanalyzedInputs = 2 },
		func(r *record) {
			r.Proposal = proposalSnapshot{Status: statusAwaitingConfirmation, DeliveryID: "pending", OfferAt: 2}
		},
	} {
		c := r
		c.Messages = append([]Message(nil), r.Messages...)
		change(&c)
		if a, _ := discussionActions(c, true); hasAction(a, "direct") || hasAction(a, "confirm") {
			t.Fatalf("unsafe action: %+v %v", c.Messages[2], a)
		}
	}
}

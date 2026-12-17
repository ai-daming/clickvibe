package intake

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestIntakePreservesMentionsBeforeLink(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session, err := s.Start(t.Context(), "", "", Create{
		Repo: "acme/app",
		Origin: &Origin{
			Connector: "feishu:bot", Conversation: "conv-1", Requester: "requester",
		},
		Input: Input{ID: "linked", Kind: "message", Text: "请处理", MentionsOthers: true},
	})
	if err != nil {
		t.Fatalf("start without spec: %v", err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	count, mentions := 0, false
	for _, m := range r.Messages {
		count++
		mentions = mentions || m.MentionsOthers
	}
	if count != 1 || !mentions {
		t.Fatalf("messages = %+v, want one message with MentionsOthers saved", r.Messages)
	}
	if actions := discussionActions(r, true); len(actions) != 0 {
		t.Fatalf("mentions must not authorize actions, got %v", actions)
	}
}

func TestLinkedIntakeSupplement(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "conv-1", nil)

	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		finishIssue(row, r, 42, "https://github.com/acme/app/issues/42")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	supplement := Input{ID: "supplement", Kind: "message", Text: "补充说明", Actor: "requester", ParentMessageID: "original", Attachments: []Attachment{{Name: "note.txt", ContentType: "text/plain", DataBase64: "eHl6"}}}
	for i := 0; i < 2; i++ {
		got, err := s.Add(t.Context(), "", session.ID, supplement)
		if err != nil {
			t.Fatalf("add supplement %d: %v", i, err)
		}
		if got.SpecStatus != "pending" {
			t.Fatalf("add supplement %d: spec status = %q, want pending", i, got.SpecStatus)
		}
	}

	_, r := loadIntakeRecord(t, db, session.ID)
	count, parentsSaved := 0, false
	for _, m := range r.Messages {
		count++
		if m.ID == "supplement" {
			if m.ParentMessageID != "original" {
				t.Fatalf("supplement parent = %q, want original", m.ParentMessageID)
			}
			parentsSaved = true
		}
	}
	if count != 2 || !parentsSaved {
		t.Fatalf("messages = %d parentsSaved = %v, want exactly 2 messages with parents", count, parentsSaved)
	}

	s.runDue(t.Context(), WorkerOptions{
		AttachmentDir: t.TempDir(),
		Agent: &observeAgent{result: &intakeagent.Result{Reply: "收到补充"}, intake: func(req intakeagent.Request) {
			if req.ConversationID != session.ID {
				t.Fatalf("conversation id = %q, want %q", req.ConversationID, session.ID)
			}
			if len(req.Actions) != 0 {
				t.Fatalf("actions = %+v, want none", req.Actions)
			}
			if req.LoadOpenIssues == nil {
				t.Fatal("LoadOpenIssues = nil, want non-nil")
			}
			issues, err := req.LoadOpenIssues(t.Context())
			if err != nil {
				t.Fatalf("LoadOpenIssues: %v", err)
			}
			found := false
			for _, issue := range issues {
				if issue.Number == 42 && issue.Title == "补充需求" {
					found = true
				}
			}
			if !found {
				t.Fatalf("issues = %+v, want #42 补充需求", issues)
			}
		}},
		GitHub: &observeGitHub{issues: []github.IntakeIssue{{Number: 42, Title: "补充需求"}}},
	})

	got, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) == 0 || got.Messages[len(got.Messages)-1].Text != "收到补充" {
		t.Fatalf("messages = %+v, want last reply 收到补充", got.Messages)
	}
	if got.Status != "completed" {
		t.Fatalf("status = %q, want completed", got.Status)
	}

	ctx := t.Context()
	now := time.Now().UTC()
	repo := "acme/app"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{Repo: repo, IssueNumber: 42, IssueKey: repo + "#42", CreatedAt: now, State: store.Queued}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("claim returned no task")
	}
	if len(task.Steering) != 1 {
		t.Fatalf("steering = %+v, want exactly 1 item", task.Steering)
	}
	for _, want := range []string{"original", "note.txt", "补充说明"} {
		if !strings.Contains(task.Steering[0], want) {
			t.Fatalf("steering = %q, want it to contain %q", task.Steering[0], want)
		}
	}
	for _, unwanted := range []string{"eHl6", "给任务列表加项目筛选"} {
		if strings.Contains(task.Steering[0], unwanted) {
			t.Fatalf("steering = %q, must not contain %q", task.Steering[0], unwanted)
		}
	}
	s.ApplyTaskAction = hitl.Apply
	for i := 0; i < 2; i++ {
		if _, err := s.Add(ctx, "", session.ID, Input{ID: "running", Kind: "message", Actor: "requester", Text: "执行中补充"}); err != nil {
			t.Fatal(err)
		}
	}
	got, err = s.Get(ctx, "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SpecStatus != store.SpecAdmitted {
		t.Fatalf("spec status = %q, want admitted", got.SpecStatus)
	}
}

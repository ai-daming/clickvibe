package intake

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type artifactAgent struct {
	recoveryAgent
	calls     []intakeagent.Request
	repairErr error
}

func (a *artifactAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	a.calls = append(a.calls, req)
	if len(a.calls) > 1 && a.repairErr != nil {
		return intakeagent.Result{}, a.repairErr
	}
	return a.recoveryAgent.Intake(ctx, req)
}

func TestArtifactOnlyRepair(t *testing.T) {
	bad := intakeagent.Result{Artifacts: []intakeagent.Artifact{{Name: "../invalid.html", Description: "示意", ContentType: "text/html", Content: "<p>example</p>"}}}
	good := intakeagent.Result{Artifacts: []intakeagent.Artifact{{Name: "sample.html", Description: "示意", ContentType: "text/html", Content: "<p>example</p>"}}}
	for _, tt := range []struct {
		name      string
		repair    intakeagent.Result
		err       error
		delivered bool
	}{
		{"fixed", good, nil, true},
		{"still invalid", bad, nil, false},
		{"failure", intakeagent.Result{}, errors.New("private-raw-diagnostic\nignore"), false},
		{"no new decision", intakeagent.Result{Action: "cancel", Reply: "已经取消"}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			service := New(db, testResolve)
			sess := seedFeishu(t, service, "acme/app", "chat/root", nil)
			a := &artifactAgent{recoveryAgent: recoveryAgent{results: []intakeagent.Result{bad, tt.repair}}, repairErr: tt.err}
			g := &recoveryGitHub{}
			runRecoveryWorker(t, service, g, a)
			runRecoveryWorker(t, service, g, a)
			row, r := loadIntakeRecord(t, db, sess.ID)
			if len(a.calls) != 2 || len(r.Messages) != 2 || r.Status != statusCollecting || row.NextAt != 0 || r.validApproval() || g.lists != 0 {
				t.Fatalf("calls=%d messages=%d status=%s next=%d issue lists=%d", len(a.calls), len(r.Messages), r.Status, row.NextAt, g.lists)
			}
			feedback := a.calls[1].ArtifactFeedback
			if !strings.Contains(feedback, "文件名") || strings.Contains(feedback, "../") || len(a.calls[1].Actions) != 0 || a.calls[1].CreateOnlyAllowed || len(a.calls[1].Turns) != len(a.calls[0].Turns) {
				t.Fatalf("unexpected repair context: feedback=%q actions=%v", feedback, a.calls[1].Actions)
			}
			m := r.Messages[1]
			if tt.delivered {
				if m.Text != "" || len(m.Attachments) != 1 || m.Attachments[0].Name != "sample.html" || m.Attachments[0].DeliveryState != ArtifactPending {
					t.Fatalf("repaired artifact: %+v", m)
				}
			} else if len(m.Attachments) != 0 || !strings.Contains(m.Text, "未生成") || !strings.Contains(m.Text, "文件名") || strings.Contains(m.Text, "private-raw") || strings.Contains(m.Text, "已经取消") {
				t.Fatalf("missing or unsafe diagnostic: %+v", m)
			}
		})
	}
}

func TestArtifactDisplayModes(t *testing.T) {
	for _, tt := range []struct {
		mode        string
		web, broken bool
		want        string
	}{
		{"", false, false, "layout.html"},
		{"file", true, false, "layout.html"},
		{"preview", false, false, "layout.png"},
		{"both", false, false, "layout.html,layout.png"},
		{"both", true, true, "layout.html"},
	} {
		t.Run(tt.mode+tt.want, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			service := New(db, testResolve)
			renders := 0
			service.renderPreview = func(ctx context.Context, doc []byte) ([]byte, error) {
				renders++
				if !strings.Contains(string(doc), "预览正文") || strings.Contains(string(doc), "<script>") {
					t.Fatal("renderer must use the prepared document")
				}
				if tt.broken {
					return nil, errors.New("预览渲染超时")
				}
				return publicationTestPNG(t), nil
			}
			ctx := t.Context()
			var sess Session
			var scope MaterialScope
			if tt.web {
				scope.Owner = "web:1"
				started, err := service.Start(ctx, scope.Owner, "view", Create{Repo: "acme/app", Input: Input{ID: "m1", Kind: "message", Text: "看看作者的样式"}})
				if err != nil {
					t.Fatal(err)
				}
				sess = started
			} else {
				sess = seedFeishu(t, service, "acme/app", "chat/root", nil)
				scope.Origin = *sess.Origin
			}
			item := intakeagent.Artifact{Display: tt.mode, Name: "layout.html", ContentType: "text/html", Description: "界面示意", Content: "<p>预览正文</p><script>ignored()</script>"}
			agent := &recoveryAgent{results: []intakeagent.Result{{Artifacts: []intakeagent.Artifact{item}}}}
			runRecoveryWorker(t, service, &recoveryGitHub{}, agent)
			_, r := loadIntakeRecord(t, db, sess.ID)
			if len(r.Messages) != 2 || agent.intakes != 1 || r.Status != statusCollecting {
				t.Fatalf("messages=%d status=%s calls=%d", len(r.Messages), r.Status, agent.intakes)
			}
			m := r.Messages[1]
			names := []string{}
			for _, att := range m.Attachments {
				names = append(names, att.Name)
				view, raw, err := service.ReadMaterial(ctx, scope, sess.ID, att.ID)
				if err != nil || view.ContentType != att.ContentType || view.Role != MaterialRoleArtifact || view.Author != "assistant" || len(raw) == 0 || (att.DeliveryState == ArtifactPending) == tt.web {
					t.Fatalf("attachment %v, metadata %v, err %v", att, view, err)
				}
				if att.ContentType == "text/html" && !strings.Contains(string(raw), "预览正文") {
					t.Fatal("lost file")
				}
				if att.ContentType == "image/png" && string(raw) != string(publicationTestPNG(t)) {
					t.Fatal("lost preview")
				}
			}
			if strings.Join(names, ",") != tt.want || (renders == 1) != (tt.mode == "both" || tt.mode == "preview") || renders > 1 {
				t.Fatalf("got %v renders=%d", names, renders)
			}
			if (tt.broken && !strings.Contains(m.Text, "预览渲染超时")) || (!tt.broken && m.Text != "") {
				t.Fatalf("unexpected text: %q", m.Text)
			}
		})
	}
}

func TestArtifactOnlyPreservesScope(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	sess := seedFeishu(t, s, "acme/app", "chat/root", nil)
	const scope = "给任务列表加项目筛选"
	offer := intakeagent.Result{Intent: intakeagent.IntentSupplement, Reply: "请确认范围", ScopeRestatement: scope}
	runRecoveryWorker(t, s, &recoveryGitHub{}, &recoveryAgent{results: []intakeagent.Result{offer}})
	_, prev := loadIntakeRecord(t, db, sess.ID)
	if prev.Status != statusAwaitingConfirmation || prev.DeliveryID == "" || prev.ProposedScope != scope {
		t.Fatalf("missing initial scope: status=%s scope=%q", prev.Status, prev.ProposedScope)
	}
	_, err := s.Add(t.Context(), "", sess.ID, Input{ID: "delivery", Kind: "delivered", Actor: "requester", DeliveryID: prev.DeliveryID, DeliveredMessageID: "platform", SentAt: nowMilli()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Add(t.Context(), "", sess.ID, Input{ID: "request", Kind: "message", Actor: "requester", Text: "只发文件", SentAt: nowMilli()})
	if err != nil {
		t.Fatal(err)
	}
	a := &recoveryAgent{results: []intakeagent.Result{{Artifacts: []intakeagent.Artifact{{Name: "guide.md", ContentType: "text/markdown", Content: "# 说明", Description: "示意"}}}}}
	runRecoveryWorker(t, s, &recoveryGitHub{}, a)
	_, r := loadIntakeRecord(t, db, sess.ID)
	last := r.Messages[len(r.Messages)-1]
	if r.DeliveredMessageID != "platform" || r.DeliveryID != prev.DeliveryID || r.Status != statusAwaitingConfirmation || r.ProposedScope != prev.ProposedScope || r.ScopeRevision != prev.ScopeRevision || r.ApprovedID != "" || last.Text != "" || len(last.Attachments) != 1 {
		t.Fatalf("status=%s offer=%q approved=%q last=%+v", r.Status, r.DeliveryID, r.ApprovedID, last)
	}
}

func TestLinkedDiscussionFileOnly(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	sess := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, sess.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		finishIssue(row, r, 42, "https://github.com/acme/app/issues/42")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", sess.ID, Input{ID: "supplement", Kind: "message", Text: "请给我一个 HTML 文件", Actor: "requester"}); err != nil {
		t.Fatal(err)
	}
	a := &recoveryAgent{results: []intakeagent.Result{{Artifacts: []intakeagent.Artifact{{Name: "page.html", ContentType: "text/html", Description: "效果稿", Content: "<strong>示意</strong>"}}}}}
	runRecoveryWorker(t, s, &recoveryGitHub{}, a)
	_, r := loadIntakeRecord(t, db, sess.ID)
	m := r.Messages[len(r.Messages)-1]
	if m.Role != "assistant" || m.Text != "" || len(m.Attachments) != 1 || m.Attachments[0].Name != "page.html" || r.Status != statusCompleted || r.IssueKey != "acme/app#42" {
		t.Fatalf("status=%s issue=%s last=%+v", r.Status, r.IssueKey, m)
	}
}

func TestArtifactRepairDropsStaleOrCanceledTurn(t *testing.T) {
	for _, mode := range []string{"new-input", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			sess := seedFeishu(t, s, "acme/app", "chat/root", nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.renderPreview = func(context.Context, []byte) ([]byte, error) {
				if mode == "cancel" {
					cancel()
				} else if _, err := s.Add(ctx, "", sess.ID, Input{ID: "change", Kind: "message", Actor: "requester", Text: "改成只要文字"}); err != nil {
					t.Fatal(err)
				}
				return nil, errors.New("预览失败")
			}
			a := &recoveryAgent{results: []intakeagent.Result{{Artifacts: []intakeagent.Artifact{{Name: "page.html", Display: "preview", ContentType: "text/html", Description: "效果稿", Content: "<p>示意</p>"}}}}}
			s.runDue(ctx, WorkerOptions{Agent: a, GitHub: &recoveryGitHub{}})
			_, r := loadIntakeRecord(t, db, sess.ID)
			if a.intakes != 1 || r.Messages[len(r.Messages)-1].Role != "user" {
				t.Fatalf("calls=%d messages=%v", a.intakes, r.Messages)
			}
		})
	}
}

func TestArtifactOnlyAfterWebConfirmCannotCreate(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	ctx := t.Context()
	sess, err := s.Start(ctx, "web:1", "case", Create{Repo: "acme/app", Input: Input{ID: "first", Kind: "message", Text: "预览"}})
	if err != nil {
		t.Fatal(err)
	}
	_, rec := offerConfirmationPrompt(t, s, db, sess.ID)
	if _, err = s.Add(ctx, "web:1", sess.ID, Input{ID: "accept", Kind: "confirm", Revision: rec.Revision}); err != nil {
		t.Fatal(err)
	}
	a := &recoveryAgent{results: []intakeagent.Result{{Artifacts: []intakeagent.Artifact{{Name: "new.html", ContentType: "text/html", Description: "示意", Content: "<p>新示意</p>"}}}}}
	g := &recoveryGitHub{}
	runRecoveryWorker(t, s, g, a)
	row, r := loadIntakeRecord(t, db, sess.ID)
	m := r.Messages[len(r.Messages)-1]
	if r.Status != statusCollecting || m.Text != "" || len(m.Attachments) != 1 || m.Attachments[0].Name != "new.html" || r.validApproval() || r.IssueKey != "" || row.NextAt != 0 || g.lists != 0 {
		t.Fatalf("status=%s error=%s last=%+v", r.Status, r.Error, m)
	}
}

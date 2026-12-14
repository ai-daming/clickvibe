package intake

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestArtifactFlowReceiptsAndVersions(t *testing.T) {
	ctx := t.Context()
	db, _ := openIntakeStore(t)
	service := New(db, testResolve)
	session := seedFeishu(t, service, "acme/app", "chat/root", nil)
	first := intakeagent.Artifact{Name: "review.md", ContentType: "text/markdown", Description: "建议稿", Content: "# 左侧"}
	second := first
	second.Content = "# 右侧"
	agent := &recoveryAgent{results: []intakeagent.Result{
		{Intent: intakeagent.IntentSupplement, Reply: "看第一版布局。", Artifacts: []intakeagent.Artifact{first, {Name: "broken"}}},
		{Intent: intakeagent.IntentSupplement, Reply: "第二版只改名称。", Artifacts: []intakeagent.Artifact{second}},
	}}
	options := WorkerOptions{Agent: agent, GitHub: &recoveryGitHub{}, AttachmentDir: t.TempDir()}
	service.runDue(ctx, options)
	view, err := service.Get(ctx, "", session.ID)
	if err != nil || len(view.Messages) != 2 || len(view.Messages[1].Attachments) != 1 || !strings.Contains(view.Messages[1].Text, "未生成") {
		t.Fatalf("partial generation lost the good item: %+v %v", view, err)
	}
	file := view.Messages[1].Attachments[0]
	if file.DeliveryState != "pending" || file.ID == "" || file.DataBase64 != "" {
		t.Fatalf("bad initial state: %+v", file)
	}
	receipt := Input{Kind: "artifact_receipt", ID: "ack", ArtifactID: file.ID, Actor: "other", DeliveryState: "unknown"}
	if _, err := service.Add(ctx, "", session.ID, receipt); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("foreign receipt: %v", err)
	}
	receipt.Actor = "requester"
	for range 2 {
		if _, err := service.Add(ctx, "", session.ID, receipt); err != nil {
			t.Fatal(err)
		}
	}
	receipt.ID, receipt.DeliveryState, receipt.DeliveredMessageID = "confirmed", "delivered", "om_file"
	if _, err := service.Add(ctx, "", session.ID, receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Add(ctx, "", session.ID, Input{ID: "next", Kind: "message", Text: "保留布局，改名称", Actor: "requester", ParentMessageID: "om_file"}); err != nil {
		t.Fatal(err)
	}
	service.runDue(ctx, options)
	view, err = service.Get(ctx, "", session.ID)
	if err != nil || len(view.Messages) != 4 || len(view.Messages[3].Attachments) != 1 || view.Messages[1].Attachments[0].DeliveryState != "delivered" {
		t.Fatalf("receipts replayed or draft lost: %+v %v", view, err)
	}
	newFile := view.Messages[3].Attachments[0]
	if newFile.ID == file.ID || newFile.DeliveryState != "pending" {
		t.Fatalf("version reused: %+v", newFile)
	}
	for id, expected := range map[string]string{file.ID: first.Content, newFile.ID: second.Content} {
		meta, raw, err := service.ReadMaterial(ctx, MaterialScope{Origin: *session.Origin}, session.ID, id)
		if err != nil || string(raw) != expected || meta.Role != MaterialRoleArtifact || meta.Author != "assistant" {
			t.Fatalf("artifact changed: %+v %s %v", meta, raw, err)
		}
	}
}

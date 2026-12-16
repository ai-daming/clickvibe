package intake

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

type materialFlowAgent struct {
	recoveryAgent
	requests []intakeagent.Request
}

func TestMaterialFlowShortReferenceUsesWholeTranscript(t *testing.T) {
	rec := record{Session: Session{ID: "session", Messages: []Message{
		{ID: "first", Attachments: []Attachment{{ID: "mat_first"}, {ID: "mat_second"}}},
		{ID: "last", Attachments: []Attachment{{DataBase64: "YQ=="}}},
	}}}
	if got := resolveMaterialReference(rec, "3"); got != legacyMaterialID("session", "last", 0) {
		t.Fatalf("resolved %q", got)
	}
	if got := resolveMaterialReference(rec, "2"); got != "mat_second" {
		t.Fatal(got)
	}
	for _, id := range []string{"4", "01", "-1", "mat_first", ""} {
		if got := resolveMaterialReference(rec, id); got != id {
			t.Fatalf("unexpected remapping %q", got)
		}
	}
}

func (agent *materialFlowAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	agent.requests = append(agent.requests, req)
	return agent.recoveryAgent.Intake(ctx, req)
}

func TestMaterialFlowNinthAndRepeat(t *testing.T) {
	for _, retry := range []bool{false, true} {
		db, _ := openIntakeStore(t)
		service := New(db, testResolve)
		var files []Attachment
		for num := 1; num <= 9; num++ {
			files = append(files, Attachment{Name: fmt.Sprintf("%d.md", num), ContentType: "text/markdown", DataBase64: base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("更正 %d：不要改右侧", num)))})
		}
		session := seedFeishu(t, service, "acme/app", "chat/root", files)
		read := intakeagent.Result{MaterialIDs: []string{legacyMaterialID(session.ID, "original", 8)}}
		final := intakeagent.Result{Reply: "只改左侧"}
		if retry {
			final = read
		}
		agent := &materialFlowAgent{recoveryAgent: recoveryAgent{results: []intakeagent.Result{read, final}}}
		dir := t.TempDir()
		service.runDue(t.Context(), WorkerOptions{Agent: agent, GitHub: &recoveryGitHub{}, AttachmentDir: dir})
		if len(agent.requests) != 2 || len(agent.requests[0].MaterialDirectory) != 9 || len(agent.requests[1].MaterialDirectory) != 0 || countExpandedRefs(agent.requests[1]) != 1 {
			t.Fatalf("unexpected read count %d", len(agent.requests))
		}
		var evidence string
		for _, turn := range agent.requests[1].Turns {
			evidence += turn.Text
		}
		if !strings.Contains(evidence, "更正 9：不要改右侧") || strings.Contains(evidence, "更正 1：") {
			t.Fatalf("wrong original: %s", evidence)
		}
		_, rec := loadIntakeRecord(t, db, session.ID)
		if retry && rec.Error == "" || !retry && (len(rec.Messages) != 2 || rec.Messages[1].Text != final.Reply) {
			t.Fatalf("unexpected response: %s %s", rec.Status, rec.Error)
		}
	}
}

func TestSpecPilotMaterialAndArtifact(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	options := WorkerOptions{GitHub: host, Agent: agent, AttachmentDir: t.TempDir()}
	service.runDue(ctx, options)
	file := Attachment{Name: "scope.md", ContentType: "text/markdown", DataBase64: base64.StdEncoding.EncodeToString([]byte("不要改右侧"))}
	if _, err := service.Add(ctx, "", session.ID, Input{ID: "update", Actor: "requester", Kind: "message", Attachments: []Attachment{file}}); err != nil {
		t.Fatal(err)
	}
	agent.analyze = func(req intakeagent.SpecRequest) intakeagent.SpecResult {
		if len(req.Request.MaterialDirectory) == 0 {
			t.Fatal("missing spec material directory")
		}
		if req.Request.LoadMaterials == nil {
			t.Fatal("missing spec load materials callback")
		}
		if req.Request.ConversationID != session.ID {
			t.Fatalf("spec conversation id = %q, want %q", req.Request.ConversationID, session.ID)
		}
		text, err := req.Request.LoadMaterials(ctx, []string{legacyMaterialID(session.ID, "update", 0)})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "不要改右侧") {
			t.Fatalf("loaded material %q missing attachment content", text)
		}
		if _, err := req.Request.LoadMaterials(ctx, []string{legacyMaterialID(session.ID, "update", 99)}); err == nil {
			t.Fatal("loading missing legacy material succeeded")
		}
		return intakeagent.SpecResult{Status: "question", Summary: "按更正只改左侧", Question: "左侧是否保留名称？", Artifacts: []intakeagent.Artifact{{Name: "rules.md", ContentType: "text/markdown", Description: "规则草案", Content: "# 保留右侧"}}}
	}
	service.runSpec(ctx, options)
	_, rec := loadIntakeRecord(t, service.DB, session.ID)
	if len(agent.requests) != 1 || rec.SpecStatus != "question" || len(rec.Messages[len(rec.Messages)-1].Attachments) != 1 {
		t.Fatalf("spec %s: %s; calls %d", rec.SpecStatus, rec.SpecSummary, len(agent.requests))
	}
}

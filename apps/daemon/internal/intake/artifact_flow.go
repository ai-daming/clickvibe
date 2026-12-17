package intake

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/browserqa"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type artifactBatch struct {
	items  []PreparedArtifact
	failed int
	cause  string
}

// Keep one actionable reason. Never put model-supplied paths, HTML or tool
// arguments into a diagnostic, a repair prompt or a conversation message.
func (b *artifactBatch) reject(index int, reason string) {
	b.failed++
	if b.cause == "" {
		b.cause = fmt.Sprintf("第 %d 件：%s", index+1, limitText(github.SummarizeDiagnostic(reason), 180))
	}
}

func (service *Service) prepareArtifacts(ctx context.Context, row store.IntakeRow, rec record, proposals []intakeagent.Artifact) artifactBatch {
	var batch artifactBatch
	scope := MaterialScope{Owner: row.Owner}
	if row.Owner == "" && rec.Origin != nil {
		scope.Origin = *rec.Origin
	}
	for index, proposal := range proposals {
		if ctx.Err() != nil {
			break
		}
		if index >= 8 {
			batch.reject(index, "每轮最多生成 8 件附件")
			continue
		}
		display := proposal.Display
		if display == "" {
			display = "file"
		}
		if display != "file" && (proposal.ContentType != "text/html" || (display != "preview" && display != "both")) {
			batch.reject(index, "文件使用 file，HTML 还可选择 preview 或 both")
			continue
		}
		var source []byte
		if proposal.SourceID != "" {
			proposal.SourceID = resolveMaterialReference(rec, proposal.SourceID)
			meta, data, err := service.ReadMaterial(ctx, scope, row.ID, proposal.SourceID)
			if err != nil || meta.ID != proposal.SourceID {
				batch.reject(index, "当前会话中找不到可读取的源材料")
				continue
			}
			source = data
		}
		proposal.Description = intakeagent.SanitizeSecretsKeepLinks(proposal.Description)
		proposal.Content = intakeagent.SanitizeSecretsKeepLinks(proposal.Content)
		prepared, err := BuildArtifact(proposal, source, fmt.Sprintf("artifact:%d:%d", rec.Revision+1, index))
		if err != nil {
			reason := strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
			if !validAttachmentName(proposal.Name) {
				reason = "需要有效文件名，不能包含路径"
			}
			batch.reject(index, reason)
			continue
		}
		if display != "preview" {
			batch.items = append(batch.items, prepared)
		}
		if display == "file" {
			continue
		}
		// Preview exactly the offline document delivered for this version.
		// A failed render must never discard a requested download.
		render := service.renderPreview
		if render == nil {
			render = browserqa.RenderPreview
		}
		image, err := render(ctx, prepared.Data)
		if err != nil {
			batch.reject(index, err.Error())
			continue
		}
		prepared.Name = strings.TrimSuffix(prepared.Name, filepath.Ext(prepared.Name)) + ".png"
		prepared.ContentType = "image/png"
		prepared.OperationID += ":preview"
		prepared.Data = image
		batch.items = append(batch.items, prepared)
	}
	return batch
}

type discussionAnswer struct {
	intakeagent.Result
	reads []intakeagent.Request
	batch artifactBatch
}

// Check the current row again before any extra model call. Never regenerate
// a successful item, including the file half of a partially rendered pair.
func (s *Service) prepareDiscussionArtifacts(ctx context.Context, o WorkerOptions, row *store.IntakeRow, r record, repo config.Repo, req intakeagent.Request, answer *discussionAnswer) error {
	answer.batch = s.prepareArtifacts(ctx, *row, r, answer.Artifacts)
	if err := ctx.Err(); err != nil {
		return err
	}
	if answer.batch.failed == 0 || len(answer.batch.items) > 0 || strings.TrimSpace(answer.Reply) != "" || answer.Action != "" || answer.Intent != "" {
		return nil
	}
	if !admitting(ctx, o) {
		return store.ErrConflict
	}
	next, err := s.beginRun(ctx, *row, runPhaseClarify, o)
	if err != nil {
		return err
	}
	obs := newRunObserver()
	req.ArtifactFeedback = answer.batch.cause
	req.Actions, req.CreateOnlyAllowed, req.LoadOpenIssues = nil, false, nil
	req.Observe = obs.receive
	fixed, more, repairErr := s.discussLead(ctx, o, next, r, repo, req)
	answer.reads = append(answer.reads, more...)
	if repairErr == nil && (fixed.Action != "" || fixed.Intent != "" || fixed.MaterialIDs != nil || fixed.TargetBranch != nil || fixed.ScopeRestatement != "" || fixed.Draft != nil) {
		repairErr = errors.New("附件修正只能提供成品或普通答复")
	}
	if repairErr == nil {
		// Only use communication fields. A correction is never authority.
		answer.Result = intakeagent.Result{Reply: fixed.Reply, NativeLead: fixed.NativeLead}
		if len(fixed.Artifacts) > 0 {
			answer.batch = s.prepareArtifacts(ctx, next, r, fixed.Artifacts)
		}
		if len(answer.batch.items) == 0 {
			repairErr = fmt.Errorf("附件未生成：%s", answer.batch.cause)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The original batch still carries the generation failure when the
	// optional repair fails. Show it in the conversation, without a pause.
	*row = s.finishRun(ctx, next, obs, repairErr)
	return nil
}

func (batch artifactBatch) attach(tx *store.Tx, row store.IntakeRow, rec *record) error {
	if len(batch.items) == 0 && batch.failed == 0 {
		return nil
	}
	if len(rec.Messages) == 0 || rec.Messages[len(rec.Messages)-1].Role != intakeagent.RoleAssistant {
		return store.ErrConflict
	}
	message := &rec.Messages[len(rec.Messages)-1]
	for _, item := range batch.items {
		view, err := registerMaterial(tx, row, MaterialRegistration(item))
		if errors.Is(err, ErrInvalid) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
			batch.failed++
			continue
		}
		if err != nil {
			return err
		}
		file := Attachment{ID: view.ID, Name: view.Name, ContentType: view.ContentType}
		if row.Owner == "" {
			file.DeliveryState = ArtifactPending
		}
		message.Attachments = append(message.Attachments, file)
	}
	if batch.failed > 0 {
		notice := fmt.Sprintf("有 %d 件附件未生成", batch.failed)
		if batch.cause != "" {
			notice += "（" + batch.cause + "）"
		}
		notice += "。可说明需要哪一件再试。"
		if message.Text != "" {
			notice = "\n" + notice
		}
		if utf8.RuneCountInString(message.Text+notice) <= 3500 {
			message.Text += notice
		} else {
			appendAssistant(rec, notice)
		}
	}
	return nil
}

func (rec *record) applyArtifactReceipt(in Input) error {
	for _, message := range rec.Messages {
		if message.Role != intakeagent.RoleAssistant {
			continue
		}
		for index := range message.Attachments {
			file := &message.Attachments[index]
			if file.ID == "" || file.ID != in.ArtifactID || file.DeliveryState == "" {
				continue
			}
			state, anchor, err := ApplyArtifactReceipt(file.DeliveryState, file.DeliveredMessageID, in.DeliveryState, in.DeliveredMessageID)
			if err != nil {
				return store.ErrConflict
			}
			if state != file.DeliveryState {
				file.DeliveryState, file.DeliveredMessageID = state, anchor
				rec.appendDecision(DecisionRecord{Kind: decisionReceipt, Basis: in.ID, Actor: in.Actor, SourceID: file.ID, Subject: state, DeliveryID: message.ID, DeliveredMessageID: anchor})
			}
			return nil
		}
	}
	return store.ErrConflict
}

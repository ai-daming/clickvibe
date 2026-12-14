package intake

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type artifactBatch struct {
	items  []PreparedArtifact
	failed int
}

func (service *Service) prepareArtifacts(ctx context.Context, row store.IntakeRow, rec record, proposals []intakeagent.Artifact) artifactBatch {
	batch := artifactBatch{failed: len(proposals)}
	scope := MaterialScope{Owner: row.Owner}
	if row.Owner == "" && rec.Origin != nil {
		scope.Origin = *rec.Origin
	}
	for index, proposal := range proposals[:min(len(proposals), 8)] {
		var source []byte
		if proposal.SourceID != "" {
			proposal.SourceID = resolveMaterialReference(rec, proposal.SourceID)
			meta, data, err := service.ReadMaterial(ctx, scope, row.ID, proposal.SourceID)
			if err != nil {
				continue
			}
			source = data
			if meta.ID != proposal.SourceID {
				continue
			}
		}
		proposal.Description = intakeagent.SanitizeSecretsKeepLinks(proposal.Description)
		proposal.Content = intakeagent.SanitizeSecretsKeepLinks(proposal.Content)
		prepared, err := BuildArtifact(proposal, source, fmt.Sprintf("artifact:%d:%d", rec.Revision+1, index))
		if err == nil {
			batch.items = append(batch.items, prepared)
			batch.failed--
		}
	}
	return batch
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
		notice := fmt.Sprintf("\n有 %d 件附件未生成，可说明需要哪一件再试。", batch.failed)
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

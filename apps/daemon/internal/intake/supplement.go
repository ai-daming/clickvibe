package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type bufferedInput struct {
	Input  Input  `json:"input"`
	Digest string `json:"digest"`
}

func onlyBufferedInputsChanged(expected, current store.IntakeRow) bool {
	prior, err := unpack(expected)
	if err != nil || !prior.SpecEnabled || prior.WritePhase != writeIssue {
		return false
	}
	latest, err := unpack(current)
	if err != nil || len(latest.Buffered) <= len(prior.Buffered) {
		return false
	}
	latest.Buffered = latest.Buffered[:len(prior.Buffered)]
	if len(prior.Buffered) == 0 {
		latest.Buffered = nil
	}
	return reflect.DeepEqual(prior, latest)
}

func (rec *record) bufferSupplement(input Input, hash, owner string) error {
	if input.Actor == "" || rec.Origin == nil {
		return ErrInvalid
	}
	for _, item := range rec.Buffered {
		if item.Input.ID == input.ID {
			if item.Digest != hash {
				return store.ErrConflict
			}
			return nil
		}
	}
	if len(rec.Messages)+len(rec.Buffered) >= 200 || len(rec.Seen)+len(rec.Buffered) >= 512 {
		return ErrInvalid
	}
	if owner != "" {
		input.SentAt = nowMilli()
	}
	preview := *rec
	preview.Messages = append([]Message(nil), rec.Messages...)
	preview.Decisions = copyDecisions(rec.Decisions)
	for _, pending := range rec.Buffered {
		if err := preview.applyEvidence(pending.Input); err != nil {
			return err
		}
		preview.Messages = append(preview.Messages, inputMessage(pending.Input))
	}
	if err := preview.applyEvidence(input); err != nil {
		return err
	}
	rec.Buffered = append(rec.Buffered, bufferedInput{Input: input, Digest: hash})
	return nil
}

func (rec *record) settleSupplements(row *store.IntakeRow) error {
	for _, item := range rec.Buffered {
		if err := rec.applyEvidence(item.Input); err != nil {
			return err
		}
		if rec.IssueKey != "" {
			rec.appendSupplement(item.Input)
		} else if err := addDiscussionInput(rec, row, item.Input, row.Owner == ""); err != nil {
			return err
		}
		rec.Seen[item.Input.ID] = item.Digest
	}
	rec.Buffered = nil
	return nil
}

func (rec *record) appendSupplement(input Input) {
	rec.Revision++
	rec.SpecRevision++
	rec.Messages = append(rec.Messages, inputMessage(input))
	rec.markMaterialVersions(input)
	rec.clearOffer()
	rec.SpecStatus, rec.SpecQuestion, rec.SpecSummary = store.SpecPending, "", "已收到补充，等待核对。"
}

func (service *Service) routeSupplement(ctx context.Context, tx *store.Tx, rec *record, input Input, owner string) error {
	if rec.Origin == nil || input.Actor == "" || len(rec.Messages) >= 200 {
		return ErrInvalid
	}
	job, err := tx.TaskSpec(rec.IssueKey)
	if err != nil {
		return err
	}
	if job.IntakeID != rec.ID {
		return store.ErrConflict
	}
	if owner != "" {
		input.SentAt = nowMilli()
	}
	if input.Kind == "approve_issue_edit" {
		if job.Status != store.SpecQuestion || rec.IssueEdit == nil || rec.IssueEdit.Authorization != "" || input.Actor != rec.Origin.Requester || input.Revision != rec.Revision || (owner == "" && (!rec.followsDelivery(input) || !confirmsCurrentPrompt(rec, input))) {
			return store.ErrConflict
		}
		rec.IssueEdit.Authorization = input.ID
		rec.recordDecision(decisionAuthorization, "issue_edit", rec.SpecRevision, input.ID, input.Actor)
		rec.SpecRevision++
		rec.Revision++
		rec.SpecStatus = store.SpecPending
		rec.clearOffer()
	} else {
		if err := rec.applyEvidence(input); err != nil {
			return err
		}
		if rec.IssueEdit != nil && !rec.IssueEdit.Dispatched {
			rec.IssueEdit = nil
		}
		rec.appendSupplement(input)
	}
	task, err := tx.TaskForSpec(rec.IssueKey)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if task.State == store.Merged || task.State == store.Cancelled {
		return store.ErrConflict
	}
	if job.Status == store.SpecAdmitted {
		if input.Actor != rec.Origin.Requester {
			return store.ErrConflict
		}
		var text strings.Builder
		fmt.Fprintf(&text, "%s", input.Text)
		for _, attachment := range input.Attachments {
			fmt.Fprintf(&text, "\n补充材料：%s（原会话消息 %s）", attachment.Name, input.ID)
		}
		payload, err := json.Marshal(map[string]string{"text": text.String()})
		if err != nil {
			return err
		}
		if service.ApplyTaskAction == nil {
			return store.ErrConflict
		}
		if _, err = service.ApplyTaskAction(ctx, tx, task.ID, "reply", rec.Origin.Connector, payload); err != nil {
			return err
		}
		rec.SpecStatus, rec.SpecSummary = store.SpecAdmitted, "已交给当前实施任务。"
		return nil
	}
	return tx.BindSpec(rec.IssueKey, rec.ID, rec.SpecRevision, rec.CreateOnly)
}

func (service *Service) specView(ctx context.Context, rec record) (Session, error) {
	view := rec.snapshot().Session
	if !rec.SpecEnabled || rec.IssueKey == "" {
		return view, nil
	}
	job, err := service.DB.ReadSpec(ctx, rec.IssueKey)
	if err != nil {
		return Session{}, err
	}
	if job.IntakeID != rec.ID {
		return Session{}, store.ErrNotFound
	}
	view.SpecStatus = job.Status
	if job.Status == store.SpecAdmitted {
		view.SpecSummary = "已进入实施任务。"
	}
	return view, nil
}

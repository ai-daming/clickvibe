package intake

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (s *Service) runLinkedDiscussion(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record) error {
	b, err := s.DB.ReadIssueBinding(ctx, r.IssueKey)
	if err != nil {
		return err
	}
	if b.IntakeID != r.ID {
		return store.ErrConflict
	}

	var answer discussionAnswer
	if !b.Admitted {
		err = func() error {
			repo, err := s.Resolve(ctx, r.Repo)
			if err != nil {
				return err
			}
			req, cleanup, err := s.prepareModelRequest(ctx, o, row, r, repo, nil)
			if err != nil {
				return err
			}
			defer cleanup()
			req.Actions = nil
			req.RecordEvidence = append(req.RecordEvidence, "当前已绑定 "+r.IssueKey+"。仅回答补充问题，原任务将收到本次补充，不重复建单或派工。")
			answer.Result, answer.reads, err = s.discussLead(ctx, o, row, r, repo, req)
			if err != nil {
				return err
			}
			return s.prepareDiscussionArtifacts(ctx, o, &row, r, repo, req, &answer)
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, store.ErrConflict) {
			return err
		}
		if err != nil {
			answer.Reply = "补充已记录，Lead 暂时无法回复：" + github.SummarizeDiagnostic(err.Error())
		}
	}

	_, err = s.mutateTx(ctx, row, func(tx *store.Tx, row *store.IntakeRow, r *record) error {
		b, err := tx.IssueBinding(r.IssueKey)
		if err != nil {
			return err
		}
		if b.IntakeID != r.ID {
			return store.ErrConflict
		}
		if len(answer.reads) > 0 {
			if err := r.notePreparedMaterials(tx, *row, answer.reads); err != nil {
				return err
			}
		}
		row.NextAt = 0
		r.UnanalyzedInputs = 0
		if !b.Admitted {
			if answer.Reply != "" {
				offer(r, statusCompleted, answer.Reply)
			} else if len(answer.batch.items) > 0 || answer.batch.failed > 0 {
				appendAssistant(r, "")
			}
			return answer.batch.attach(tx, *row, r)
		}
		return nil
	})
	return err
}

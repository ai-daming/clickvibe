package intake

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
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

	var reply string
	var reads []intakeagent.Request
	if !b.Admitted {
		reply, reads, err = func() (string, []intakeagent.Request, error) {
			repo, err := s.Resolve(ctx, r.Repo)
			if err != nil {
				return "", nil, err
			}
			req, cleanup, err := s.prepareModelRequest(ctx, o, row, r, repo, nil)
			if err != nil {
				return "", nil, err
			}
			defer cleanup()
			req.Actions = nil
			req.RecordEvidence = append(req.RecordEvidence, "当前已绑定 "+r.IssueKey+"。仅回答补充问题，原任务将收到本次补充，不重复建单或派工。")
			result, reads, err := s.discussLead(ctx, o, row, r, repo, req)
			return result.Reply, reads, err
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			reply = "补充已记录，Lead 暂时无法回复：" + github.SummarizeDiagnostic(err.Error())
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
		if len(reads) > 0 {
			if err := r.notePreparedMaterials(tx, *row, reads); err != nil {
				return err
			}
		}
		row.NextAt = 0
		r.UnanalyzedInputs = 0
		if !b.Admitted && reply != "" {
			offer(r, statusCompleted, reply)
		}
		return nil
	})
	return err
}

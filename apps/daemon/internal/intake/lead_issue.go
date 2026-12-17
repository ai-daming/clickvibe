package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (s *Service) discussLead(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo, req intakeagent.Request) (intakeagent.Result, []intakeagent.Request, error) {
	reads := []intakeagent.Request{req}
	var mu sync.Mutex
	var candidates []intakeagent.IssueRef

	req.LoadMaterials = func(ctx context.Context, ids []string) (string, error) {
		text, read, err := s.readLeadMaterials(ctx, o, row, r, repo, ids)
		if err == nil {
			mu.Lock()
			reads = append(reads, read)
			mu.Unlock()
		}
		return text, err
	}

	if req.LoadOpenIssues != nil {
		load := req.LoadOpenIssues
		req.LoadOpenIssues = func(ctx context.Context) ([]intakeagent.IssueRef, error) {
			refs, err := load(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				candidates = nil
				return refs, err
			}
			candidates = slices.Clone(refs)
			return refs, nil
		}
	}

	res, err := intakeagent.Discuss(ctx, o.Agent, req)
	if err != nil {
		return res, reads, err
	}
	if res.Action != "direct" && res.Action != "confirm" {
		return res, reads, nil
	}
	if req.ConfirmedScope != "" && res.Draft != nil {
		res.Draft.Goal = req.ConfirmedScope
	}

	if err := intakeagent.ValidateLeadDraft(req, res); err != nil {
		return res, reads, fmt.Errorf("Lead 草稿校验失败：%w", err)
	}

	mu.Lock()
	if candidates == nil || res.IssueCandidates == nil || !slices.Equal(candidates, res.IssueCandidates) {
		mu.Unlock()
		return res, reads, errors.New("Issue 候选列表与查询结果不一致")
	}
	if res.DuplicateIssue != 0 {
		matched := false
		for _, candidate := range candidates {
			if candidate.Number == res.DuplicateIssue {
				matched = true
				break
			}
		}
		if !matched {
			mu.Unlock()
			return res, reads, fmt.Errorf("重复 Issue 编号 #%d 不在候选列表中", res.DuplicateIssue)
		}
	}
	mu.Unlock()

	return res, reads, nil
}

func (s *Service) prepareAuthorizedDraft(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo) (store.IntakeRow, error) {
	const phase = "Lead 建单（尚未创建 Issue，可从本步继续）"
	req, cleanup, err := s.prepareModelRequest(ctx, o, row, r, repo, nil)
	if err != nil {
		return row, s.failRead(ctx, row, phase, err, false)
	}
	defer cleanup()
	row, err = s.beginRun(ctx, row, runPhaseClarify, o)
	if err != nil {
		return row, err
	}
	obs := newRunObserver()
	req.Actions = []string{"confirm"}
	req.Observe = obs.receive
	res, reads, err := s.discussLead(ctx, o, row, r, repo, req)
	create := res.Action == "confirm"
	if err == nil && ((create && (res.DecisionMessageID != r.ApprovedID || res.CreateOnly)) || (!create && (res.Action != "" || (res.Reply == "" && len(res.Artifacts) == 0) || res.Draft != nil))) {
		err = errors.New("Lead 未提交有效的建单草稿")
	}
	row = s.finishRun(ctx, row, obs, err)
	if err != nil {
		return row, s.failRead(ctx, row, phase, err, intakeagent.Retryable(err) || github.RetryableIntakeRead(err))
	}
	answer := discussionAnswer{Result: res, reads: reads}
	if !create {
		if err := s.prepareDiscussionArtifacts(ctx, o, &row, r, repo, req, &answer); err != nil {
			return row, err
		}
	}
	return s.mutateTx(ctx, row, func(tx *store.Tx, row *store.IntakeRow, r *record) error {
		if !r.validApproval() || r.Pending != pendingSummary {
			return store.ErrConflict
		}
		if err := r.notePreparedMaterials(tx, *row, answer.reads); err != nil {
			return err
		}
		r.rememberNativeLead(answer.NativeLead, repo, o)
		if create {
			saveLeadDraft(row, r, res)
			return nil
		}
		row.NextAt = 0
		r.Status, r.Error, r.Pending = statusCollecting, "", ""
		clearApproval(r)
		if answer.Intent == intakeagent.IntentAlreadySatisfied {
			offerPreflight(r, answer.Result)
		} else {
			appendAssistant(r, intakeagent.PlainReply(answer.Reply))
		}
		return answer.batch.attach(tx, *row, r)
	})
}

func saveLeadDraft(row *store.IntakeRow, r *record, res intakeagent.Result) {
	r.LeadDraft = res.Draft
	if res.DuplicateIssue == 0 || r.DuplicateChoice == intakeagent.DupChoiceNew {
		return
	}
	for _, candidate := range res.IssueCandidates {
		if candidate.Number != res.DuplicateIssue {
			continue
		}
		clearApproval(r)
		r.LeadDraft = res.Draft
		r.DuplicateNumber = candidate.Number
		r.Pending = ""
		r.Error = ""
		offer(r, statusAwaitingDuplicate, fmt.Sprintf("发现相似 Issue #%d（%s）。你希望沿用这条 Issue，还是另建一条？", candidate.Number, github.SummarizeDiagnostic(candidate.Title)))
		row.NextAt = 0
		return
	}
}

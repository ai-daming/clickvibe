package intake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (s *Service) executeIntake(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record) error {
	if r.Status == statusWriteUnknown {
		// The only autonomous step of an unknown create outcome is the single
		// bounded marker lookup; everything else waits for the operator.
		if !r.Writing && r.WritePhase == writeIssue && !r.LookedUp && validCreateJournal(r) {
			return s.lookupCreateOutcome(ctx, o, row, r)
		}
		return nil
	}
	repo, err := s.Resolve(ctx, r.Repo)
	if err != nil || !repo.Enabled {
		if err == nil {
			err = errors.New("目标仓库当前不可用")
		}
		return s.failRead(ctx, row, "读取仓库配置", err, errors.Is(err, context.DeadlineExceeded))
	}
	if !r.ExplicitBranch && r.Branch != repo.BaseBranch {
		return s.resetTarget(ctx, row, repo.BaseBranch)
	}
	if r.Pending == pendingDiscussion {
		return s.runDiscussion(ctx, o, row, r, repo)
	}
	if !r.validApproval() {
		return s.failRead(ctx, row, "核对建单授权", errors.New("当前范围缺少有效授权"), false)
	}
	if r.Pending == pendingReuse {
		return s.reuseIssue(ctx, o, row, r, repo)
	}
	if r.Pending != pendingSummary {
		return nil
	}
	if hasCreateJournal(r) {
		if createJournalMatchesApproval(r) {
			// An approved operation already carries its exact persisted
			// payload, bound to this very approval: resume it instead of
			// regenerating a possibly changed draft.
			return s.resumeCreate(ctx, o, row, r)
		}
		// The approval moved on (scope change and re-approval on the same
		// target): the journaled payload lost its authorizing approval, so
		// drop it and summarize the newly approved scope fresh. No POST can
		// carry the old draft.
		row, err = s.discardCreateJournal(ctx, row)
		if err != nil {
			return err
		}
		r, err = unpack(row)
		if err != nil {
			return err
		}
	}
	return s.runSummary(ctx, o, row, r, repo)
}

// discardCreateJournal drops a dispatchable payload whose originating
// approval no longer matches the session's current approval.
func (s *Service) discardCreateJournal(ctx context.Context, row store.IntakeRow) (store.IntakeRow, error) {
	return s.mutate(ctx, row, func(_ *store.IntakeRow, r *record) error {
		clearCreateJournal(r)
		return nil
	})
}

func (r record) validApproval() bool {
	if r.Origin == nil || r.ApprovedID == "" || r.ApprovedRevision != r.Revision {
		return false
	}
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if m := r.Messages[i]; m.ID == r.ApprovedID {
			return m.Role == intakeagent.RoleUser && m.Actor == r.Origin.Requester
		}
	}
	return false
}

func (s *Service) resetTarget(ctx context.Context, row store.IntakeRow, branch string) error {
	_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		clearApproval(r)
		clearCreateJournal(r)
		r.Branch, r.ExplicitBranch, r.Pending = branch, false, pendingDiscussion
		r.Status, r.Error = statusProcessing, ""
		r.Preflight, r.PreflightAt = false, 0
		r.clearOffer()
		appendAssistant(r, "仓库默认分支发生变化，正在重新核对建单范围。")
		row.NextAt = nowMilli()
		return nil
	})
	return err
}

func (s *Service) runDiscussion(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo) error {
	req, cleanup, err := s.prepareModelRequest(ctx, o, row, r, repo, nil)
	if err != nil {
		return s.failRead(ctx, row, "准备需求材料", err, false)
	}
	defer cleanup()
	row, err = s.beginRun(ctx, row, runPhaseClarify, o)
	if err != nil {
		return err
	}
	obs := newRunObserver()
	req.Actions, req.CreateOnlyAllowed = discussionActions(r, row.Owner == "")
	req.Observe = obs.receive
	reads := []intakeagent.Request{req}
	result, err := intakeagent.Discuss(ctx, o.Agent, req)
	if err == nil && result.MaterialIDs != nil {
		var release func()
		req, release, err = s.prepareModelRequest(ctx, o, row, r, repo, result.MaterialIDs)
		defer release()
		if err == nil {
			req.Actions, req.CreateOnlyAllowed = discussionActions(r, row.Owner == "")
			req.Observe = obs.receive
			reads = append(reads, req)
			result, err = intakeagent.Discuss(ctx, o.Agent, req)
			if err == nil && result.MaterialIDs != nil {
				err = errors.New("补读后仍缺少结论，请指明待核对的材料")
			}
		}
	}
	row = s.finishRun(ctx, row, obs, err)
	if err != nil {
		return s.failRead(ctx, row, "需求澄清", err, intakeagent.Retryable(err))
	}
	batch := s.prepareArtifacts(ctx, row, r, result.Artifacts)
	_, err = s.mutateTx(ctx, row, func(tx *store.Tx, row *store.IntakeRow, r *record) error {
		r.Status, r.Error, r.Pending, r.Attempts = statusCollecting, "", "", 0
		row.NextAt = 0
		if err := r.notePreparedMaterials(tx, *row, reads); err != nil {
			return err
		}
		if result.Action != "" {
			return applyAgentAction(r, row, result)
		}
		switch {
		case result.Intent == intakeagent.IntentAlreadySatisfied:
			offerPreflight(r, result)
		case result.Intent == intakeagent.IntentSupplement &&
			!result.ScopeUnchanged && result.ScopeRestatement != "":
			override := ""
			if r.ExplicitBranch {
				override = r.Branch
			}
			if result.TargetBranch != nil {
				override = *result.TargetBranch
			}
			offerText := intakeagent.DiscussionOffer(override, result)
			if r.SpecEnabled && r.Origin != nil && strings.HasPrefix(r.Origin.Connector, "feishu:") {
				offerText += "\n同意后会在规格就绪时按项目策略安排实施。若只需建单、不安排实施，请直接说明。"
			}
			const overlongNote = "\n（范围说明过长，本轮未完整展示范围，也未进入建单确认；可继续补充。）"
			if utf8.RuneCountInString(offerText) > 3500 {
				appendAssistant(r, limitText(intakeagent.PlainReply(result.Reply), 3500-utf8.RuneCountInString(overlongNote))+overlongNote)
				break
			}
			if result.TargetBranch != nil {
				target := override
				if target == "" {
					target = repo.BaseBranch
				}
				if target != r.Branch {
					r.Preflight, r.PreflightAt = false, 0
				}
				r.Branch, r.ExplicitBranch = target, override != ""
			}
			r.ProposedScope = intakeagent.PlainReply(result.ScopeRestatement)
			offer(r, statusAwaitingConfirmation, offerText)
		default:
			appendAssistant(r, intakeagent.PlainReply(result.Reply))
		}
		resolveDiscussionScope(r, row, result.ScopeUnchanged)
		return batch.attach(tx, *row, r)
	})
	return err
}

func offerPreflight(r *record, result intakeagent.Result) {
	const suffix = "\n如果仍有差异，请说明具体情况。无需建单也可以直接告诉我。"
	var text strings.Builder
	text.WriteString(limitText(intakeagent.SanitizeSecretsKeepLinks(result.Reply), 1200))
	for _, item := range result.PreflightEvidence {
		line := fmt.Sprintf("\n- %s：%s", limitText(intakeagent.SanitizeSecretsKeepLinks(item.Path), 350),
			limitText(intakeagent.SanitizeSecretsKeepLinks(item.Fact), 550))
		if utf8.RuneCountInString(text.String())+utf8.RuneCountInString(line)+utf8.RuneCountInString(suffix) > 3500 {
			break
		}
		text.WriteString(line)
	}
	text.WriteString(suffix)
	clearApproval(r)
	r.Preflight, r.PreflightAt = true, 0
	offer(r, statusAwaitingPreflight, text.String())
}

func clearApproval(r *record) {
	r.ApprovedID, r.ApprovedRevision = "", 0
	r.DuplicateNumber, r.DuplicateChoice = 0, ""
	r.Attempts = 0
}

func appendAssistant(r *record, text string) string {
	r.Revision++
	id := fmt.Sprintf("assistant:%d", r.Revision)
	text = limitText(strings.TrimSpace(intakeagent.SanitizeSecretsKeepLinks(text)), 3500)
	r.Messages = append(r.Messages, Message{ID: id, Role: intakeagent.RoleAssistant, Text: text, SentAt: nowMilli()})
	return id
}

func limitText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func offer(r *record, status, text string) {
	r.Status, r.DeliveredAt = status, 0
	r.DeliveryID = appendAssistant(r, text)
	r.OfferAt = nowMilli()
}

func (s *Service) runSummary(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo) error {
	req, cleanup, err := s.prepareModelRequest(ctx, o, row, r, repo, nil)
	if err != nil {
		return s.failRead(ctx, row, "准备建单材料", err, false)
	}
	defer cleanup()
	duplicateNumber := r.DuplicateNumber
	if r.DuplicateChoice == intakeagent.DupChoiceNew {
		duplicateNumber = 0
	}
	row, err = s.beginRun(ctx, row, runPhaseSummary, o)
	if err != nil {
		return err
	}
	obs := newRunObserver()
	req.Observe = obs.receive
	result, err := intakeagent.Summarize(ctx, o.Agent, req, r.ApprovedID, r.DuplicateChoice, duplicateNumber)
	if err == nil && result.MaterialIDs != nil {
		var release func()
		req, release, err = s.prepareModelRequest(ctx, o, row, r, repo, result.MaterialIDs)
		defer release()
		if err == nil {
			req.Observe = obs.receive
			result, err = intakeagent.Summarize(ctx, o.Agent, req, r.ApprovedID, r.DuplicateChoice, duplicateNumber)
		}
	}
	row = s.finishRun(ctx, row, obs, err)
	if err != nil {
		return s.failRead(ctx, row, "建单摘要（尚未创建 Issue，可从本步继续）", err, intakeagent.Retryable(err))
	}
	if result.Intent != intakeagent.IntentComplete || result.Draft == nil {
		if (result.Intent != intakeagent.IntentUnclear || strings.TrimSpace(result.Reply) == "") &&
			result.Intent != intakeagent.IntentAlreadySatisfied {
			return s.failRead(ctx, row, "建单摘要（尚未创建 Issue，可从本步继续）",
				errors.New("建单摘要结果不完整"), false)
		}
		_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
			row.NextAt = 0
			r.Status, r.Error, r.Pending = statusCollecting, "", ""
			clearApproval(r)
			if result.Intent == intakeagent.IntentAlreadySatisfied {
				offerPreflight(r, result)
			} else {
				appendAssistant(r, result.Reply)
			}
			return nil
		})
		return err
	}
	if r.DuplicateChoice != intakeagent.DupChoiceNew {
		blocked, updated, err := s.checkDuplicate(ctx, o, row, repo, result.Draft)
		if blocked || err != nil {
			return err
		}
		row = updated
	}
	var override string
	if r.ExplicitBranch && r.Branch != repo.BaseBranch {
		override = r.Branch
	}
	files, release, err := s.preparePublication(ctx, o, row, r, repo, r.PublishMaterialIDs)
	if err != nil {
		return s.failRead(ctx, row, "核对获准发布的图片", err, false)
	}
	defer release()
	return s.createIssue(ctx, o, row, r, repo, result.Draft.Title, intakeagent.BuildIssueBody(result.Draft, override), files)
}

func intakeCandidates(ctx context.Context, client IssueClient, repo config.Repo) ([]intakeagent.IssueRef, error) {
	issues, err := client.ListIntakeIssues(ctx, repo)
	if err != nil {
		return nil, err
	}
	candidates := make([]intakeagent.IssueRef, 0, len(issues))
	for _, ref := range issues {
		candidates = append(candidates, intakeagent.IssueRef{Number: ref.Number, Title: ref.Title, URL: ref.URL, Body: ref.Body, State: ref.State})
	}
	return candidates, nil
}

func (s *Service) checkDuplicate(ctx context.Context, o WorkerOptions, row store.IntakeRow, repo config.Repo, draft *intakeagent.Draft) (bool, store.IntakeRow, error) {
	candidates, err := intakeCandidates(ctx, o.GitHub, repo)
	if err != nil {
		return true, row, s.failRead(ctx, row, "查找相似 Issue", err, github.RetryableIntakeRead(err))
	}
	if len(candidates) == 0 {
		return false, row, nil
	}
	row, err = s.beginRun(ctx, row, runPhaseDedupe, o)
	if err != nil {
		return true, row, err
	}
	obs := newRunObserver()
	result, err := o.Agent.Dedupe(ctx, intakeagent.DedupeRequest{Repo: repo.Repo, Draft: *draft, Candidates: candidates, Observe: obs.receive})
	row = s.finishRun(ctx, row, obs, err)
	if err != nil {
		return true, row, s.failRead(ctx, row, "核对相似 Issue", err, intakeagent.Retryable(err))
	}
	if result.DuplicateIssue == 0 {
		return false, row, nil
	}
	for _, candidate := range candidates {
		if candidate.Number == result.DuplicateIssue {
			_, err := s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
				clearApproval(r)
				r.DuplicateNumber, r.Pending, r.Error = candidate.Number, "", ""
				offer(r, statusAwaitingDuplicate, fmt.Sprintf("发现相似 Issue #%d（%s）。你希望沿用这条 Issue，还是另建一条？", candidate.Number, github.SummarizeDiagnostic(candidate.Title)))
				row.NextAt = 0
				return nil
			})
			return true, row, err
		}
	}
	return true, row, s.failRead(ctx, row, "核对相似 Issue", errors.New("模型给出的候选 Issue 不在查询结果中"), false)
}

func (s *Service) reuseIssue(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo) error {
	issue, err := o.GitHub.GetIntakeIssue(ctx, repo, r.DuplicateNumber)
	if err != nil {
		return s.failRead(ctx, row, "读取沿用的 Issue", err, github.RetryableIntakeRead(err))
	}
	if issue.Number != r.DuplicateNumber || !strings.EqualFold(issue.State, "open") {
		return s.failRead(ctx, row, "读取沿用的 Issue", errors.New("目标 Issue 已无法沿用"), false)
	}
	_, err = s.mutate(ctx, row, func(row *store.IntakeRow, r *record) error {
		finishIssue(row, r, issue.Number, issue.URL)
		r.IssueReused = true
		return nil
	})
	if err == nil && o.Scan != nil && r.Origin.Connector == "web" {
		o.Scan(repo.Repo)
	}
	return err
}

func (s *Service) createIssue(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo, title, body string, files []publishFile) error {
	if !admitting(ctx, o) {
		return nil
	}
	currentRepo, err := s.Resolve(ctx, r.Repo)
	if err != nil || !currentRepo.Enabled {
		if err == nil {
			err = errors.New("目标仓库当前不可用")
		}
		return s.failRead(ctx, row, "核对建单目标", err, errors.Is(err, context.DeadlineExceeded))
	}
	if !r.ExplicitBranch && currentRepo.BaseBranch != r.Branch {
		return s.resetTarget(ctx, row, currentRepo.BaseBranch)
	}
	if len(renderAttachments(body, files, r.Assets))+createPayloadOverhead > issueBodyLimit {
		return s.failRead(ctx, row, "建单摘要", errors.New("Issue 正文超过长度限制，请精简需求或附件说明"), false)
	}
	row, ready, err := s.publishAttachments(ctx, o, row, r, currentRepo, files)
	if err != nil || !ready {
		return err
	}
	r, err = unpack(row)
	if err != nil {
		return err
	}
	body = renderAttachments(body, files, r.Assets)
	return s.beginCreate(ctx, o, row, r, currentRepo, title, body)
}

func setWriteUnknown(row *store.IntakeRow, r *record, err error) {
	r.Status, r.Pending, r.Writing, r.Actions = statusWriteUnknown, "", false, nil
	r.Error = "创建 Issue 结果待核对，请联系管理员"
	if r.WritePhase == writeAttachment {
		r.Error = "附件上传结果待核对，Issue 尚未创建，请联系管理员"
	}
	if err != nil {
		r.Error += "（" + github.SummarizeDiagnostic(err.Error()) + "）"
	}
	row.NextAt = 0
	// A trustworthy create journal grounds exactly one bounded automated
	// reconciliation read; anything else waits for the operator.
	if r.WritePhase == writeIssue && !r.LookedUp && validCreateJournal(*r) {
		row.NextAt = nowMilli() + createLookupDelay.Milliseconds()
	}
}

func finishIssue(row *store.IntakeRow, r *record, number int, url string) {
	r.IssueKey, r.IssueURL = fmt.Sprintf("%s#%d", r.Repo, number), url
	r.Status, r.Error, r.Pending, r.Writing = statusCompleted, "", "", false
	r.WritePhase, r.UploadKey = "", ""
	r.DeliveryID, r.DeliveredAt, r.OfferAt = "", 0, 0
	clearCreateJournal(r)
	row.NextAt = 0
}

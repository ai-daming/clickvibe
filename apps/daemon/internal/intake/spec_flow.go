package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type specHost interface {
	GetIssue(context.Context, config.Repo, string) (issue.Issue, error)
	Comments(context.Context, config.Repo, int) ([]codehost.Comment, error)
	GetBranchSHA(context.Context, config.Repo, string) (string, bool, error)
	UpdateIssueBody(context.Context, config.Repo, int, string) error
}

var _ specHost = (*github.Client)(nil)

type specSnapshot struct {
	issue    issue.Issue
	base     string
	comments []string
}

func (service *Service) runSpec(ctx context.Context, options WorkerOptions) {
	analyzer, ok := options.Agent.(intakeagent.SpecAnalyzer)
	host, available := options.GitHub.(specHost)
	if !ok || !available || !admitting(ctx, options) {
		return
	}
	names, err := service.DB.PendingSpecRepos(ctx)
	if err != nil {
		logSpecError(err)
		return
	}
	for _, name := range names {
		repo, err := service.Resolve(ctx, name)
		if err != nil {
			logSpecError(err)
			continue
		}
		if !repo.Enabled || !repo.RequireSpec {
			continue
		}
		job, claimed, err := service.DB.ClaimSpec(ctx, name)
		if err != nil {
			logSpecError(err)
			return
		}
		if !claimed {
			continue
		}
		if err := service.analyzeSpec(ctx, options, host, analyzer, repo, job); err != nil {
			if !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
				logSpecError(err)
			}
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := service.DB.ReleaseSpec(settle, job); err != nil {
				logSpecError(err)
			}
			cancel()
		}
		return
	}
}

func logSpecError(err error) {
	slog.Warn("规格分析", "cause", github.SummarizeDiagnostic(err.Error()))
}

func readSpecSnapshot(ctx context.Context, host specHost, repo config.Repo, task store.Task) (specSnapshot, error) {
	readCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	current, err := host.GetIssue(readCtx, repo, task.IssueKey)
	if err != nil {
		return specSnapshot{}, fmt.Errorf("读取 Issue：%w", err)
	}
	if current.IsPullRequest || !strings.EqualFold(current.Repo, repo.Repo) || current.Number != task.IssueNumber || current.State != "open" || !discovery.Admits(repo, current) {
		return specSnapshot{}, errors.New("Issue 已关闭、身份不匹配或不满足项目准入条件")
	}
	declared, diagnostic := issue.ParseBaseBranch(current.Body)
	if task.BaseBranchError != "" || diagnostic != "" || declared != task.BaseBranch {
		return specSnapshot{}, errors.New("目标分支声明无效或已改变，请核对任务分支")
	}
	base, found, err := host.GetBranchSHA(readCtx, repo, repo.BaseBranch)
	if err != nil {
		return specSnapshot{}, fmt.Errorf("读取目标基线：%w", err)
	}
	if !found || base == "" {
		return specSnapshot{}, errors.New("找不到目标分支，请核对仓库与分支")
	}
	comments, err := host.Comments(readCtx, repo, task.IssueNumber)
	if err != nil {
		return specSnapshot{}, fmt.Errorf("读取 Issue 讨论：%w", err)
	}
	snapshot := specSnapshot{issue: current, base: base}
	for _, comment := range comments {
		if strings.HasSuffix(comment.Author, "[bot]") || strings.TrimSpace(comment.Body) == "" {
			continue
		}
		snapshot.comments = append(snapshot.comments, fmt.Sprintf("#%d @%s: %s", comment.ID, comment.Author, comment.Body))
	}
	return snapshot, nil
}

func (service *Service) analyzeSpec(ctx context.Context, options WorkerOptions, host specHost, analyzer intakeagent.SpecAnalyzer, repo config.Repo, job store.SpecJob) error {
	block := func(cause error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(cause, store.ErrConflict) {
			return cause
		}
		return service.finishSpec(ctx, job, store.SpecResult{Status: store.SpecBlocked, Summary: "规格核对暂停：" + github.SummarizeDiagnostic(cause.Error()) + "。请核对后补充说明继续。"}, nil, artifactBatch{})
	}
	if job.Task.BaseBranch != "" {
		repo.BaseBranch = job.Task.BaseBranch
	}
	snapshot, err := readSpecSnapshot(ctx, host, repo, job.Task)
	if err != nil {
		return block(err)
	}
	request := intakeagent.SpecRequest{Request: intakeagent.Request{Repo: repo.Repo, BaseBranch: repo.BaseBranch, GHConfigDir: repo.GHConfigDir}, IssueTitle: snapshot.issue.Title, IssueBody: snapshot.issue.Body, IssueNumber: job.Task.IssueNumber, Comments: snapshot.comments, BaseSHA: snapshot.base, PreviousSpec: job.Result.Specification, InputVersion: fmt.Sprintf("%s:%d:%d", job.Task.IssueKey, job.InputRevision, job.Generation)}
	var row store.IntakeRow
	var rec record
	if job.IntakeID != "" {
		row, err = service.DB.ReadIntake(ctx, job.IntakeID)
		if err != nil {
			return block(err)
		}
		rec, err = unpack(row)
		if err != nil {
			return block(err)
		}
		if rec.SpecRevision != job.InputRevision || !strings.EqualFold(rec.IssueKey, job.Task.IssueKey) || !strings.EqualFold(row.Repo, repo.Repo) {
			return store.ErrConflict
		}
		if rec.IssueEdit != nil && rec.IssueEdit.Authorization != "" {
			if !admitting(ctx, options) {
				return store.ErrConflict
			}
			if err := service.applySpecEdit(ctx, host, repo, job, snapshot, *rec.IssueEdit); err != nil {
				return block(err)
			}
			return service.DB.ReleaseSpec(ctx, job)
		}
		materialRequest, cleanup, err := service.prepareModelRequest(ctx, options, row, rec, repo, nil)
		if err != nil {
			return block(err)
		}
		defer cleanup()
		materialRequest.BaseBranch = repo.BaseBranch
		request.Request = materialRequest
		request.Decisions, request.Request.RecordEvidence = materialRequest.RecordEvidence, nil
		request.Materials = materialRequest.MaterialDirectory
	} else {
		request.Decisions, err = service.DB.ResolvedReplies(ctx, job.Task.ID, 64)
		if err != nil {
			return block(err)
		}
	}
	if !admitting(ctx, options) {
		return store.ErrConflict
	}
	reads := []intakeagent.Request{request.Request}
	analysis, err := analyzer.AnalyzeSpec(ctx, request)
	if err == nil && analysis.MaterialIDs != nil && job.IntakeID != "" {
		materialRequest, release, readErr := service.prepareModelRequest(ctx, options, row, rec, repo, analysis.MaterialIDs)
		if readErr != nil {
			return block(readErr)
		}
		defer release()
		materialRequest.BaseBranch = repo.BaseBranch
		request.Request = materialRequest
		request.Decisions, request.Request.RecordEvidence = materialRequest.RecordEvidence, nil
		if !admitting(ctx, options) {
			return store.ErrConflict
		}
		reads = append(reads, request.Request)
		analysis, err = analyzer.AnalyzeSpec(ctx, request)
	}
	if err != nil {
		return block(err)
	}
	if analysis.MaterialIDs != nil {
		return block(errors.New("补读后仍缺少规格结论，请指明待核对的材料"))
	}
	if analysis.Status != store.SpecBlocked && (analysis.BaseSHA != snapshot.base || analysis.InputVersion != request.InputVersion) {
		return block(errors.New("分析结果与目标基线或输入版本不匹配"))
	}
	fresh, err := readSpecSnapshot(ctx, host, repo, job.Task)
	if err != nil {
		return block(err)
	}
	if !admitting(ctx, options) || fresh.base != snapshot.base || fresh.issue.Body != snapshot.issue.Body || fresh.issue.Title != snapshot.issue.Title || !slices.Equal(fresh.comments, snapshot.comments) {
		return store.ErrConflict
	}
	var batch artifactBatch
	if job.IntakeID != "" {
		batch = service.prepareArtifacts(ctx, row, rec, analysis.Artifacts)
	}
	analysis.Artifacts = nil
	details, err := json.Marshal(analysis)
	if err != nil {
		return block(err)
	}
	result := store.SpecResult{Status: analysis.Status, Summary: analysis.Summary, Question: analysis.Question, Specification: analysis.Specification, BaseSHA: analysis.BaseSHA, IssueDigest: store.SpecIssueDigest(fresh.issue.Title, fresh.issue.Body), Details: details}
	var edit *issueEdit
	if proposal := analysis.ChangeProposal; proposal != nil {
		if result.Status != store.SpecQuestion || !validSpecChange(proposal, fresh.issue.Body) {
			return block(errors.New("无法定位待修改的唯一验收片段，请核对 Issue"))
		}
		result.Question += fmt.Sprintf("\n原文：%s\n修改为：%s\n原因：%s", proposal.Before, proposal.After, proposal.Reason)
		if utf8.RuneCountInString("规格核对："+result.Summary+"\n"+result.Question) > 3500 {
			return block(errors.New("变更说明过长，未能完整展示，未开放修改授权"))
		}
		if job.IntakeID == "" {
			result.Question += "\n请有权限的人修改原 Issue 后回复。"
		} else {
			edit = &issueEdit{Proposal: *proposal, BaseSHA: result.BaseSHA, TargetDigest: changeTargetDigest(fresh.issue.Body, proposal.Before)}
		}
	}
	return service.finishSpec(ctx, job, result, edit, batch, reads...)
}

func (service *Service) finishSpec(ctx context.Context, job store.SpecJob, result store.SpecResult, edit *issueEdit, batch artifactBatch, reads ...intakeagent.Request) error {
	return service.DB.Change(ctx, func(tx *store.Tx) error {
		if err := tx.FinishSpec(job, result); err != nil {
			return err
		}
		text := strings.TrimSpace(result.Summary + "\n" + result.Question)
		if job.IntakeID == "" {
			if result.Status == store.SpecReady {
				return nil
			}
			return tx.SetAttention(job.Task, store.NeedsInput, store.NeedsInput, "规格核对："+text, nil)
		}
		row, err := tx.Intake(job.IntakeID)
		if err != nil {
			return err
		}
		rec, err := unpack(row)
		if err != nil {
			return err
		}
		if rec.SpecRevision != job.InputRevision || !strings.EqualFold(rec.IssueKey, job.Task.IssueKey) {
			return store.ErrConflict
		}
		if err := rec.notePreparedMaterials(tx, row, reads); err != nil {
			return err
		}
		rec.SpecStatus, rec.SpecQuestion, rec.SpecSummary = result.Status, result.Question, result.Summary
		if edit != nil || rec.IssueEdit != nil && !rec.IssueEdit.Dispatched {
			rec.IssueEdit = edit
		}
		if result.Status == store.SpecReady {
			if rec.CreateOnly {
				text += "\n仅建单，未启动实施。"
			} else {
				text += "\n规格已就绪，按项目策略排队。"
			}
		}
		rec.UnanalyzedInputs = 0
		rec.clearOffer()
		offer(&rec, statusCompleted, "规格核对："+text)
		if err := batch.attach(tx, row, &rec); err != nil {
			return err
		}
		if err := pack(&row, rec); err != nil {
			return err
		}
		return tx.SaveIntake(row)
	})
}

package intake

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type issueEdit struct {
	Proposal       intakeagent.SpecChangeProposal `json:"proposal"`
	BaseSHA        string                         `json:"base_sha"`
	TargetDigest   string                         `json:"target_digest"`
	Authorization  string                         `json:"authorization,omitempty"`
	Dispatched     bool                           `json:"dispatched,omitempty"`
	ExpectedDigest string                         `json:"expected_digest,omitempty"`
}

var businessSection = regexp.MustCompile(`(?i)^#{1,6}\s+(?:goals?|non-goals?|goals?\s*(?:&|and)\s*non-goals?|acceptance criteria|目标|非目标|目标与非目标|验收标准)\s*$`)
var finishedCriterion = regexp.MustCompile(`(?im)^\s*(?:[-*+]|\d+[.)])\s+\[x\]`)

func editDigest(title, body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(title+"\x00"+body)))
}

func changeTargetDigest(body, before string) string {
	if before == "" || strings.Count(body, before) != 1 {
		return ""
	}
	offset := strings.Index(body, before)
	start := strings.LastIndex(body[:offset], "\n") + 1
	end := offset + len(before)
	rest, _, _ := strings.Cut(body[end:], "\n")
	var heading string
	for line := range strings.SplitSeq(body[:start], "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			heading = strings.TrimSpace(line)
		}
	}
	return editDigest(heading, body[start:end]+rest)
}

func validSpecChange(change *intakeagent.SpecChangeProposal, body string) bool {
	if change == nil || strings.TrimSpace(change.Before) == "" || strings.TrimSpace(change.After) == "" || change.Before == change.After || strings.Count(body, change.Before) != 1 {
		return false
	}
	offset := strings.Index(body, change.Before)
	start := strings.LastIndex(body[:offset], "\n") + 1
	section := false
	for _, line := range strings.Split(body[:start], "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			section = businessSection.MatchString(strings.TrimSpace(line))
		}
	}
	if !section || finishedCriterion.MatchString(body[start:offset+len(change.Before)]) || finishedCriterion.MatchString(body[start:offset]+change.After) {
		return false
	}
	for _, part := range []string{change.Before, change.After} {
		if intakeagent.SanitizeSecretsKeepLinks(part) != part {
			return false
		}
		for _, line := range strings.Split(part, "\n") {
			line = strings.ToLower(strings.TrimSpace(line))
			if strings.Contains(line, "<!--") || strings.HasPrefix(line, "#") || strings.Contains(line, "depends-on:") || strings.Contains(line, "base branch:") {
				return false
			}
		}
	}
	return len(body)-len(change.Before)+len(change.After) <= issueBodyLimit
}

func (service *Service) saveEditBoundary(ctx context.Context, job store.SpecJob, edit issueEdit, complete bool) error {
	return service.DB.Change(ctx, func(tx *store.Tx) error {
		active, err := tx.TaskSpec(job.Task.IssueKey)
		if err != nil {
			return err
		}
		if active.Generation != job.Generation || active.Status != store.SpecAnalyzing || active.IntakeID != job.IntakeID {
			return store.ErrConflict
		}
		row, err := tx.Intake(job.IntakeID)
		if err != nil {
			return err
		}
		rec, err := unpack(row)
		if err != nil {
			return err
		}
		if rec.SpecRevision != job.InputRevision || rec.IssueEdit == nil || rec.IssueEdit.Authorization == "" || rec.IssueEdit.Authorization != edit.Authorization || rec.IssueEdit.Proposal != edit.Proposal || !strings.EqualFold(rec.IssueKey, job.Task.IssueKey) {
			return store.ErrConflict
		}
		if complete {
			rec.IssueEdit = nil
			rec.recordDecision(decisionExternal, "issue_edit", rec.SpecRevision, edit.Authorization, rec.Origin.Requester)
			rec.SpecSummary = "已回读并核对原 Issue，正在更新规格。"
		} else {
			if rec.IssueEdit.Dispatched {
				return store.ErrConflict
			}
			rec.IssueEdit = &edit
			rec.SpecSummary = "正在核对 Issue 修改回执。"
		}
		if err := pack(&row, rec); err != nil {
			return err
		}
		return tx.SaveIntake(row)
	})
}

func (service *Service) applySpecEdit(ctx context.Context, host specHost, repo config.Repo, job store.SpecJob, snapshot specSnapshot, edit issueEdit) error {
	current := snapshot.issue
	if edit.Dispatched {
		if editDigest(current.Title, current.Body) != edit.ExpectedDigest {
			return errors.New("修改 Issue 回执未能核实，未重发，请核对原单")
		}
		return service.saveEditBoundary(ctx, job, edit, true)
	}
	if snapshot.base != edit.BaseSHA || edit.TargetDigest == "" || edit.TargetDigest != changeTargetDigest(current.Body, edit.Proposal.Before) || !validSpecChange(&edit.Proposal, current.Body) {
		return errors.New("目标基线或获准修改的段落已变化，未写入，请重新核对差异")
	}
	updated := strings.Replace(current.Body, edit.Proposal.Before, edit.Proposal.After, 1)
	edit.ExpectedDigest = editDigest(current.Title, updated)
	latest, err := host.GetIssue(ctx, repo, job.Task.IssueKey)
	if err != nil {
		return fmt.Errorf("写入前复核 Issue 失败，未发送：%w", err)
	}
	if latest.IsPullRequest || !strings.EqualFold(latest.Repo, repo.Repo) || latest.Number != current.Number || latest.State != "open" || latest.Body != current.Body || latest.Title != current.Title {
		return errors.New("写入前原 Issue 再次变化，未发送，请重新核对差异")
	}
	edit.Dispatched = true
	if err := service.saveEditBoundary(ctx, job, edit, false); err != nil {
		return err
	}
	writeErr := host.UpdateIssueBody(ctx, repo, current.Number, updated)
	confirmed, err := host.GetIssue(ctx, repo, job.Task.IssueKey)
	if err != nil {
		return fmt.Errorf("修改 Issue 回读失败，未重发：%w", err)
	}
	if !strings.EqualFold(confirmed.Repo, repo.Repo) || confirmed.Number != current.Number || confirmed.IsPullRequest || confirmed.State != "open" || editDigest(confirmed.Title, confirmed.Body) != edit.ExpectedDigest {
		if writeErr != nil {
			return fmt.Errorf("修改 Issue 结果未核实，未重发：%s", github.SummarizeDiagnostic(writeErr.Error()))
		}
		return errors.New("修改 Issue 后正文与授权版本不一致，未重发，请核对原单")
	}
	return service.saveEditBoundary(ctx, job, edit, true)
}

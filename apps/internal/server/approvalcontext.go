package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// captureApprovalContext records display facts for the same candidate the
// delivery gate judged. Optional Git reads here have no effect on authorization.
func (s *Server) captureApprovalContext(ctx context.Context, pr p.Project, x *delivery) {
	// Leave the decision write its own request context and time budget.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	a := &p.ApprovalContext{Source: "首次交付"}
	switch {
	case x.Queue != nil:
		a.Source = "合并队列重验"
	case x.Rework:
		a.Source = "重审交付"
	}
	why := s.approvalText(pr, x.ApprovalReason)
	if x.Queue != nil || x.Rework {
		a.ReapprovalReason = why
	}

	delta, err := candidateProtectedDelta(ctx, pr, x.PR.Base, x.PR.Head)
	if err != nil {
		logApprovalGitFailure("protected paths", pr, x, err)
	}
	fields := strings.Split(delta, "\x00")
	for index := 1; index < len(fields); index += 2 {
		// Raw Git paths are relative to the repository; safeGitPath redacts
		// recognizable credentials per component while preserving ordinary names.
		a.ProtectedPaths = append(a.ProtectedPaths, safeGitPath(fields[index]))
	}

	wide, policyErr := branchApprovalRequirement(pr)
	switch {
	case x.ApprovalReason == "":
		a.Reason = "人工恢复交付，当前候选等待批准"
	case policyErr != nil:
		a.Reason = why
	case pr.Manual:
		a.Reason = "项目启用了全局人工审批"
	case wide:
		a.Reason = "目标分支 " + s.approvalText(pr, pr.Base) + " 受保护，需要人工审批"
	case len(a.ProtectedPaths) > 0:
		a.Reason = "候选命中受保护路径，需要人工审批"
	default:
		a.Reason = why
	}
	if x.Rework && x.Queue == nil && wide && why != "" && policyErr == nil {
		a.ReapprovalReason = "重审候选受整份业务改动门禁约束，需重新人工审批"
	}
	if x.GatePassed {
		a.CIStatus = "passed"
	}
	a.DeliverySummary = s.approvalText(pr, x.Summary)
	conclusion := "独立审查通过"
	if x.Queue != nil {
		conclusion = "队列候选沿用的原候选审查通过"
	}
	if message := s.approvalText(pr, x.Review.Message); message != "" {
		conclusion += "。 " + message
	}
	review := []string{conclusion}
	for _, field := range []string{x.Review.Acceptance, x.Review.Evidence, x.Review.Architecture} {
		if safe := s.approvalText(pr, field); safe != "" {
			review = append(review, safe)
		}
	}
	a.ReviewSummary = strings.Join(review, "\n")

	// Bind the facts to the exact candidate so the page can notice when a
	// new candidate invalidates the evidence it is showing.
	a.Head = x.PR.Head
	a.Base = x.PR.Base
	a.Stats, a.Files, err = approvalChangeDetail(ctx, pr, x.PR)
	if err != nil {
		logApprovalGitFailure("change statistics", pr, x, err)
		// Keep every fact already verified and explain the missing detail;
		// the page falls back to Stats and the PR diff.
		a.DetailUnavailable = "无法枚举该候选的逐文件变更（" + approvalGitFailureCause(err) + "），请以变更统计和 PR 改动为准"
	}
	x.ApprovalContext = a
}

var approvalLocalPath = regexp.MustCompile("(^|[\\s\"'`(<:=（【《，：])(/[^\\s\"'`<>),;）】》，；]+)")

func (s *Server) approvalText(pr p.Project, text string) string {
	for _, root := range []string{pr.Path, s.root} {
		if root != "" {
			// Keep a leading slash so the path matcher also consumes a
			// suffix below a known root that itself contains spaces.
			text = strings.ReplaceAll(text, root, "/[本地路径]")
		}
	}
	text = approvalLocalPath.ReplaceAllString(text, "${1}[本地路径]")
	return obs.Safe(text)
}

func logApprovalGitFailure(phase string, pr p.Project, x *delivery, err error) {
	slog.Warn("approval context unavailable", "phase", phase, "project", pr.Name, "issue", x.Issue, "head", x.PR.Head, "cause", approvalGitFailureCause(err))
}

// approvalGitFailureCause classifies a Git read failure without echoing its
// stderr, which can contain repository paths and raw file names.
func approvalGitFailureCause(err error) string {
	cause := "Git read or output parse failed"
	var exit *exec.ExitError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		cause = "git diff timed out"
	case errors.Is(err, context.Canceled):
		cause = "git diff canceled"
	case errors.As(err, &exit):
		cause = fmt.Sprintf("git diff exited with status %d", exit.ExitCode())
	}
	return cause
}

// approvalChangeDetail reads the candidate's change statistics and per-file
// detail from one numstat diff, so both facts always describe the same
// Head/Base pair. A failure returns neither; callers keep prior facts and
// explain the gap.
func approvalChangeDetail(ctx context.Context, pr p.Project, candidate p.PR) (*p.ApprovalStats, []p.ApprovalFileChange, error) {
	if !validCandidateRevision(candidate.Base) || !validCandidateRevision(candidate.Head) {
		return nil, nil, errors.New("invalid approval revisions")
	}
	diff, err := git(ctx, pr.Path, nil, "diff", "--numstat", "-z", "--find-renames", "--no-ext-diff", "--no-color",
		"--no-textconv", "--no-relative", "--ignore-submodules=none", candidate.Base, candidate.Head, "--")
	if err != nil {
		return nil, nil, err
	}
	stats := &p.ApprovalStats{}
	if diff == "" {
		return stats, nil, nil
	}
	var files []p.ApprovalFileChange
	entries := strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
	for index := 0; index < len(entries); index++ {
		parts := strings.SplitN(entries[index], "\t", 3)
		if len(parts) != 3 {
			return nil, nil, errors.New("invalid git numstat record")
		}
		path := parts[2]
		if parts[2] == "" {
			// Git prefixes a rename with NUL and emits two paths. Count
			// the one rename once under its new name.
			if index+2 >= len(entries) || entries[index+1] == "" || entries[index+2] == "" {
				return nil, nil, errors.New("invalid git numstat rename")
			}
			index += 2
			path = entries[index]
		}
		stats.Files++
		change := p.ApprovalFileChange{Path: safeGitPath(path)}
		if parts[0] == "-" && parts[1] == "-" {
			// Git has no line counts for a binary file.
			change.Binary = true
			files = append(files, change)
			continue
		}
		additions, addErr := strconv.Atoi(parts[0])
		deletions, delErr := strconv.Atoi(parts[1])
		if addErr != nil || delErr != nil || additions < 0 || deletions < 0 {
			return nil, nil, errors.New("invalid git numstat counts")
		}
		change.Additions, change.Deletions = additions, deletions
		files = append(files, change)
		stats.Additions += additions
		stats.Deletions += deletions
	}
	return stats, files, nil
}

// safeGitPath redacts recognizable credentials in each path component while
// preserving ordinary Git paths, matching the protected-path display.
func safeGitPath(path string) string {
	parts := strings.Split(path, "/")
	for j, part := range parts {
		safe := obs.Safe(part)
		if strings.Contains(safe, "[redacted]") {
			parts[j] = safe
		}
	}
	return strings.Join(parts, "/")
}

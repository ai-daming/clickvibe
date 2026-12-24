package server

// Read-only delivery-rule preview for one candidate (#847). The preview
// reuses exactly the delivery gate's own judgment (approvalRequirement and
// its validators) against a verifiable candidate in the project checkout.
// It never writes configuration, never mutates the candidate, the queue or
// any approval record, and its result is a trial computation only: the
// effective rule stays whatever projectApproval reports from the same
// configuration.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// approvalPreviewView carries one candidate's trial delivery judgment. The
// mode vocabulary matches the effective-rule projection (approvalView) so
// the console can compare both without translating. Error carries a bounded,
// redacted reason whenever a mode cannot be established — an unverifiable
// candidate is never reported as automatic delivery.
type approvalPreviewView struct {
	Project           string   `json:"project"`
	TargetBranch      string   `json:"target_branch"`
	Head              string   `json:"head,omitempty"`
	Base              string   `json:"base,omitempty"`
	Mode              string   `json:"mode"`
	BranchWide        bool     `json:"branch_wide,omitempty"`
	Reason            string   `json:"reason,omitempty"`
	ProtectedPathsHit []string `json:"protected_paths_hit,omitempty"`
	Error             *string  `json:"error,omitempty"`
	// Comparison holds the hypothetical 自动 / 按规则 / 全部人工 trials for the
	// same verified candidate (#847 scenario 15). Each entry is a trial only
	// and never a saved or effective setting.
	Comparison *approvalComparisonView `json:"comparison,omitempty"`
}

// approvalTrialView is one hypothetical mode's trial outcome for the same
// candidate. An unresolvable trial carries a bounded cause and never reads
// as automatic delivery.
type approvalTrialView struct {
	Mode              string   `json:"mode"`
	BranchWide        bool     `json:"branch_wide,omitempty"`
	Reason            string   `json:"reason,omitempty"`
	ProtectedPathsHit []string `json:"protected_paths_hit,omitempty"`
	Error             *string  `json:"error,omitempty"`
}

// approvalComparisonView fixes the three-mode vocabulary of scenario 15:
// 自动 (no gate at all), 按规则 (the project's configured protections with
// manual disabled) and 全部人工 (global manual approval).
type approvalComparisonView struct {
	Auto   approvalTrialView `json:"auto"`
	Rules  approvalTrialView `json:"rules"`
	Manual approvalTrialView `json:"manual"`
}

// previewGitTimeout bounds the optional Git reads of one preview request,
// matching the approval-context capture budget.
const previewGitTimeout = 5 * time.Second

// serveApprovalPreview answers GET /api/approval/preview behind the same
// console authentication as /api/status. A candidate the delivery gate could
// not verify returns mode "unknown" with a bounded cause — never a guess.
func (s *Server) serveApprovalPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("project")
	pr, ok := s.projects[name]
	if !ok {
		http.Error(w, "unknown project", http.StatusNotFound)
		return
	}
	head, base := q.Get("head"), q.Get("base")
	if !validCandidateRevision(head) || !validCandidateRevision(base) {
		http.Error(w, "invalid candidate revision", http.StatusUnprocessableEntity)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), previewGitTimeout)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.approvalPreview(ctx, pr, head, base))
}

// approvalPreview computes the trial judgment with the delivery gate's own
// helpers. Precedence matches approvalRequirement exactly: global manual,
// protected target branch, protected paths, then automatic — a malformed
// rule or an unverifiable candidate degrades to "unknown" with the reason.
func (s *Server) approvalPreview(ctx context.Context, pr p.Project, head, base string) approvalPreviewView {
	view := approvalPreviewView{TargetBranch: pr.Base, Head: head, Base: base}
	if err := verify(ctx, pr, head, base); err != nil {
		cause := "候选无法核实（基线关系或提交读取失败）：" + approvalGitFailureCause(err)
		view := unknownPreview(view, cause)
		unknown := unknownTrial(cause)
		view.Comparison = &approvalComparisonView{Auto: unknown, Rules: unknown, Manual: unknown}
		return view
	}
	view.Comparison = approvalComparison(ctx, pr, head, base)
	wide, err := branchApprovalRequirement(pr)
	if err != nil {
		return unknownPreview(view, "保护分支规则无效："+err.Error())
	}
	switch {
	case pr.Manual:
		view.Mode = "manual"
		view.BranchWide = true
		view.Reason = "项目启用全局人工审批，所有交付都需人工批准"
		return view
	case wide:
		view.Mode = "branch"
		view.BranchWide = true
		view.Reason = "目标分支 " + pr.Base + " 命中保护分支，整份业务改动需人工批准"
		return view
	}
	if len(pr.ProtectedPaths) > 0 {
		if err := validateProtectedPaths(pr); err != nil {
			return unknownPreview(view, "保护路径规则无效："+err.Error())
		}
		hits, err := protectedPathHits(ctx, pr, base, head)
		if err != nil {
			return unknownPreview(view, "受保护路径比对失败："+approvalGitFailureCause(err))
		}
		if len(hits) > 0 {
			view.Mode = "paths"
			view.ProtectedPathsHit = hits
			view.Reason = "候选命中受保护路径，需人工批准"
			return view
		}
		view.Mode = "auto"
		view.Reason = "目标分支未命中保护分支，候选未命中受保护路径；此候选无需人工审批"
		return view
	}
	view.Mode = "auto"
	view.Reason = "项目未设置触发人工审批的规则；此候选无需人工审批"
	return view
}

// approvalComparison runs the three hypothetical modes of scenario 15
// against one already-verified candidate, using in-memory copies of the
// project configuration only — no rule is persisted or altered.
func approvalComparison(ctx context.Context, pr p.Project, head, base string) *approvalComparisonView {
	return &approvalComparisonView{
		Auto: approvalTrialView{
			Mode:   "auto",
			Reason: "假设自动（仅试算，试算中清空人工与保护规则）：此候选无需人工审批",
		},
		Rules: trialRules(ctx, pr, head, base),
		Manual: approvalTrialView{
			Mode:       "manual",
			BranchWide: true,
			Reason:     "假设全部人工（仅试算，启用全局人工审批）：所有交付都需人工批准",
		},
	}
}

// trialRules tries the 按规则 mode: manual disabled, the project's existing
// protected-branch and protected-path patterns kept as configured. With no
// configured patterns it says so explicitly and explains the resulting
// match instead of implying a protection that does not exist.
func trialRules(ctx context.Context, pr p.Project, head, base string) approvalTrialView {
	rules := pr
	rules.Manual = false
	if wide, err := branchApprovalRequirement(rules); err != nil {
		return unknownTrial("保护分支规则无效：" + err.Error())
	} else if wide {
		return approvalTrialView{
			Mode:       "branch",
			BranchWide: true,
			Reason:     "假设按规则（仅试算）：目标分支 " + pr.Base + " 命中保护分支，整份业务改动需人工批准",
		}
	}
	if len(rules.ProtectedPaths) == 0 {
		return approvalTrialView{
			Mode:   "auto",
			Reason: "假设按规则（仅试算）：项目未配置保护分支与保护路径规则，此候选不会因规则触发人工审批",
		}
	}
	if err := validateProtectedPaths(rules); err != nil {
		return unknownTrial("保护路径规则无效：" + err.Error())
	}
	hits, err := protectedPathHits(ctx, rules, base, head)
	if err != nil {
		return unknownTrial("受保护路径比对失败：" + approvalGitFailureCause(err))
	}
	if len(hits) > 0 {
		return approvalTrialView{
			Mode:              "paths",
			Reason:            "假设按规则（仅试算）：候选命中受保护路径，需人工批准",
			ProtectedPathsHit: hits,
		}
	}
	return approvalTrialView{
		Mode:   "auto",
		Reason: "假设按规则（仅试算）：目标分支未命中保护分支，候选未命中受保护路径；此候选无需人工审批",
	}
}

// protectedPathHits returns the protected paths changed between base and
// head — the same diff and matcher the delivery gate itself uses.
func protectedPathHits(ctx context.Context, pr p.Project, base, head string) ([]string, error) {
	delta, err := candidateProtectedDelta(ctx, pr, base, head)
	if err != nil {
		return nil, err
	}
	var hits []string
	fields := strings.Split(delta, "\x00")
	for index := 1; index < len(fields); index += 2 {
		hits = append(hits, safeGitPath(fields[index]))
	}
	return hits, nil
}

func unknownTrial(cause string) approvalTrialView {
	c := p.Diagnostic(cause)
	return approvalTrialView{Mode: "unknown", Error: &c}
}

func unknownPreview(view approvalPreviewView, reason string) approvalPreviewView {
	view.Mode = "unknown"
	view.Reason = ""
	cause := p.Diagnostic(reason)
	view.Error = &cause
	return view
}

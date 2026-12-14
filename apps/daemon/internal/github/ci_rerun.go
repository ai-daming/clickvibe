// GitHub Actions rerun admission, readback and one-shot write (#517).
//
// Scope: this adapter only serves related CI failure handling. Every read
// here is a pure, bounded, context-aware read; the single write below is a
// one-shot POST with no retries and no blind replay — the runner owns the
// durable one-write claim and calls CIRerunObserve after any uncertain
// outcome.
//
// Trust model: nothing candidate-authored is trusted. Workflow identity is a
// content pin (sha256 over the file at the candidate HEAD) from the trusted
// operator policy — only for pull_request events, where the merge ref carries
// the candidate's file version; step identities, marker phrases and the
// replay-safety attestation come only from that policy; free-form log text
// never arms a write — only an exact pinned runner-timeout marker on a line
// attributed to the root job's exact failed step corroborates the deadline;
// and no single HTTP status or job name authorizes anything.
package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// Evidence caps. per_page values respect GitHub's documented maximum of 100;
// anything beyond one page fails closed on the total_count cross-check.
const (
	maxCIRerunJobs   = 100
	maxCIRerunChecks = 100
	maxCIRerunRuns   = 100
)

// rerunEligibleEvent is the only run event this adapter admits. The workflow
// content pin is verifiable only for pull_request runs, where GitHub executes
// the workflow file from the merge ref — which carries the candidate's
// version. Other events execute a branch- or schedule-resolved file version
// the candidate HEAD cannot prove, so they are rejected.
const rerunEligibleEvent = "pull_request"

// rerunTeardownStepPrefix is GitHub's own convention for action post steps,
// which run during job teardown after the failure and may conclude success.
// It is used ONLY to avoid falsely rejecting a legitimate teardown; it never
// arms a write, and it never excuses a failed non-teardown step.
const rerunTeardownStepPrefix = "Post "

// CIRerunCandidate is the PR-bound candidate identity a rerun may serve.
type CIRerunCandidate struct {
	PRNumber   int
	Branch     string
	Head       string // 40-hex candidate SHA
	BaseBranch string
}

// Valid reports whether the candidate identity is well-formed. It carries no
// authorization.
func (c CIRerunCandidate) Valid() bool {
	return c.PRNumber > 0 && c.Branch != "" && c.BaseBranch != "" && ValidCandidateSHA(c.Head)
}

// CIRerunDecision is the admission decision. The zero value is fail-closed:
// only CIRerunReplaySafe arms anything.
type CIRerunDecision int

const (
	CIRerunDecisionUnset CIRerunDecision = iota // zero value: no admission
	CIRerunReplaySafe                           // exactly one preparation root, corroboration complete
	CIRerunRejected                             // permanent, never rerunnable (test failure, permissions, cancellation, side effects, mixed failures)
	CIRerunUnknown                              // evidence missing, truncated or conflicting; retrying the read may help, rerunning may not
)

func (d CIRerunDecision) String() string {
	switch d {
	case CIRerunReplaySafe:
		return "replay-safe"
	case CIRerunRejected:
		return "rejected"
	case CIRerunUnknown:
		return "unknown"
	default:
		return "unset"
	}
}

// CIRerunTarget is the admitted replay root: the exact failed run attempt and
// root job. Once admitted it is written as-is; the write never re-discovers
// or retargets an alternate job.
type CIRerunTarget struct {
	RunID        int64
	Attempt      int
	JobID        int64
	JobName      string
	WorkflowPath string
	// StepName is the exact failed preparation step's display name, kept
	// separately from the bounded Cause for safe display and log scoping.
	StepName string
	// Cause is the bounded, single-line, secret-redacted classification
	// reason shown in notifications.
	Cause string
}

// CIRerunCheck is one failed PR check identity observed on the candidate,
// exposed for runner gating. CheckSuite is the Actions check suite that owns
// the check; checks outside the audited run's suite are foreign failures.
type CIRerunCheck struct {
	Name       string
	Conclusion string
	CheckSuite int64
}

// CIRerunJobIdentity is one job of the latest attempt, exposed so the runner
// can gate on exact job IDs rather than stale names alone.
type CIRerunJobIdentity struct {
	JobID      int64
	Name       string
	Conclusion string
}

// CIRerunResult is the read-only classification output.
type CIRerunResult struct {
	Decision CIRerunDecision
	Target   CIRerunTarget
	// Checks carries the failed check identities behind the decision, for
	// runner gating and notification.
	Checks []CIRerunCheck
	// Detail is the bounded, single-line, secret-redacted explanation.
	Detail string
}

// rerunRESTRun is the Actions workflow-run object fields the adapter reads.
type rerunRESTRun struct {
	ID           int64  `json:"id"`
	RunAttempt   int    `json:"run_attempt"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HeadSHA      string `json:"head_sha"`
	HeadBranch   string `json:"head_branch"`
	Event        string `json:"event"`
	Path         string `json:"path"`
	CheckSuiteID int64  `json:"check_suite_id"`
}

type rerunStep struct {
	Name        string     `json:"name"`
	Number      int        `json:"number"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

type rerunJob struct {
	ID          int64       `json:"id"`
	Name        string      `json:"name"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion"`
	StartedAt   *time.Time  `json:"started_at"`
	CompletedAt *time.Time  `json:"completed_at"`
	Steps       []rerunStep `json:"steps"`
}

type rerunJobs struct {
	TotalCount int        `json:"total_count"`
	Jobs       []rerunJob `json:"jobs"`
}

type rerunCheckRun struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type rerunCheckRuns struct {
	TotalCount int             `json:"total_count"`
	CheckRuns  []rerunCheckRun `json:"check_runs"`
}

// rerunCombinedStatus carries legacy commit statuses, which do not appear in
// check-run results.
type rerunCombinedStatus struct {
	State    string `json:"state"`
	Statuses []struct {
		Context string `json:"context"`
		State   string `json:"state"`
	} `json:"statuses"`
}

type rerunRuns struct {
	TotalCount int `json:"total_count"`
	Runs       []struct {
		ID         int64  `json:"id"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HeadSHA    string `json:"head_sha"`
		Path       string `json:"path"`
		RunAttempt int    `json:"run_attempt"`
	} `json:"workflow_runs"`
}

type rerunPR struct {
	State string `json:"state"`
	Head  struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type rerunContent struct {
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	Path     string `json:"path"`
}

// rerunMismatchError marks a genuine identity mismatch between the live
// remote and the candidate or audited target — as opposed to a read,
// transport or decode failure, which proves nothing about identity.
type rerunMismatchError struct{ detail string }

func (e *rerunMismatchError) Error() string { return e.detail }

// CIRerunEvaluate classifies the candidate's failed Actions run read-only.
// It returns a typed decision; only CIRerunReplaySafe carries an admitted
// CIRerunTarget. All reads are pure and ride the shared bounded retry.
func (c *Client) CIRerunEvaluate(ctx context.Context, repo config.Repo, cand CIRerunCandidate) (CIRerunResult, error) {
	if !validRepo(repo.Repo) || !cand.Valid() {
		return CIRerunResult{}, errors.New("invalid rerun candidate identity")
	}
	policy := repo.CIRerun
	if policy == nil || !policy.Enabled {
		return CIRerunResult{Decision: CIRerunRejected, Detail: "repository has no enabled ci_rerun policy"}, nil
	}

	// 1. The open, non-fork PR must still match the candidate exactly.
	if _, err := c.rerunPRIdentity(ctx, repo, cand); err != nil {
		return CIRerunResult{}, err
	}

	// 2. The failed runs on this exact head AND branch.
	runs, err := c.rerunFailedRuns(ctx, repo, cand)
	if err != nil {
		return CIRerunResult{}, err
	}
	if len(runs) == 0 {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: "no failed Actions run found on the candidate branch"}, nil
	}
	if len(runs) > 1 {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: "multiple failed Actions runs on the candidate: mixed failure cannot be scoped to one root"}, nil
	}

	// 3. The authoritative run object carries the identity and check-suite
	// cross-reference the classification depends on.
	run, err := c.rerunRunDetail(ctx, repo, runs[0].ID)
	if err != nil {
		return CIRerunResult{}, err
	}
	if mismatch := rerunVerifyRunIdentity(run, runs[0], cand); mismatch != "" {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: mismatch}, nil
	}
	if run.Event != rerunEligibleEvent {
		return CIRerunResult{Decision: CIRerunRejected,
			Detail: fmt.Sprintf("run event %q is not %s: the workflow version the run executed cannot be verified from the candidate", SummarizeDiagnostic(run.Event), rerunEligibleEvent)}, nil
	}

	// 4. The pinned workflow content identity at the candidate HEAD, kept as
	// the audited workflow graph for the dependency-closure audit.
	content, err := c.rerunPinnedWorkflowContent(ctx, repo, cand, run.Path, policy)
	if err != nil {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: err.Error()}, nil
	}

	// 5. Structured job/step evidence for the failed attempt.
	jobs, err := c.rerunJobs(ctx, repo, run.ID, run.RunAttempt)
	if err != nil {
		return CIRerunResult{}, err
	}

	// 6. Failed check identities and legacy commit statuses on the HEAD.
	checks, err := c.rerunFailedChecks(ctx, repo, cand.Head)
	if err != nil {
		return CIRerunResult{}, err
	}
	legacyFailed, err := c.rerunFailedLegacyStatuses(ctx, repo, cand.Head)
	if err != nil {
		return CIRerunResult{}, err
	}

	target, decision, detail := classifyRerun(policy, run, jobs, checks, legacyFailed, content)
	checkIDs := make([]CIRerunCheck, len(checks))
	for i, ck := range checks {
		checkIDs[i] = CIRerunCheck{Name: ck.Name, Conclusion: ck.Conclusion, CheckSuite: ck.CheckSuite.ID}
	}
	if decision == CIRerunReplaySafe {
		// Positive, narrowly scoped corroboration: only an exact pinned
		// runner-timeout marker on a line attributed to the root job's exact
		// failed step arms the write. Missing, unattributed ("UNKNOWN STEP")
		// or truncated evidence fails closed.
		if corr, ok := c.rerunCorroborate(ctx, repo, target, target.StepName, policy); !ok {
			decision, detail = CIRerunUnknown, corr
		}
	}
	return CIRerunResult{Decision: decision, Target: target, Checks: checkIDs, Detail: detail}, nil
}

// rerunVerifyRunIdentity re-checks the audited run object against the list
// entry and the candidate. It verifies the repository-scoped identity: exact
// head SHA, branch, workflow path, positive attempt and completed failure.
func rerunVerifyRunIdentity(run, listed rerunRESTRun, cand CIRerunCandidate) string {
	if run.ID != listed.ID || !strings.EqualFold(run.HeadSHA, cand.Head) {
		return "audited run no longer belongs to the candidate"
	}
	if run.HeadBranch != cand.Branch {
		return fmt.Sprintf("audited run head_branch %q does not match the candidate branch", SummarizeDiagnostic(run.HeadBranch))
	}
	if run.Path != listed.Path || run.Status != "completed" || run.Conclusion != listed.Conclusion {
		return "the failed run changed between the list and detail reads"
	}
	if run.RunAttempt < 1 {
		return "audited run carries no valid attempt number"
	}
	return ""
}

// rerunPRIdentity re-reads the PR and requires an open, same-repo (non-fork)
// PR whose head ref/SHA and base ref match the candidate exactly. A genuine
// identity mismatch returns a *rerunMismatchError; read, transport and decode
// failures return ordinary errors that prove nothing about identity.
func (c *Client) rerunPRIdentity(ctx context.Context, repo config.Repo, cand CIRerunCandidate) (rerunPR, error) {
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/pulls/%d", repo.Repo, cand.PRNumber))
	if err != nil {
		return rerunPR{}, fmt.Errorf("read PR #%d for rerun admission: %w", cand.PRNumber, err)
	}
	var pr rerunPR
	if err := json.Unmarshal(out, &pr); err != nil {
		return rerunPR{}, fmt.Errorf("decode PR #%d rerun identity: %s", cand.PRNumber, SummarizeDiagnostic(err.Error()))
	}
	if !strings.EqualFold(pr.Head.SHA, cand.Head) {
		return rerunPR{}, &rerunMismatchError{detail: fmt.Sprintf("PR #%d head no longer matches the rerun candidate", cand.PRNumber)}
	}
	if pr.State != "open" || pr.Head.Ref != cand.Branch || pr.Base.Ref != cand.BaseBranch ||
		pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, repo.Repo) {
		return rerunPR{}, &rerunMismatchError{detail: fmt.Sprintf("PR #%d state, branch, base or fork origin does not match the rerun candidate", cand.PRNumber)}
	}
	return pr, nil
}

// rerunFailedRuns lists completed failure-class runs on the exact head AND
// branch. Pagination beyond one documented-cap page fails closed.
func (c *Client) rerunFailedRuns(ctx context.Context, repo config.Repo, cand CIRerunCandidate) ([]rerunRESTRun, error) {
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&branch=%s&per_page=%d", repo.Repo, cand.Head, cand.Branch, maxCIRerunRuns))
	if err != nil {
		return nil, fmt.Errorf("read candidate Actions runs: %w", err)
	}
	var payload rerunRuns
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("decode candidate Actions runs: %s", SummarizeDiagnostic(err.Error()))
	}
	if payload.TotalCount > maxCIRerunRuns || payload.TotalCount > len(payload.Runs) {
		return nil, fmt.Errorf("candidate branch has more workflow runs than the evidence cap (%d listed of %d)", len(payload.Runs), payload.TotalCount)
	}
	var failed []rerunRESTRun
	seen := make(map[int64]bool)
	for _, run := range payload.Runs {
		if run.ID <= 0 || seen[run.ID] {
			return nil, errors.New("GitHub Actions returned an invalid or duplicate run ID")
		}
		seen[run.ID] = true
		if !strings.EqualFold(run.HeadSHA, cand.Head) {
			return nil, errors.New("GitHub Actions returned a run outside the rerun candidate")
		}
		if run.Status != "completed" {
			continue
		}
		switch run.Conclusion {
		case "failure", "cancelled", "action_required", "startup_failure", "timed_out", "stale":
			failed = append(failed, rerunRESTRun{
				ID: run.ID, RunAttempt: run.RunAttempt, Status: run.Status,
				Conclusion: run.Conclusion, HeadSHA: run.HeadSHA, Path: run.Path,
			})
		}
	}
	return failed, nil
}

// rerunRunDetail reads the authoritative Actions run object.
func (c *Client) rerunRunDetail(ctx context.Context, repo config.Repo, runID int64) (rerunRESTRun, error) {
	if runID <= 0 {
		return rerunRESTRun{}, errors.New("invalid run ID for rerun evidence")
	}
	out, err := c.apiGET(ctx, repo, fmt.Sprintf("repos/%s/actions/runs/%d", repo.Repo, runID))
	if err != nil {
		return rerunRESTRun{}, fmt.Errorf("read Actions run %d: %w", runID, err)
	}
	var run rerunRESTRun
	if err := json.Unmarshal(out, &run); err != nil {
		return rerunRESTRun{}, fmt.Errorf("decode Actions run %d: %s", runID, SummarizeDiagnostic(err.Error()))
	}
	if run.ID != runID {
		return rerunRESTRun{}, &rerunMismatchError{detail: "GitHub Actions returned a run outside the rerun candidate"}
	}
	return run, nil
}

// rerunPinnedWorkflowContent fetches the workflow file content at the
// candidate HEAD, requires its sha256 to equal the operator pin for that
// path, and returns the audited bytes for the graph audit.
func (c *Client) rerunPinnedWorkflowContent(ctx context.Context, repo config.Repo, cand CIRerunCandidate, path string, policy *config.CIRerunPolicy) (string, error) {
	if path == "" {
		return "", errors.New("failed run carries no workflow path")
	}
	pin, ok := rerunPinFor(policy, path)
	if !ok {
		return "", fmt.Errorf("workflow %s is not pinned by the ci_rerun policy", path)
	}
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo.Repo, path, cand.Head))
	if err != nil {
		return "", fmt.Errorf("read pinned workflow %s: %w", path, err)
	}
	var content rerunContent
	if err := json.Unmarshal(out, &content); err != nil {
		return "", fmt.Errorf("decode pinned workflow %s: %s", path, SummarizeDiagnostic(err.Error()))
	}
	if content.Path != path || content.Encoding != "base64" {
		return "", fmt.Errorf("GitHub returned unexpected content metadata for %s", path)
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, content.Content)
	raw, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return "", fmt.Errorf("decode pinned workflow content %s: %s", path, SummarizeDiagnostic(err.Error()))
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(pin, "sha256:"+hex.EncodeToString(sum[:])) {
		return "", fmt.Errorf("workflow %s content does not match the pinned identity", path)
	}
	return string(raw), nil
}

// rerunPinFor returns the operator pin digest for the workflow path, if any.
func rerunPinFor(policy *config.CIRerunPolicy, path string) (string, bool) {
	for _, pin := range policy.WorkflowPins {
		if p, digest, ok := strings.Cut(pin, "@"); ok && p == path {
			return digest, true
		}
	}
	return "", false
}

// rerunJobs reads the structured job/step evidence of one attempt. Job IDs
// must be positive and unique; pagination beyond one documented-cap page
// fails closed.
func (c *Client) rerunJobs(ctx context.Context, repo config.Repo, runID int64, attempt int) ([]rerunJob, error) {
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/actions/runs/%d/attempts/%d/jobs?per_page=%d", repo.Repo, runID, attempt, maxCIRerunJobs))
	if err != nil {
		return nil, fmt.Errorf("read Actions jobs for run %d attempt %d: %w", runID, attempt, err)
	}
	var payload rerunJobs
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("decode Actions jobs: %s", SummarizeDiagnostic(err.Error()))
	}
	if payload.TotalCount > maxCIRerunJobs || payload.TotalCount > len(payload.Jobs) {
		return nil, fmt.Errorf("Actions run %d has more jobs than the evidence cap (%d listed of %d)", runID, len(payload.Jobs), payload.TotalCount)
	}
	seen := make(map[int64]bool)
	for _, job := range payload.Jobs {
		if job.ID <= 0 || seen[job.ID] {
			return nil, errors.New("GitHub Actions returned an invalid or duplicate job ID")
		}
		seen[job.ID] = true
	}
	return payload.Jobs, nil
}

// rerunFailedChecks reads the failed check-run identities on the HEAD.
// Conclusions that mean "did not pass" — including timed_out, cancelled,
// action_required and startup_failure — count as failures; pagination beyond
// one documented-cap page fails closed.
func (c *Client) rerunFailedChecks(ctx context.Context, repo config.Repo, head string) ([]rerunCheckRun, error) {
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=%d", repo.Repo, head, maxCIRerunChecks))
	if err != nil {
		return nil, fmt.Errorf("read check-runs for %s: %w", head, err)
	}
	var payload rerunCheckRuns
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("decode check-runs: %s", SummarizeDiagnostic(err.Error()))
	}
	if payload.TotalCount > maxCIRerunChecks || payload.TotalCount > len(payload.CheckRuns) {
		return nil, fmt.Errorf("candidate HEAD has more check-runs than the evidence cap (%d listed of %d)", len(payload.CheckRuns), payload.TotalCount)
	}
	var failed []rerunCheckRun
	for _, cr := range payload.CheckRuns {
		switch cr.Conclusion {
		case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
			failed = append(failed, cr)
		}
	}
	return failed, nil
}

// rerunFailedLegacyStatuses reads legacy commit statuses, which the
// check-runs endpoint does not surface. Any failed legacy status is
// unexplained evidence this adapter cannot attribute to the audited run.
func (c *Client) rerunFailedLegacyStatuses(ctx context.Context, repo config.Repo, head string) (string, error) {
	out, err := c.apiGET(ctx, repo, fmt.Sprintf("repos/%s/commits/%s/status", repo.Repo, head))
	if err != nil {
		return "", fmt.Errorf("read legacy commit statuses for %s: %w", head, err)
	}
	var status rerunCombinedStatus
	if err := json.Unmarshal(out, &status); err != nil {
		return "", fmt.Errorf("decode legacy commit statuses: %s", SummarizeDiagnostic(err.Error()))
	}
	for _, s := range status.Statuses {
		switch s.State {
		case "failure", "error":
			return SummarizeDiagnostic(s.Context), nil
		}
	}
	return "", nil
}

// rerunWorkflowGraph is the audited dependency graph of the pinned workflow.
type rerunWorkflowGraph struct {
	// jobs lists every job key declared under jobs:.
	jobs map[string]bool
	// needs maps job name to the job names it declared as needs.
	needs map[string][]string
	// environments names jobs declaring an environment deployment.
	environments map[string]bool
}

var (
	rerunJobKeyLine  = regexp.MustCompile(`^  ([^\s#][^\s:]*):\s*$`)
	rerunNeedsInline = regexp.MustCompile(`^\s+needs:\s*\[([^\]]*)\]\s*$`)
	rerunNeedsBlock  = regexp.MustCompile(`^\s+needs:\s*$`)
	rerunNeedsItem   = regexp.MustCompile(`^\s+-\s+(\S+)\s*$`)
	rerunEnvironment = regexp.MustCompile(`^\s+environment\s*:`)
	rerunTopLevelKey = regexp.MustCompile(`^[^\s#]`)
)

// parseRerunWorkflowGraph extracts the job dependency graph and environment
// declarations from the pinned workflow bytes. The bytes are trusted (pinned
// by the operator); parsing is deliberately conservative — anything it
// cannot attribute unambiguously fails closed at the caller.
func parseRerunWorkflowGraph(content string) (*rerunWorkflowGraph, error) {
	graph := &rerunWorkflowGraph{jobs: map[string]bool{}, needs: map[string][]string{}, environments: map[string]bool{}}
	inJobs, currentJob, inNeedsBlock := false, "", false
	for _, line := range strings.Split(content, "\n") {
		if rerunTopLevelKey.MatchString(line) {
			inJobs = line == "jobs:"
			currentJob, inNeedsBlock = "", false
			continue
		}
		if !inJobs {
			continue
		}
		if m := rerunJobKeyLine.FindStringSubmatch(line); m != nil {
			currentJob, inNeedsBlock = m[1], false
			graph.jobs[currentJob] = true
			continue
		}
		if currentJob == "" {
			continue
		}
		if rerunEnvironment.MatchString(line) {
			graph.environments[currentJob] = true
			inNeedsBlock = false
			continue
		}
		if m := rerunNeedsInline.FindStringSubmatch(line); m != nil {
			for _, dep := range strings.Split(m[1], ",") {
				if dep = strings.TrimSpace(dep); dep != "" {
					graph.needs[currentJob] = append(graph.needs[currentJob], dep)
				}
			}
			inNeedsBlock = false
			continue
		}
		if rerunNeedsBlock.MatchString(line) {
			inNeedsBlock = true
			continue
		}
		if inNeedsBlock {
			if m := rerunNeedsItem.FindStringSubmatch(line); m != nil {
				graph.needs[currentJob] = append(graph.needs[currentJob], m[1])
			} else {
				inNeedsBlock = false
			}
		}
	}
	if len(graph.jobs) == 0 {
		return nil, errors.New("pinned workflow carries no parseable job graph")
	}
	return graph, nil
}

// rerunDependsOn reports whether job transitively depends on root.
func (g *rerunWorkflowGraph) rerunDependsOn(job, root string) bool {
	seen := map[string]bool{job: true}
	queue := []string{job}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range g.needs[cur] {
			if dep == root {
				return true
			}
			if !seen[dep] {
				seen[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return false
}

// rerunFailingCheckConclusions are the check-run conclusions that mean the
// check did not pass.
var rerunFailingCheckConclusions = map[string]bool{
	"failure": true, "timed_out": true, "cancelled": true,
	"action_required": true, "startup_failure": true,
}

// classifyRerun applies the multi-signal admission rule and returns the
// decision, the admitted target (replay-safe only) and a bounded detail.
// Veto order matters: cancellation and permission/secret/startup evidence
// reject the run even when a timeout pattern is also present. Replay-safe
// additionally requires the audited workflow graph: every failed aggregate
// must actually depend on the root, no job may declare an environment
// deployment, declared test steps must exist behind the root and be skipped,
// and every failed check must positively map onto the root or a dependent
// aggregate by check identity.
func classifyRerun(policy *config.CIRerunPolicy, run rerunRESTRun, jobs []rerunJob, checks []rerunCheckRun, legacyFailedContext string, content string) (CIRerunTarget, CIRerunDecision, string) {
	target := CIRerunTarget{RunID: run.ID, Attempt: run.RunAttempt, WorkflowPath: run.Path}
	reject := func(detail string) (CIRerunTarget, CIRerunDecision, string) {
		return target, CIRerunRejected, detail
	}
	unknown := func(detail string) (CIRerunTarget, CIRerunDecision, string) {
		return target, CIRerunUnknown, detail
	}

	// Permission, billing, secret and cancellation classes are permanent.
	switch run.Conclusion {
	case "failure":
	case "cancelled":
		return reject("run was cancelled: cancellation is never rerunnable")
	case "action_required", "startup_failure":
		return reject("run failed on permissions, billing or startup configuration, not transient infrastructure")
	default:
		return unknown(fmt.Sprintf("run conclusion %q carries no rerunnable evidence", SummarizeDiagnostic(run.Conclusion)))
	}

	// A legacy commit status failure is unexplained mixed evidence.
	if legacyFailedContext != "" {
		return reject(fmt.Sprintf("legacy status %q failed outside Actions checks: mixed failure", legacyFailedContext))
	}

	// Audit the pinned workflow graph before trusting any job naming.
	graph, err := parseRerunWorkflowGraph(content)
	if err != nil {
		return unknown("pinned workflow graph audit failed: " + err.Error())
	}
	if len(graph.environments) > 0 {
		names := make([]string, 0, len(graph.environments))
		for name := range graph.environments {
			names = append(names, SummarizeDiagnostic(name))
		}
		return reject(fmt.Sprintf("workflow jobs declare environment deployments (%s): replay may repeat side effects", strings.Join(names, ",")))
	}

	var root *rerunJob
	var aggregates []rerunJob
	for i := range jobs {
		job := jobs[i]
		switch job.Conclusion {
		case "success", "skipped", "neutral":
			continue
		case "failure":
			if containsExact(policy.AggregateJobs, job.Name) {
				aggregates = append(aggregates, job)
				continue
			}
			if root != nil {
				return reject("multiple failed jobs outside the allowed aggregates: mixed failure cannot be scoped to one root")
			}
			root = &jobs[i]
		case "cancelled":
			return reject("job was cancelled: cancellation is never rerunnable")
		case "action_required", "startup_failure":
			return reject(fmt.Sprintf("job %q ended as %q: permissions, billing or startup configuration is never rerunnable", SummarizeDiagnostic(job.Name), SummarizeDiagnostic(job.Conclusion)))
		default:
			return reject(fmt.Sprintf("job %q ended as %q, which the policy does not authorize", SummarizeDiagnostic(job.Name), SummarizeDiagnostic(job.Conclusion)))
		}
	}
	if root == nil {
		return unknown("no failed preparation-root job found among the run jobs")
	}
	target.JobID, target.JobName = root.ID, root.Name

	// Any cancelled step anywhere vetoes the rerun, timeout evidence or not.
	for _, job := range jobs {
		for _, step := range job.Steps {
			if step.Conclusion == "cancelled" {
				return reject(fmt.Sprintf("step %q was cancelled: cancellation is never rerunnable", SummarizeDiagnostic(step.Name)))
			}
			if step.Conclusion == "action_required" || step.Conclusion == "startup_failure" {
				return reject(fmt.Sprintf("step %q ended as %q: permissions or configuration veto the rerun", SummarizeDiagnostic(step.Name), SummarizeDiagnostic(step.Conclusion)))
			}
		}
	}

	if err := rerunVetoExecutedTestSteps(policy, jobs); err != nil {
		return reject(err.Error())
	}

	// The root must show exactly one failed step matching a declared
	// preparation identity, with the deadline met and the rest skipped or
	// teardown.
	failedStep, err := rerunRootStep(root, policy)
	if err != nil {
		return reject(err.Error())
	}
	target.StepName = failedStep.Name
	target.Cause = fmt.Sprintf("preparation step %q failed after %ds", SummarizeDiagnostic(failedStep.Name), rerunSeconds(failedStep))

	// Declared test steps must exist in this run, sit behind the root (or in
	// a dependent aggregate), and never have executed.
	if err := rerunAuditTestStepShape(graph, policy, failedStep, jobs, target.JobName); err != nil {
		return reject(err.Error())
	}

	// Every failed aggregate must actually depend on the root in the audited
	// graph; a name match alone is not evidence of dependency.
	for _, agg := range aggregates {
		if !graph.rerunDependsOn(agg.Name, target.JobName) {
			return reject(fmt.Sprintf("failed aggregate %q does not depend on the root in the pinned workflow graph", SummarizeDiagnostic(agg.Name)))
		}
	}

	// Every failed check identity must belong to this run's check suite,
	// carry a failing conclusion, and map by name onto the root or an allowed
	// aggregate; the root itself must be positively present as a failed
	// check. Unexplained foreign failures are mixed evidence.
	rootCheckSeen := false
	for _, ck := range checks {
		if !rerunFailingCheckConclusions[ck.Conclusion] {
			continue
		}
		if ck.CheckSuite.ID != run.CheckSuiteID || run.CheckSuiteID <= 0 {
			return reject(fmt.Sprintf("failed check %q belongs to another workflow's check suite: mixed failure", SummarizeDiagnostic(ck.Name)))
		}
		if ck.Name == root.Name {
			rootCheckSeen = true
			continue
		}
		mapped := false
		for _, agg := range aggregates {
			if ck.Name == agg.Name {
				mapped = true
				break
			}
		}
		if !mapped {
			return reject(fmt.Sprintf("failed check %q maps to no rerunnable root or dependent aggregate job", SummarizeDiagnostic(ck.Name)))
		}
	}
	if !rootCheckSeen {
		return unknown(fmt.Sprintf("no failed check %q on the candidate: the root's failure is not positively associated with the PR checks", SummarizeDiagnostic(root.Name)))
	}

	return target, CIRerunReplaySafe, target.Cause
}

// rerunVetoExecutedTestSteps rejects the run when any declared test step
// actually executed anywhere, whatever else the run shows: an executed test
// step is a real test failure or refutes the skipped-tests shape outright.
func rerunVetoExecutedTestSteps(policy *config.CIRerunPolicy, jobs []rerunJob) error {
	for _, job := range jobs {
		for i := range job.Steps {
			step := &job.Steps[i]
			if !containsExact(policy.TestSteps, step.Name) {
				continue
			}
			switch step.Conclusion {
			case "skipped", "neutral":
				// Never ran: the pattern requires this.
			case "failure", "success", "cancelled", "action_required", "startup_failure":
				return fmt.Errorf("declared test step %q executed as %q in job %q: not a skipped-test preparation timeout",
					SummarizeDiagnostic(step.Name), SummarizeDiagnostic(step.Conclusion), SummarizeDiagnostic(job.Name))
			default:
				return fmt.Errorf("declared test step %q carries unclassifiable conclusion %q", SummarizeDiagnostic(step.Name), SummarizeDiagnostic(step.Conclusion))
			}
		}
	}
	return nil
}

// rerunAuditTestStepShape requires the declared test steps to prove the #636
// shape: at least one declared test step exists in a job that depends on the
// root, positioned behind the root in the graph, and every occurrence sits
// behind the failed preparation step in its own job.
func rerunAuditTestStepShape(graph *rerunWorkflowGraph, policy *config.CIRerunPolicy, failedStep *rerunStep, jobs []rerunJob, rootName string) error {
	testSeen := false
	for _, job := range jobs {
		jobBehindRoot := job.Name == rootName || graph.rerunDependsOn(job.Name, rootName)
		for i := range job.Steps {
			step := &job.Steps[i]
			if !containsExact(policy.TestSteps, step.Name) {
				continue
			}
			testSeen = true
			if !jobBehindRoot {
				return fmt.Errorf("declared test step %q runs in job %q, which does not depend on the root: the run is not the audited preparation shape",
					SummarizeDiagnostic(step.Name), SummarizeDiagnostic(job.Name))
			}
			if job.Name == rootName && step.Number <= failedStep.Number {
				return fmt.Errorf("declared test step %q is not behind the failed preparation step in the root job", SummarizeDiagnostic(step.Name))
			}
		}
	}
	if !testSeen {
		return errors.New("no declared test step exists in the run: the audited shape requires tests that were behind the root and never ran")
	}
	return nil
}

// rerunRootStep validates the root job's step sequence and returns the single
// failed preparation step. Steps after the failure must be skipped, neutral
// or teardown; GitHub runs action post steps during teardown with their own
// conclusions, and a "Post "-prefixed success there is the documented
// teardown shape, not evidence of further real work.
func rerunRootStep(root *rerunJob, policy *config.CIRerunPolicy) (*rerunStep, error) {
	var failed *rerunStep
	for i := range root.Steps {
		step := &root.Steps[i]
		switch step.Conclusion {
		case "skipped", "neutral":
			// Skipped work behind the failed preparation step is the replay
			// pattern itself.
			continue
		case "success":
			if failed != nil {
				if strings.HasPrefix(step.Name, rerunTeardownStepPrefix) {
					continue // documented post-step teardown
				}
				return nil, fmt.Errorf("step %q ran after the failed preparation step: the failure pattern is not a preparation timeout", SummarizeDiagnostic(step.Name))
			}
		case "failure":
			if failed != nil {
				return nil, fmt.Errorf("multiple failed steps in the root job: not a single preparation timeout")
			}
			if !containsExact(policy.PreparationSteps, step.Name) {
				return nil, fmt.Errorf("failed step %q is not a declared preparation step", SummarizeDiagnostic(step.Name))
			}
			seconds := rerunSeconds(step)
			if seconds < policy.PrepTimeoutSeconds {
				return nil, fmt.Errorf("failed step %q failed after %ds, under the %ds preparation deadline: software failure, not environment timeout",
					SummarizeDiagnostic(step.Name), seconds, policy.PrepTimeoutSeconds)
			}
			failed = step
		case "cancelled":
			if failed == nil {
				return nil, fmt.Errorf("step %q was cancelled before any preparation failure: cancellation is never rerunnable", SummarizeDiagnostic(step.Name))
			}
		default:
			return nil, fmt.Errorf("step %q ended as %q with no rerunnable evidence", SummarizeDiagnostic(step.Name), SummarizeDiagnostic(step.Conclusion))
		}
	}
	if failed == nil {
		return nil, errors.New("the failed root job carries no failed step evidence")
	}
	return failed, nil
}

func rerunSeconds(step *rerunStep) int {
	if step.StartedAt == nil || step.CompletedAt == nil {
		return 0
	}
	return int(step.CompletedAt.Sub(*step.StartedAt) / time.Second)
}

func containsExact(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

// rerunLogLinePrefix is gh's documented failed-step log line shape: each line
// is prefixed with "<job name>\t<step name>\t" (gh source pkg/cmd/run/view/
// view.go). Lines whose step could not be associated carry the literal step
// name "UNKNOWN STEP" and prove no step provenance.
const rerunLogStepSeparator = "\t"
const rerunLogUnknownStep = "UNKNOWN STEP"

// rerunCorroborate reads the root job's bounded failed-step log and requires
// an exact operator-pinned runner-timeout marker on a line attributed to the
// root job's exact failed step. Free-form text never arms a write; a
// truncated read, or lines without step provenance, never corroborate.
func (c *Client) rerunCorroborate(ctx context.Context, repo config.Repo, target CIRerunTarget, stepName string, policy *config.CIRerunPolicy) (string, bool) {
	env := c.Environment(repo)
	out, truncated, err := c.readCIEvidenceRetried(ctx, env, maxCILog,
		"run", "view", strconv.FormatInt(target.RunID, 10), "--repo", "github.com/"+repo.Repo,
		"--job", strconv.FormatInt(target.JobID, 10), "--log-failed")
	if err != nil {
		return "failed-step corroboration read unavailable: " + err.Error(), false
	}
	if truncated {
		return "failed-step corroboration read was truncated: evidence incomplete", false
	}
	log := redactCIEvidence(string(out), env)
	attributed := false
	for _, line := range strings.Split(log, "\n") {
		job, rest, ok := strings.Cut(line, rerunLogStepSeparator)
		if !ok {
			continue
		}
		step, text, ok := strings.Cut(rest, rerunLogStepSeparator)
		if !ok || step == rerunLogUnknownStep {
			continue // no step provenance on this line
		}
		if job != target.JobName || step != stepName {
			continue // attributed to a different step: not the root's evidence
		}
		attributed = true
		for _, marker := range policy.TimeoutLogMarkers {
			if marker != "" && strings.Contains(text, marker) {
				return target.Cause + " (runner timeout marker corroborated on the failed step)", true
			}
		}
	}
	if !attributed {
		return fmt.Sprintf("no failed-step log line is attributed to step %q: gh lost step provenance, no automatic action on this evidence", SummarizeDiagnostic(stepName)), false
	}
	return "no pinned runner-timeout marker on the failed step's log lines: timeout corroboration missing", false
}

// CIRerunObserveStatus is the read-only pre-write and post-uncertainty
// readback outcome. The zero value is fail-closed.
type CIRerunObserveStatus int

const (
	CIRerunObserveUnset     CIRerunObserveStatus = iota // zero value: adopt nothing
	CIRerunCandidateChanged                             // genuine identity mismatch: the PR or audited run no longer matches
	CIRerunAttemptAdvanced                              // the audited run has a strictly greater valid attempt on the same candidate identity: read-only adoption, no write
	CIRerunStopped                                      // same attempt whose state or conclusion changed: stop, do not adopt
	CIRerunUnchanged                                    // the run still stands completed at the audited attempt and conclusion
	CIRerunObserveUnknown                               // read, transport or decode failure, or a lower/missing attempt: proves nothing
)

// CIRerunObservation is the readback the runner uses both before the POST
// and after any uncertain write outcome. It re-reads only the candidate
// identity, the audited run and the latest attempt's exact job and check
// identities — it never re-discovers an alternate target.
type CIRerunObservation struct {
	Status         CIRerunObserveStatus
	CurrentAttempt int
	// ExpectedAttempt restates the audited target attempt for comparison.
	ExpectedAttempt int
	RunStatus       string
	RunConclusion   string
	// Jobs carries the latest attempt's exact job IDs and conclusions.
	Jobs []CIRerunJobIdentity
	// Checks carries the candidate HEAD's failed check identities observed
	// during this readback.
	Checks []CIRerunCheck
	Detail string
}

// CIRerunObserve re-reads the PR identity, the audited run and the latest
// attempt's job and check evidence. A genuine identity mismatch is a typed
// outcome; read, transport and decode failures are Unknown, never treated as
// mismatch or adoption.
func (c *Client) CIRerunObserve(ctx context.Context, repo config.Repo, cand CIRerunCandidate, target CIRerunTarget) (CIRerunObservation, error) {
	if !validRepo(repo.Repo) || !cand.Valid() || target.RunID <= 0 || target.Attempt < 1 || target.JobID <= 0 {
		return CIRerunObservation{}, errors.New("invalid rerun observation identity")
	}
	obs := CIRerunObservation{ExpectedAttempt: target.Attempt}
	pr, err := c.rerunPRIdentity(ctx, repo, cand)
	if err != nil {
		var mismatch *rerunMismatchError
		if errors.As(err, &mismatch) {
			obs.Status = CIRerunCandidateChanged
			obs.Detail = err.Error()
			return obs, nil
		}
		obs.Status = CIRerunObserveUnknown
		obs.Detail = err.Error()
		return obs, nil
	}
	_ = pr
	run, err := c.rerunRunDetail(ctx, repo, target.RunID)
	if err != nil {
		var mismatch *rerunMismatchError
		if errors.As(err, &mismatch) {
			obs.Status = CIRerunCandidateChanged
			obs.Detail = err.Error()
			return obs, nil
		}
		obs.Status = CIRerunObserveUnknown
		obs.Detail = err.Error()
		return obs, nil
	}
	obs.CurrentAttempt = run.RunAttempt
	obs.RunStatus, obs.RunConclusion = run.Status, run.Conclusion
	if !strings.EqualFold(run.HeadSHA, cand.Head) || run.Path != target.WorkflowPath || run.HeadBranch != cand.Branch {
		obs.Status = CIRerunCandidateChanged
		obs.Detail = "audited run no longer belongs to the candidate"
		return obs, nil
	}
	if run.RunAttempt < 1 {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "audited run carries no valid attempt number"
		return obs, nil
	}
	switch {
	case run.RunAttempt > target.Attempt:
		obs.Status = CIRerunAttemptAdvanced
		obs.Detail = fmt.Sprintf("run advanced to attempt %d", run.RunAttempt)
	case run.RunAttempt == target.Attempt && run.Status == "completed" && run.Conclusion == "failure":
		obs.Status = CIRerunUnchanged
	default:
		// Same attempt but the state or conclusion changed (cancelled,
		// rerun-in-progress, reclassified): stop, do not adopt.
		obs.Status = CIRerunStopped
		obs.Detail = fmt.Sprintf("audited attempt %d is now %s/%s", run.RunAttempt, run.Status, run.Conclusion)
	}
	// Exact latest-attempt evidence for runner gating; a suite ID alone
	// cannot prove fresh status, so the exact job and check identities are
	// read here.
	if jobs, err := c.rerunJobs(ctx, repo, run.ID, run.RunAttempt); err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "latest-attempt job evidence unavailable: " + err.Error()
	} else {
		for _, job := range jobs {
			obs.Jobs = append(obs.Jobs, CIRerunJobIdentity{JobID: job.ID, Name: job.Name, Conclusion: job.Conclusion})
		}
	}
	if checks, err := c.rerunFailedChecks(ctx, repo, cand.Head); err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "latest check evidence unavailable: " + err.Error()
	} else {
		for _, ck := range checks {
			obs.Checks = append(obs.Checks, CIRerunCheck{Name: ck.Name, Conclusion: ck.Conclusion, CheckSuite: ck.CheckSuite.ID})
		}
	}
	return obs, nil
}

// CIRerunWriteStatus is the one-shot write outcome. The zero value is
// fail-closed: nothing was sent.
type CIRerunWriteStatus int

const (
	CIRerunWriteNotSent   CIRerunWriteStatus = iota // zero value: no write began
	CIRerunWriteStarted                             // HTTP accepted: the rerun is started
	CIRerunWriteRefused                             // proven permanent refusal with a complete, typed status (permission, stale job, …)
	CIRerunWriteConflict                            // explicit conflict: the run is already running or rerunning
	CIRerunWriteUncertain                           // the outcome is unknown: the runner must reconcile by readback
)

// CIRerunOutcome reports the single POST's result.
type CIRerunOutcome struct {
	Status CIRerunWriteStatus
	RunID  int64
	JobID  int64
	// Detail is the bounded, single-line, secret-redacted server or
	// transport cause.
	Detail string
}

// CIRerunJob performs exactly one POST against the admitted target's job
// rerun endpoint. It never reads back, never retries and never re-targets: an
// uncertain transport outcome returns CIRerunWriteUncertain and the runner
// reconciles by calling CIRerunObserve. This is not a server-side
// compare-and-swap: GitHub does not document attempt-conditional semantics
// for this endpoint, so freshness is enforced by the caller's Observe.
func (c *Client) CIRerunJob(ctx context.Context, repo config.Repo, target CIRerunTarget) (CIRerunOutcome, error) {
	if !validRepo(repo.Repo) || target.RunID <= 0 || target.JobID <= 0 || target.Attempt < 1 || target.WorkflowPath == "" {
		return CIRerunOutcome{}, errors.New("invalid rerun write target")
	}
	// Fresh policy validation at the call site: the write target's workflow
	// must still be pinned by the currently loaded, enabled policy. A stale
	// or disabled policy fails closed before any gh invocation.
	policy := repo.CIRerun
	if policy == nil || !policy.Enabled {
		return CIRerunOutcome{}, errors.New("ci_rerun policy is not enabled: write refused before any request")
	}
	if _, ok := rerunPinFor(policy, target.WorkflowPath); !ok {
		return CIRerunOutcome{}, errors.New("rerun target workflow is not pinned by the current ci_rerun policy: write refused before any request")
	}
	outcome := CIRerunOutcome{RunID: target.RunID, JobID: target.JobID}
	// Single-shot: c.api wraps the plain command budget with no retry loop,
	// so one call is exactly one POST even on transport failure.
	_, err := c.api(ctx, repo, fmt.Sprintf("repos/%s/actions/jobs/%d/rerun", repo.Repo, target.JobID), "--method", "POST")
	if err == nil {
		outcome.Status = CIRerunWriteStarted
		return outcome, nil
	}
	var cli *cliFailure
	if errors.As(err, &cli) {
		// A cancelled in-flight POST leaves the outcome unknown by definition.
		outcome.Status = CIRerunWriteUncertain
		outcome.Detail = err.Error()
		return outcome, nil
	}
	var exit *commandError
	if errors.As(err, &exit) {
		// Only a COMPLETE stderr capture classifies the server status; a
		// truncated or force-closed record proves nothing and stays uncertain.
		source, complete := exit.capture.Source()
		if !complete {
			outcome.Status = CIRerunWriteUncertain
			outcome.Detail = err.Error()
			return outcome, nil
		}
		switch {
		case strings.Contains(exit.detail, "(HTTP 409)"):
			outcome.Status = CIRerunWriteConflict
			outcome.Detail = err.Error()
		case strings.Contains(exit.detail, "(HTTP 403)"):
			outcome.Status = CIRerunWriteRefused
			outcome.Detail = "explicit permission refusal: " + err.Error()
		case strings.Contains(exit.detail, "(HTTP 404)"):
			outcome.Status = CIRerunWriteRefused
			outcome.Detail = "job is stale or missing: " + err.Error()
		case strings.Contains(exit.detail, "(HTTP 499)"), strings.Contains(exit.detail, "(HTTP 5"), isTransientCLIError(strings.Join(strings.Fields(source), " ")):
			// Server-side 5xx, connection resets and other transient or
			// status-less failures leave the outcome unknown — never a
			// refusal, never a success.
			outcome.Status = CIRerunWriteUncertain
			outcome.Detail = err.Error()
		default:
			// Any other complete, typed server status is a proven permanent
			// refusal, never a success.
			outcome.Status = CIRerunWriteRefused
			outcome.Detail = err.Error()
		}
		return outcome, nil
	}
	// No complete typed server status reached us: the outcome is unknown.
	outcome.Status = CIRerunWriteUncertain
	outcome.Detail = err.Error()
	return outcome, nil
}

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
// operator policy; step identities, marker phrases and the replay-safety
// attestation come only from that policy; free-form log text never arms a
// write — only an exact pinned runner-timeout marker inside a bounded,
// redacted failed-step read corroborates the deadline; and no single HTTP
// status or job name authorizes anything.
package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// maxCIRerunJobs and maxCIRerunChecks bound the structured evidence reads.
// More than this many jobs or completed checks on one candidate is
// unenumerable evidence and fails closed.
const (
	maxCIRerunJobs   = 64
	maxCIRerunChecks = 128
	maxCIRerunRuns   = 20
)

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

	// 2. The failed runs on this exact head+branch.
	runs, err := c.rerunFailedRuns(ctx, repo, cand)
	if err != nil {
		return CIRerunResult{}, err
	}
	if len(runs) == 0 {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: "no failed Actions run found on the candidate"}, nil
	}
	if len(runs) > 1 {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: "multiple failed Actions runs on the candidate: mixed failure cannot be scoped to one root"}, nil
	}
	// The authoritative run object carries the check-suite identity the
	// failed-check cross-check below depends on.
	run, err := c.rerunRunDetail(ctx, repo, runs[0].ID)
	if err != nil {
		return CIRerunResult{}, err
	}
	if run.Status != "completed" || run.RunAttempt != runs[0].RunAttempt || run.Path != runs[0].Path {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: "the failed run changed between the list and detail reads"}, nil
	}

	// 3. The pinned workflow content identity at the candidate HEAD.
	if err := c.rerunVerifyWorkflowPin(ctx, repo, cand, run.Path, policy); err != nil {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: err.Error()}, nil
	}

	// 4. Structured job/step evidence for the failed attempt.
	jobs, err := c.rerunJobs(ctx, repo, run.ID, run.RunAttempt)
	if err != nil {
		return CIRerunResult{}, err
	}

	// 5. Failed check identities on the candidate HEAD.
	checks, err := c.rerunFailedChecks(ctx, repo, cand.Head)
	if err != nil {
		return CIRerunResult{}, err
	}

	target, decision, detail := classifyRerun(repo, policy, run, jobs, checks)
	checkIDs := make([]CIRerunCheck, len(checks))
	for i, ck := range checks {
		checkIDs[i] = CIRerunCheck{Name: ck.Name, Conclusion: ck.Conclusion, CheckSuite: ck.CheckSuite.ID}
	}
	if decision == CIRerunReplaySafe {
		// Positive, narrowly scoped corroboration: only an exact pinned
		// runner-timeout marker inside a bounded, redacted failed-step read
		// arms the write. Missing or truncated evidence fails closed.
		if corr, ok := c.rerunCorroborate(ctx, repo, target, policy); !ok {
			decision, detail = CIRerunUnknown, corr
		}
	}
	return CIRerunResult{Decision: decision, Target: target, Checks: checkIDs, Detail: detail}, nil
}

// rerunCorroborate reads the root job's bounded failed-step log and requires
// an exact operator-pinned runner-timeout marker. Free-form log text never
// arms a write; a truncated read never corroborates.
func (c *Client) rerunCorroborate(ctx context.Context, repo config.Repo, target CIRerunTarget, policy *config.CIRerunPolicy) (string, bool) {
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
	for _, marker := range policy.TimeoutLogMarkers {
		if marker != "" && strings.Contains(log, marker) {
			return target.Cause + " (runner timeout marker corroborated)", true
		}
	}
	return "no pinned runner-timeout marker in the failed-step read: timeout corroboration missing", false
}

// rerunPRIdentity re-reads the PR and requires an open, same-repo (non-fork)
// PR whose head ref/SHA and base ref match the candidate exactly.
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
		return rerunPR{}, fmt.Errorf("PR #%d head no longer matches the rerun candidate", cand.PRNumber)
	}
	if pr.State != "open" || pr.Head.Ref != cand.Branch || pr.Base.Ref != cand.BaseBranch ||
		pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, repo.Repo) {
		return rerunPR{}, fmt.Errorf("PR #%d state, branch, base or fork origin does not match the rerun candidate", cand.PRNumber)
	}
	return pr, nil
}

// rerunFailedRuns lists completed failed runs on the exact head and branch.
func (c *Client) rerunFailedRuns(ctx context.Context, repo config.Repo, cand CIRerunCandidate) ([]rerunRESTRun, error) {
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=%d", repo.Repo, cand.Head, maxCIRerunRuns))
	if err != nil {
		return nil, fmt.Errorf("read candidate Actions runs: %w", err)
	}
	var payload rerunRuns
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("decode candidate Actions runs: %s", SummarizeDiagnostic(err.Error()))
	}
	var failed []rerunRESTRun
	for _, run := range payload.Runs {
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
	out, err := c.apiGET(ctx, repo, fmt.Sprintf("repos/%s/actions/runs/%d", repo.Repo, runID))
	if err != nil {
		return rerunRESTRun{}, fmt.Errorf("read Actions run %d: %w", runID, err)
	}
	var run rerunRESTRun
	if err := json.Unmarshal(out, &run); err != nil {
		return rerunRESTRun{}, fmt.Errorf("decode Actions run %d: %s", runID, SummarizeDiagnostic(err.Error()))
	}
	if run.ID != runID {
		return rerunRESTRun{}, errors.New("GitHub Actions returned a run outside the rerun candidate")
	}
	return run, nil
}

// rerunVerifyWorkflowPin fetches the workflow file content at the candidate
// HEAD and requires its sha256 to equal the operator pin for that path.
func (c *Client) rerunVerifyWorkflowPin(ctx context.Context, repo config.Repo, cand CIRerunCandidate, path string, policy *config.CIRerunPolicy) error {
	if path == "" {
		return errors.New("failed run carries no workflow path")
	}
	pin, ok := rerunPinFor(policy, path)
	if !ok {
		return fmt.Errorf("workflow %s is not pinned by the ci_rerun policy", path)
	}
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo.Repo, path, cand.Head))
	if err != nil {
		return fmt.Errorf("read pinned workflow %s: %w", path, err)
	}
	var content rerunContent
	if err := json.Unmarshal(out, &content); err != nil {
		return fmt.Errorf("decode pinned workflow %s: %s", path, SummarizeDiagnostic(err.Error()))
	}
	if content.Path != path || content.Encoding != "base64" {
		return fmt.Errorf("GitHub returned unexpected content metadata for %s", path)
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, content.Content)
	raw, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return fmt.Errorf("decode pinned workflow content %s: %s", path, SummarizeDiagnostic(err.Error()))
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(pin, "sha256:"+hex.EncodeToString(sum[:])) {
		return fmt.Errorf("workflow %s content does not match the pinned identity", path)
	}
	return nil
}

// rerunPinFor returns the operator pin for the workflow path, if any.
func rerunPinFor(policy *config.CIRerunPolicy, path string) (string, bool) {
	for _, pin := range policy.WorkflowPins {
		if p, digest, ok := strings.Cut(pin, "@"); ok && p == path {
			return digest, true
		}
	}
	return "", false
}

// rerunJobs reads the structured job/step evidence of one attempt.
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
	if payload.TotalCount > len(payload.Jobs) {
		return nil, fmt.Errorf("Actions run %d has more jobs than the evidence cap (%d > %d)", runID, payload.TotalCount, len(payload.Jobs))
	}
	return payload.Jobs, nil
}

// rerunFailedChecks reads the failed completed check identities on the HEAD.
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
	if payload.TotalCount > len(payload.CheckRuns) {
		return nil, fmt.Errorf("candidate HEAD has more check-runs than the evidence cap (%d > %d)", payload.TotalCount, len(payload.CheckRuns))
	}
	var failed []rerunCheckRun
	for _, cr := range payload.CheckRuns {
		if cr.Conclusion == "failure" {
			failed = append(failed, cr)
		}
	}
	return failed, nil
}

// classifyRerun applies the multi-signal admission rule and returns the
// decision, the admitted target (replay-safe only) and a bounded detail.
// Signals required for CIRerunReplaySafe:
//   - exactly one failed run, completed, at conclusion "failure";
//   - the failed check identities all live in this run's check suite and map
//     onto the root or an allowed aggregate job by check identity;
//   - exactly one failed job (the preparation root); every other job is
//     green, skipped or an explicitly allowed failed aggregate;
//   - the root's single failed step matches an operator-declared
//     preparation-step identity, ran at least prep_timeout_seconds, and the
//     rest of the root's steps were skipped/cancelled behind it;
//   - no declared test-step identity failed anywhere (real test failure);
//   - the bounded, redacted failed-step read contains an exact pinned
//     runner-timeout marker (positive corroboration; free-form text never).
//
// Permission/billing/secret, cancellation, side-effect-bearing or undeclared
// jobs, and truncated or conflicting evidence reject or fail closed.
func classifyRerun(repo config.Repo, policy *config.CIRerunPolicy, run rerunRESTRun, jobs []rerunJob, checks []rerunCheckRun) (CIRerunTarget, CIRerunDecision, string) {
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
		default:
			// action_required, timed_out, startup_failure, stale, …
			return reject(fmt.Sprintf("job %q ended as %q, which the policy does not authorize", SummarizeDiagnostic(job.Name), SummarizeDiagnostic(job.Conclusion)))
		}
	}
	if root == nil {
		return unknown("no failed preparation-root job found among the run jobs")
	}
	target.JobID, target.JobName = root.ID, root.Name

	// The root must show exactly one failed step matching a declared
	// preparation identity, with the deadline met and the rest skipped.
	failedStep, err := rerunRootStep(root, policy)
	if err != nil {
		return reject(err.Error())
	}
	target.Cause = fmt.Sprintf("preparation step %q failed after %ds", SummarizeDiagnostic(failedStep.Name), rerunSeconds(failedStep))

	// No declared test-step identity may have failed anywhere.
	for _, job := range jobs {
		for _, step := range job.Steps {
			if step.Conclusion == "failure" && containsExact(policy.TestSteps, step.Name) {
				return reject(fmt.Sprintf("step %q is a declared test step and failed: real test failure", SummarizeDiagnostic(step.Name)))
			}
		}
	}

	// Every failed check identity must belong to this run's check suite and
	// map onto the root or an allowed aggregate job by name.
	allowed := map[string]bool{root.Name: true}
	for _, agg := range aggregates {
		allowed[agg.Name] = true
	}
	for _, ck := range checks {
		if ck.CheckSuite.ID != run.CheckSuiteID {
			return reject(fmt.Sprintf("failed check %q belongs to another workflow's check suite: mixed failure", SummarizeDiagnostic(ck.Name)))
		}
		if !allowed[ck.Name] {
			return reject(fmt.Sprintf("failed check %q maps to no rerunnable root or allowed aggregate job", SummarizeDiagnostic(ck.Name)))
		}
	}

	return target, CIRerunReplaySafe, target.Cause
}

// rerunRootStep validates the root job's step sequence and returns the single
// failed preparation step.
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

// CIRerunObserveStatus is the read-only pre-write and post-uncertainty
// readback outcome. The zero value is fail-closed.
type CIRerunObserveStatus int

const (
	CIRerunObserveUnset     CIRerunObserveStatus = iota // zero value: adopt nothing
	CIRerunCandidateChanged                             // PR identity no longer matches; the candidate is dead
	CIRerunAttemptAdvanced                              // a newer attempt exists or the run left the audited failure: read-only adoption, no write
	CIRerunUnchanged                                    // the run still stands completed at the audited attempt and conclusion
	CIRerunObserveUnknown                               // readback failed or evidence incomplete
)

// CIRerunObservation is the narrow readback the runner uses both before the
// POST and after any uncertain write outcome. It re-reads only the candidate
// identity and the audited run — it never re-discovers an alternate target.
type CIRerunObservation struct {
	Status         CIRerunObserveStatus
	CurrentAttempt int
	RunStatus      string
	RunConclusion  string
	Checks         []CIRerunCheck
	Detail         string
}

// CIRerunObserve re-reads the PR identity and the audited run. A mismatched
// candidate identity is a typed outcome, not an error.
func (c *Client) CIRerunObserve(ctx context.Context, repo config.Repo, cand CIRerunCandidate, target CIRerunTarget) (CIRerunObservation, error) {
	if !validRepo(repo.Repo) || !cand.Valid() || target.RunID <= 0 || target.Attempt <= 0 {
		return CIRerunObservation{}, errors.New("invalid rerun observation identity")
	}
	obs := CIRerunObservation{}
	if _, err := c.rerunPRIdentity(ctx, repo, cand); err != nil {
		obs.Status = CIRerunCandidateChanged
		obs.Detail = err.Error()
		return obs, nil
	}
	out, err := c.apiGET(ctx, repo, fmt.Sprintf("repos/%s/actions/runs/%d", repo.Repo, target.RunID))
	if err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = err.Error()
		return obs, nil
	}
	var run rerunRESTRun
	if err := json.Unmarshal(out, &run); err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "decode audited run: " + SummarizeDiagnostic(err.Error())
		return obs, nil
	}
	obs.CurrentAttempt = run.RunAttempt
	obs.RunStatus, obs.RunConclusion = run.Status, run.Conclusion
	if !strings.EqualFold(run.HeadSHA, cand.Head) || run.Path != target.WorkflowPath {
		obs.Status = CIRerunCandidateChanged
		obs.Detail = "audited run no longer belongs to the candidate"
		return obs, nil
	}
	if run.RunAttempt != target.Attempt || run.Status != "completed" || run.Conclusion != "failure" {
		obs.Status = CIRerunAttemptAdvanced
		obs.Detail = fmt.Sprintf("run is now attempt %d (%s/%s)", run.RunAttempt, run.Status, run.Conclusion)
		return obs, nil
	}
	obs.Status = CIRerunUnchanged
	return obs, nil
}

// CIRerunWriteStatus is the one-shot write outcome. The zero value is
// fail-closed: nothing was sent.
type CIRerunWriteStatus int

const (
	CIRerunWriteNotSent   CIRerunWriteStatus = iota // zero value: no write began
	CIRerunWriteStarted                             // HTTP accepted: the rerun is started
	CIRerunWriteRefused                             // explicit server refusal with a complete, typed status (permission, stale job, …)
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

// CIRerunJob performs exactly one POST against the admitted target's job rerun
// endpoint. It never reads back, never retries and never re-targets: an
// uncertain transport outcome returns CIRerunWriteUncertain and the runner
// reconciles by calling CIRerunObserve.
func (c *Client) CIRerunJob(ctx context.Context, repo config.Repo, target CIRerunTarget) (CIRerunOutcome, error) {
	if !validRepo(repo.Repo) || target.RunID <= 0 || target.JobID <= 0 {
		return CIRerunOutcome{}, errors.New("invalid rerun write target")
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
		_, complete := exit.capture.Source()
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
		default:
			// Any other complete, typed server status is an explicit refusal,
			// never a success.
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

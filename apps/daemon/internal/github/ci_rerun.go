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
// operator policy — only for pull_request events, and only when the pinned
// content is additionally proven identical at the base branch tip and the
// base branch's workflow file is proven unchanged since the run was created:
// the run actually executed the merge-ref version, not the candidate HEAD's;
// step identities, marker phrases and the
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
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"gopkg.in/yaml.v3"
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
	// CheckRunID is the positive check-run ID; each run job binds to exactly
	// one via its check_run_url, and mismatched bindings fail closed.
	CheckRunID int64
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
	// CreatedAt dates the run: the executed pull_request workflow bytes come
	// from the merge ref at this instant, so the base branch's workflow file
	// must be provably unchanged since then for the pin to apply.
	CreatedAt *time.Time `json:"created_at"`
	// HeadRepository ties the run to the candidate repository: a fork's
	// pull_request run must never be attributed to the candidate.
	HeadRepository *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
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
	CheckRunURL string      `json:"check_run_url"`
	StartedAt   *time.Time  `json:"started_at"`
	CompletedAt *time.Time  `json:"completed_at"`
	Steps       []rerunStep `json:"steps"`
}

type rerunJobs struct {
	TotalCount int        `json:"total_count"`
	Jobs       []rerunJob `json:"jobs"`
}

type rerunCheckRun struct {
	ID         int64  `json:"id"`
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
	if mismatch := rerunVerifyRunIdentity(run, runs[0], cand, repo.Repo); mismatch != "" {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: mismatch}, nil
	}
	if run.Event != rerunEligibleEvent {
		return CIRerunResult{Decision: CIRerunRejected,
			Detail: fmt.Sprintf("run event %q is not %s: the workflow version the run executed cannot be verified from the candidate", SummarizeDiagnostic(run.Event), rerunEligibleEvent)}, nil
	}

	// 3b. The head commit must be associated with exactly the candidate PR.
	// The run and check-suite objects carry no reliable PR number (verified
	// read-only against the production repository: pull_requests is empty
	// and display_title carries none), so a same-head commit opened against
	// several PRs is ambiguous evidence.
	if err := c.rerunTieRunToPR(ctx, repo, cand); err != nil {
		return CIRerunResult{}, err
	}

	// 4. The pinned workflow content identity at the candidate HEAD, kept as
	// the audited workflow graph for the dependency-closure audit.
	content, err := c.rerunPinnedWorkflowContent(ctx, repo, cand, run.Path, policy)
	if err != nil {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: err.Error()}, nil
	}

	// 4b. The executed workflow bytes: a pull_request run executes the file
	// from the merge ref, not the candidate HEAD, so the pin at the HEAD
	// alone says nothing about what actually ran. GitHub exposes no
	// historical evidence of those bytes, so this is a conservative BOUND:
	// pinned content identical at the HEAD, the base tip and the current
	// merge resolution, with no base commit touching the path since the run
	// was created. Under stable base history the bound is exact; anything
	// ambiguous fails closed, and the residual (a rewritten base between the
	// run and admission) is disclosed, not claimed as proof.
	if err := c.rerunExecutedWorkflowEvidence(ctx, repo, cand, run.Path, run.CreatedAt, policy); err != nil {
		return CIRerunResult{Decision: CIRerunUnknown, Detail: err.Error()}, nil
	}

	// 5. Structured job/step evidence for the failed attempt.
	jobs, err := c.rerunJobs(ctx, repo, run.ID, run.RunAttempt)
	if err != nil {
		return CIRerunResult{}, err
	}

	// 6. Check-run identities bound to the attempt's jobs, and legacy commit
	// statuses on the HEAD.
	checks, err := c.rerunCheckEvidenceFor(ctx, repo, cand.Head, jobs)
	if err != nil {
		return CIRerunResult{}, err
	}
	legacyFailed, err := c.rerunFailedLegacyStatuses(ctx, repo, cand.Head)
	if err != nil {
		return CIRerunResult{}, err
	}

	target, decision, detail := classifyRerun(policy, run, jobs, checks, legacyFailed, content)
	checkIDs := rerunBoundChecks(checks)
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
func rerunVerifyRunIdentity(run, listed rerunRESTRun, cand CIRerunCandidate, repoFullName string) string {
	if run.ID != listed.ID || !strings.EqualFold(run.HeadSHA, cand.Head) {
		return "audited run no longer belongs to the candidate"
	}
	if run.HeadBranch != cand.Branch {
		return fmt.Sprintf("audited run head_branch %q does not match the candidate branch", SummarizeDiagnostic(run.HeadBranch))
	}
	if run.Path != listed.Path || run.Status != "completed" || run.Conclusion != listed.Conclusion {
		return "the failed run changed between the list and detail reads"
	}
	if run.HeadRepository == nil || !strings.EqualFold(run.HeadRepository.FullName, repoFullName) {
		name := ""
		if run.HeadRepository != nil {
			name = SummarizeDiagnostic(run.HeadRepository.FullName)
		}
		return fmt.Sprintf("audited run head repository %q is not %s: fork run provenance cannot serve the candidate", name, repoFullName)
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
		fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&branch=%s&per_page=%d", repo.Repo, url.QueryEscape(cand.Head), url.QueryEscape(cand.Branch), maxCIRerunRuns))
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
	return c.rerunPinnedContentAt(ctx, repo, path, cand.Head, policy)
}

// rerunPinnedContentAt reads the workflow file at one ref and requires its
// sha256 to equal the operator pin for that path.
func (c *Client) rerunPinnedContentAt(ctx context.Context, repo config.Repo, path, ref string, policy *config.CIRerunPolicy) (string, error) {
	if path == "" {
		return "", errors.New("failed run carries no workflow path")
	}
	pin, ok := rerunPinFor(policy, path)
	if !ok {
		return "", fmt.Errorf("workflow %s is not pinned by the ci_rerun policy", path)
	}
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo.Repo, path, url.QueryEscape(ref)))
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

// rerunCommitPull is one pull request the documented commit→pulls endpoint
// associates with a commit SHA. In practice (verified read-only against the
// production repository) workflow-run and check-suite objects carry an empty
// pull_requests array, so this is the only documented run-side metadata that
// ties a head SHA to its exact pull request.
type rerunCommitPull struct {
	Number int64 `json:"number"`
}

// rerunCommits is the commit-list payload used to prove the base branch's
// workflow file did not change after the audited run was created.
type rerunCommits struct {
	TotalCount int `json:"total_count"`
	Commits    []struct {
		SHA string `json:"sha"`
	} `json:"commits"`
}

// rerunCommit is one entry of the documented List-commits endpoint. Live
// verified: GET /repos/{o}/{r}/commits returns a BARE JSON ARRAY (including
// [] when the filters match nothing), never a total_count envelope; a null
// body or malformed array is missing evidence, never a pass.
type rerunCommit struct {
	SHA string `json:"sha"`
}

// rerunHashPinnedUse matches a full-length commit-SHA action pin
// (owner/repo@<40 lowercase or uppercase hex>): the only action reference
// whose bytes are immutable at audit time.
var rerunHashPinnedUse = regexp.MustCompile(`\A[0-9A-Za-z.-]+/[0-9A-Za-z.-]+@[0-9a-fA-F]{40}\z`)

// rerunValidatedUse reports whether a step-level uses: reference is
// hash-pinned to a full-length commit SHA. Tag and branch pins (actions/x@v4)
// are mutable and rejected; local relative references (./...) resolve to
// repository files outside the pinned workflow bytes and are rejected too.
func rerunValidatedUse(use string) bool {
	return !strings.Contains(use, "${{") && rerunHashPinnedUse.MatchString(use)
}

// rerunTieRunToPR requires the candidate head commit to be associated with
// exactly the candidate pull request, using the documented
// repos/{repo}/commits/{sha}/pulls endpoint. Zero or several associated PRs
// (the same head commit opened against different bases) is ambiguous
// identity: the audited run's merge ref — and therefore its executed bytes —
// cannot be attributed, and a genuine mismatch is typed as such.
func (c *Client) rerunTieRunToPR(ctx context.Context, repo config.Repo, cand CIRerunCandidate) error {
	out, err := c.apiGET(ctx, repo, fmt.Sprintf("repos/%s/commits/%s/pulls", repo.Repo, cand.Head))
	if err != nil {
		return fmt.Errorf("read pull requests associated with the candidate head: %w", err)
	}
	var pulls []rerunCommitPull
	if err := json.Unmarshal(out, &pulls); err != nil {
		return fmt.Errorf("decode pull requests associated with the candidate head: %s", SummarizeDiagnostic(err.Error()))
	}
	switch {
	case len(pulls) == 0:
		return &rerunMismatchError{detail: fmt.Sprintf("no pull request is associated with the candidate head %s", SummarizeDiagnostic(cand.Head))}
	case len(pulls) > 1:
		return &rerunMismatchError{detail: fmt.Sprintf("%d pull requests share the candidate head: the executed merge ref is ambiguous", len(pulls))}
	}
	if pulls[0].Number != int64(cand.PRNumber) {
		return &rerunMismatchError{detail: fmt.Sprintf("candidate head is associated with PR #%d, not #%d", pulls[0].Number, cand.PRNumber)}
	}
	return nil
}

// rerunExecutedWorkflowEvidence bounds the merge-ref gap: the executed
// pull_request workflow bytes come from refs/pull/N/merge at run time, and
// GitHub exposes NO historical evidence of those exact bytes (verified: the
// run object carries only the PR head commit; run and check-suite
// pull_requests are empty; refs/pull/N/merge via the contents API is the
// CURRENT merge resolution, not the historical one). The check below is
// therefore a conservative BOUND, not proof: pinned content identical at
// the candidate HEAD, at the current base tip and at the current merge
// resolution, plus no commit on the base branch touching the workflow path
// after the run was created. Under stable base history the bound is exact;
// a force-rewritten or concurrently mutated base between the run and
// admission can escape it, and that residual is disclosed, not denied.
func (c *Client) rerunExecutedWorkflowEvidence(ctx context.Context, repo config.Repo, cand CIRerunCandidate, path string, createdAt *time.Time, policy *config.CIRerunPolicy) error {
	if createdAt == nil || createdAt.IsZero() {
		return errors.New("audited run carries no creation timestamp: the executed merge-ref workflow version cannot be dated")
	}
	if repo.BaseBranch == "" {
		return errors.New("candidate carries no base branch: the executed merge-ref workflow version cannot be audited")
	}
	if _, err := c.rerunPinnedContentAt(ctx, repo, path, repo.BaseBranch, policy); err != nil {
		return fmt.Errorf("base-branch workflow identity: %w", err)
	}
	// The current merge resolution must also carry the pinned bytes: a base
	// rewrite or divergent merge that would have executed different bytes
	// usually shows here.
	if _, err := c.rerunPinnedContentAt(ctx, repo, path, fmt.Sprintf("refs/pull/%d/merge", cand.PRNumber), policy); err != nil {
		return fmt.Errorf("merge-ref workflow identity: %w", err)
	}
	out, err := c.apiGET(ctx, repo,
		fmt.Sprintf("repos/%s/commits?sha=%s&path=%s&since=%s&per_page=1",
			repo.Repo, url.QueryEscape(repo.BaseBranch), url.QueryEscape(path), url.QueryEscape(createdAt.UTC().Format(time.RFC3339))))
	if err != nil {
		return fmt.Errorf("read base-branch history for %s: %w", path, err)
	}
	var payload []rerunCommit
	if err := json.Unmarshal(out, &payload); err != nil {
		return fmt.Errorf("decode base-branch history for %s: %s", path, SummarizeDiagnostic(err.Error()))
	}
	if payload == nil {
		return fmt.Errorf("decode base-branch history for %s: a null body names no commit list", path)
	}
	// per_page=1 bounds the read: any returned row is a veto, the empty
	// array is the only pass.
	if len(payload) != 0 {
		return fmt.Errorf("a commit touched %s on base after the run was created: the executed merge-ref workflow version is no longer bounded by the pin", SummarizeDiagnostic(path))
	}
	return nil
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
	names := make(map[string]bool)
	for _, job := range payload.Jobs {
		if job.ID <= 0 || seen[job.ID] {
			return nil, errors.New("GitHub Actions returned an invalid or duplicate job ID")
		}
		seen[job.ID] = true
		if names[job.Name] {
			return nil, fmt.Errorf("Actions run %d has duplicate job name %q: check identity would be ambiguous", runID, SummarizeDiagnostic(job.Name))
		}
		names[job.Name] = true
	}
	return payload.Jobs, nil
}

// rerunCheckEvidence binds the candidate HEAD's check-runs to the audited
// attempt's jobs by positive check-run ID: every job carries a
// check_run_url, names are unique (enforced by rerunJobs), and any check-run
// whose ID disagrees with the binding fails closed. Checks records every
// bound check, green or not, so the runner can gate on actual latest states
// instead of assuming a green PR rollup is fresh.
type rerunCheckEvidence struct {
	// bound lists every check-run bound to a run job, any conclusion.
	bound []rerunCheckRun
	// failed lists failing check-runs, including unbound foreign ones.
	failed []rerunCheckRun
	// binding maps the (unique) job name to its check-run ID.
	binding map[string]int64
}

// rerunCheckRunID parses the positive check-run ID from a check_run_url.
func rerunCheckRunID(url string) (int64, error) {
	_, tail, ok := strings.Cut(url, "/check-runs/")
	if !ok {
		return 0, fmt.Errorf("check_run_url %q names no check run", SummarizeDiagnostic(url))
	}
	id, err := strconv.ParseInt(tail, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("check_run_url %q carries no valid check-run ID", SummarizeDiagnostic(url))
	}
	return id, nil
}

// rerunCheckEvidenceFor reads the HEAD check-runs and binds them to the
// attempt's jobs. Pagination beyond one documented-cap page fails closed.
func (c *Client) rerunCheckEvidenceFor(ctx context.Context, repo config.Repo, head string, jobs []rerunJob) (*rerunCheckEvidence, error) {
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
	evidence := &rerunCheckEvidence{binding: make(map[string]int64, len(jobs))}
	for _, job := range jobs {
		id, err := rerunCheckRunID(job.CheckRunURL)
		if err != nil {
			return nil, fmt.Errorf("job %q: %w", SummarizeDiagnostic(job.Name), err)
		}
		evidence.binding[job.Name] = id
	}
	for _, cr := range payload.CheckRuns {
		if cr.ID <= 0 {
			return nil, errors.New("GitHub Actions returned an invalid check-run ID")
		}
		if boundID, bound := evidence.binding[cr.Name]; bound {
			if boundID != cr.ID {
				return nil, fmt.Errorf("check-run %q (ID %d) does not match the job's bound ID %d: stale or mismatched check identity", SummarizeDiagnostic(cr.Name), cr.ID, boundID)
			}
			evidence.bound = append(evidence.bound, cr)
		}
		if rerunFailingCheckConclusions[cr.Conclusion] {
			evidence.failed = append(evidence.failed, cr)
		}
	}
	return evidence, nil
}

// rerunBoundChecks projects the bound evidence for runner gating.
func rerunBoundChecks(evidence *rerunCheckEvidence) []CIRerunCheck {
	out := make([]CIRerunCheck, 0, len(evidence.bound))
	for _, cr := range evidence.bound {
		out = append(out, CIRerunCheck{Name: cr.Name, Conclusion: cr.Conclusion, CheckSuite: cr.CheckSuite.ID, CheckRunID: cr.ID})
	}
	return out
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

// rerunWorkflowGraph is the audited dependency graph of the pinned workflow,
// decoded through yaml.Node so unsupported shapes fail closed instead of
// being silently ignored by line-level pattern matching.
type rerunWorkflowGraph struct {
	// jobs lists every job key declared under jobs:, in declaration order.
	jobs []string
	// needs maps job name to the job names it declared as needs.
	needs map[string][]string
	// environments names jobs declaring an environment deployment, in
	// declaration order (deterministic validation, no map-order output).
	environments []string
	// reusable marks jobs invoking reusable workflows via uses:, whose
	// dependency/safety closure lives outside this file.
	reusable []string
	// unpinnedUses records step-level action references that are not pinned
	// to a full-length commit SHA: mutable transitive execution the pin
	// cannot audit.
	unpinnedUses []string
	// names maps job key to its declared display name, when a plain scalar.
	names map[string]string
}

func (g *rerunWorkflowGraph) hasJob(name string) bool {
	for _, job := range g.jobs {
		if job == name {
			return true
		}
	}
	return false
}

// rerunCheckNoTrustedNodes rejects anchors, aliases, merges and non-standard
// tags anywhere in the pinned bytes: every supported construct must be
// attributed by the explicit walk below, and indirection that could hide
// dependency or environment declarations is refused outright.
func rerunCheckNoTrustedNodes(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.AliasNode {
		return fmt.Errorf("yaml alias %q is not supported in the pinned workflow audit", SummarizeDiagnostic(node.Value))
	}
	if node.Anchor != "" {
		return fmt.Errorf("yaml anchor %q is not supported in the pinned workflow audit", SummarizeDiagnostic(node.Anchor))
	}
	if node.Tag == "!!merge" {
		return errors.New("yaml merge keys are not supported in the pinned workflow audit")
	}
	for _, child := range node.Content {
		if err := rerunCheckNoTrustedNodes(child); err != nil {
			return err
		}
	}
	return nil
}

// rerunMappingKey reads one scalar mapping key with duplicate detection.
func rerunMappingKey(mapping *yaml.Node, seen map[string]bool) ([][2]*yaml.Node, error) {
	if mapping.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a YAML mapping at line %d", mapping.Line)
	}
	var pairs [][2]*yaml.Node
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, fmt.Errorf("unsupported mapping key %q at line %d", SummarizeDiagnostic(key.Value), key.Line)
		}
		if seen[key.Value] {
			return nil, fmt.Errorf("duplicate key %q at line %d", SummarizeDiagnostic(key.Value), key.Line)
		}
		seen[key.Value] = true
		pairs = append(pairs, [2]*yaml.Node{key, value})
	}
	return pairs, nil
}

// parseRerunWorkflowGraph decodes the pinned workflow bytes with yaml.Node
// and audits the job graph fail-closed: anchors, aliases, merges, duplicate
// keys, non-scalar job IDs, display-name expressions, unknown needs targets,
// environment deployments and reusable-workflow invocations are all refused
// rather than silently ignored.
func parseRerunWorkflowGraph(content string) (*rerunWorkflowGraph, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, fmt.Errorf("pinned workflow is not valid YAML: %s", SummarizeDiagnostic(err.Error()))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New("pinned workflow must be exactly one YAML document")
	}
	root := doc.Content[0]
	if err := rerunCheckNoTrustedNodes(root); err != nil {
		return nil, err
	}
	graph := &rerunWorkflowGraph{needs: map[string][]string{}, names: map[string]string{}}
	topPairs, err := rerunMappingKey(root, map[string]bool{})
	if err != nil {
		return nil, fmt.Errorf("pinned workflow top level: %w", err)
	}
	var jobsNode *yaml.Node
	for _, pair := range topPairs {
		if pair[0].Value == "jobs" {
			jobsNode = pair[1]
		}
	}
	if jobsNode == nil {
		return nil, errors.New("pinned workflow carries no jobs mapping")
	}
	jobPairs, err := rerunMappingKey(jobsNode, map[string]bool{})
	if err != nil {
		return nil, fmt.Errorf("pinned workflow jobs: %w", err)
	}
	for _, pair := range jobPairs {
		jobID := pair[0].Value
		graph.jobs = append(graph.jobs, jobID)
		value := pair[1]
		if value.Kind != yaml.MappingNode {
			// A null job body is a valid empty job; anything else scalar is
			// unsupported shape.
			if !(value.Kind == yaml.ScalarNode && value.Tag == "!!null") {
				return nil, fmt.Errorf("job %q must be a mapping", SummarizeDiagnostic(jobID))
			}
			continue
		}
		jobPairs, err := rerunMappingKey(value, map[string]bool{})
		if err != nil {
			return nil, fmt.Errorf("pinned workflow job %q: %w", SummarizeDiagnostic(jobID), err)
		}
		for _, jp := range jobPairs {
			key, entry := jp[0].Value, jp[1]
			switch key {
			case "needs":
				deps, err := rerunNeedsList(entry)
				if err != nil {
					return nil, fmt.Errorf("job %q needs: %w", SummarizeDiagnostic(jobID), err)
				}
				graph.needs[jobID] = deps
			case "environment":
				graph.environments = append(graph.environments, jobID)
			case "uses":
				graph.reusable = append(graph.reusable, jobID)
			case "steps":
				if err := rerunAuditStepUses(jobID, entry, graph); err != nil {
					return nil, err
				}
			case "name":
				if entry.Kind != yaml.ScalarNode || entry.Tag != "!!str" {
					return nil, fmt.Errorf("job %q name must be a plain string", SummarizeDiagnostic(jobID))
				}
				if strings.Contains(entry.Value, "${{") {
					return nil, fmt.Errorf("job %q display-name expressions are not supported in the audit", SummarizeDiagnostic(jobID))
				}
				graph.names[jobID] = entry.Value
			}
		}
	}
	if len(graph.jobs) == 0 {
		return nil, errors.New("pinned workflow carries no job graph")
	}
	for _, jobID := range graph.jobs {
		for _, dep := range graph.needs[jobID] {
			if !graph.hasJob(dep) {
				return nil, fmt.Errorf("job %q needs unknown job %q", SummarizeDiagnostic(jobID), SummarizeDiagnostic(dep))
			}
		}
	}
	return graph, nil
}

// rerunAuditStepUses walks a job's steps: sequence and rejects any
// step-level action reference that is not pinned to a full-length commit
// SHA. The workflow content pin covers only this file; a tag- or
// branch-pinned uses: (or a local ./ action, which resolves to repository
// files outside the pinned bytes) is mutable transitive execution that could
// carry publish or deploy logic the audit never saw. Hash-pinned actions are
// immutable at the audited commit; anything an action fetches or executes at
// runtime remains outside any file-level audit and is covered only by the
// operator attestation.
func rerunAuditStepUses(jobID string, steps *yaml.Node, graph *rerunWorkflowGraph) error {
	if steps.Kind != yaml.SequenceNode {
		return fmt.Errorf("job %q steps must be a sequence", SummarizeDiagnostic(jobID))
	}
	for _, step := range steps.Content {
		if step.Kind != yaml.MappingNode {
			// A null step body is a valid no-op; anything else is unsupported.
			if !(step.Kind == yaml.ScalarNode && step.Tag == "!!null") {
				return fmt.Errorf("job %q carries a non-mapping step", SummarizeDiagnostic(jobID))
			}
			continue
		}
		pairs, err := rerunMappingKey(step, map[string]bool{})
		if err != nil {
			return fmt.Errorf("job %q steps: %w", SummarizeDiagnostic(jobID), err)
		}
		for _, pair := range pairs {
			if pair[0].Value != "uses" {
				continue
			}
			use := pair[1]
			if use.Kind != yaml.ScalarNode || use.Tag != "!!str" || !rerunValidatedUse(use.Value) {
				graph.unpinnedUses = append(graph.unpinnedUses, use.Value)
			}
		}
	}
	return nil
}

// rerunNeedsList reads a needs entry: one scalar or a sequence of scalars.
func rerunNeedsList(entry *yaml.Node) ([]string, error) {
	switch {
	case entry.Kind == yaml.ScalarNode && entry.Tag == "!!str":
		return []string{entry.Value}, nil
	case entry.Kind == yaml.SequenceNode:
		var deps []string
		for _, item := range entry.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return nil, fmt.Errorf("unsupported needs entry at line %d", item.Line)
			}
			deps = append(deps, item.Value)
		}
		return deps, nil
	default:
		return nil, fmt.Errorf("unsupported needs shape at line %d", entry.Line)
	}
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
func classifyRerun(policy *config.CIRerunPolicy, run rerunRESTRun, jobs []rerunJob, checks *rerunCheckEvidence, legacyFailedContext string, content string) (CIRerunTarget, CIRerunDecision, string) {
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
		for _, name := range graph.environments {
			names = append(names, SummarizeDiagnostic(name))
		}
		return reject(fmt.Sprintf("workflow jobs declare environment deployments (%s): replay may repeat side effects", strings.Join(names, ",")))
	}
	if len(graph.reusable) > 0 {
		return reject("workflow jobs invoke reusable workflows: their dependency and safety closure is outside the pinned file")
	}
	if len(graph.unpinnedUses) > 0 {
		names := make([]string, 0, len(graph.unpinnedUses))
		for _, use := range graph.unpinnedUses {
			names = append(names, SummarizeDiagnostic(use))
		}
		return reject(fmt.Sprintf("workflow steps use actions that are not pinned to a full commit SHA (%s): mutable transitive execution cannot be audited", strings.Join(names, ",")))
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

	// Every failed check identity must belong to this run's check suite,
	// carry a failing conclusion, and map by positive check-run ID onto the
	// root or a dependent aggregate; the root itself must be positively
	// present as a failed check bound by ID. Unexplained foreign failures
	// are mixed evidence. (ID mismatches already failed closed inside
	// rerunCheckEvidenceFor.)
	rootCheckSeen := false
	for _, ck := range checks.failed {
		if !rerunFailingCheckConclusions[ck.Conclusion] {
			continue
		}
		if ck.CheckSuite.ID != run.CheckSuiteID || run.CheckSuiteID <= 0 {
			return reject(fmt.Sprintf("failed check %q belongs to another workflow's check suite: mixed failure", SummarizeDiagnostic(ck.Name)))
		}
		if ck.Name == root.Name && checks.binding[root.Name] == ck.ID {
			rootCheckSeen = true
			continue
		}
		mapped := false
		for _, agg := range aggregates {
			if ck.Name == agg.Name && checks.binding[agg.Name] == ck.ID {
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

	// Resolve the root against the audited graph: a job is identified by its
	// key or a plain declared display name; anything else is unvalidated.
	rootGraphName := ""
	for _, candidate := range []string{target.JobName, graph.names[target.JobName]} {
		if candidate != "" && graph.hasJob(candidate) {
			rootGraphName = candidate
			break
		}
	}
	if rootGraphName == "" {
		return unknown(fmt.Sprintf("failed root job %q is not a declared job of the pinned workflow", SummarizeDiagnostic(target.JobName)))
	}
	// Every failed aggregate must actually depend on the root in the audited
	// graph; a name match alone is not evidence of dependency.
	for _, agg := range aggregates {
		aggGraphName := agg.Name
		if !graph.hasJob(aggGraphName) && graph.hasJob(graph.names[agg.Name]) {
			aggGraphName = graph.names[agg.Name]
		}
		if !graph.hasJob(aggGraphName) || !graph.rerunDependsOn(aggGraphName, rootGraphName) {
			return reject(fmt.Sprintf("failed aggregate %q does not depend on the root in the pinned workflow graph", SummarizeDiagnostic(agg.Name)))
		}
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
		jobGraphName := job.Name
		if !graph.hasJob(jobGraphName) && graph.hasJob(graph.names[job.Name]) {
			jobGraphName = graph.names[job.Name]
		}
		jobBehindRoot := jobGraphName == rootName || graph.rerunDependsOn(jobGraphName, rootName)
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
// root job's exact failed step. Known limitation, documented in the evidence
// report: GitHub's job/step metadata carries no trusted timeout-attribution
// field, so this corroboration is a step-scoped substring of job output —
// candidate-authored bytes that a step could spoof by echoing the marker
// phrase. It is therefore one signal inside the multi-signal bundle, never
// sufficient alone; a truncated read, unattributed lines, or lines from other
// jobs or steps never corroborate.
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
	// Exact latest-attempt evidence for runner gating; a name+suite alone
	// cannot prove fresh status, so the exact job and positively ID-bound
	// check identities are read here. Rerun executions carry their own job
	// IDs per attempt: the unchanged ORIGINAL attempt must still show the
	// pinned failed job ID and conclusion, while a strictly newer attempt is
	// matched by the unique audited job NAME with its own fresh positive
	// IDs. Any missing match is missing evidence, never adoption.
	var latestJobs []rerunJob
	if jobs, err := c.rerunJobs(ctx, repo, run.ID, run.RunAttempt); err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "latest-attempt job evidence unavailable: " + err.Error()
	} else {
		latestJobs = jobs
		for _, job := range jobs {
			obs.Jobs = append(obs.Jobs, CIRerunJobIdentity{JobID: job.ID, Name: job.Name, Conclusion: job.Conclusion})
		}
		if run.RunAttempt == target.Attempt {
			rootPresent := false
			for _, job := range jobs {
				if job.ID == target.JobID && job.Conclusion == "failure" {
					rootPresent = true
				}
			}
			if !rootPresent {
				obs.Status = CIRerunObserveUnknown
				obs.Detail = fmt.Sprintf("original failed job %d is absent or no longer failed on the audited attempt: evidence incomplete", target.JobID)
				return obs, nil
			}
		} else {
			rootFound := false
			for _, job := range jobs {
				// Rerun executions carry their own job IDs per attempt, so the
				// newer attempt's matched job must be positively identified AND
				// distinct from the original failed job ID: a reused original
				// ID on a "newer" attempt is stale or contradictory evidence
				// and proves nothing about a fresh execution.
				if job.Name == target.JobName && job.ID > 0 && job.ID != target.JobID {
					rootFound = true
				}
			}
			if !rootFound {
				obs.Status = CIRerunObserveUnknown
				obs.Detail = fmt.Sprintf("audited job %q has no positively identified, distinct job on the newer attempt: evidence incomplete", SummarizeDiagnostic(target.JobName))
				return obs, nil
			}
		}
	}
	if evidence, err := c.rerunCheckEvidenceFor(ctx, repo, cand.Head, latestJobs); err != nil {
		obs.Status = CIRerunObserveUnknown
		obs.Detail = "latest check evidence unavailable: " + err.Error()
	} else {
		obs.Checks = rerunBoundChecks(evidence)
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
			// 408, 429, 5xx, 499, resets/EOF, and any other status without a
			// documented proven-permanent rerun semantic stay bounded
			// unknown: only the 403 above is a proven permission denial.
			outcome.Status = CIRerunWriteUncertain
			outcome.Detail = err.Error()
		}
		return outcome, nil
	}
	// No complete typed server status reached us: the outcome is unknown.
	outcome.Status = CIRerunWriteUncertain
	outcome.Detail = err.Error()
	return outcome, nil
}

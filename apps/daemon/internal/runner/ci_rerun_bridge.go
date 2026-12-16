package runner

// Minimal typed bridge from the real github.Client Actions rerun adapter to
// the runner's ciRerunGateway boundary (#517). It owns type translation and
// evidence projection only: every policy check, read scope, retry budget,
// redaction and single-shot POST semantic stays inside the adapter, and the
// durable journal state machine stays in ci_rerun.go. Nothing here talks to
// GitHub directly.
//
// Projection rules (fail closed on every gap):
//   - Evaluate maps only a CIRerunReplaySafe admission into a target. The
//     replay-safe shape by construction is the sanitized #636 shape (declared
//     test steps never executed), so SkippedEvidence follows the admission.
//   - Observe maps typed readback verdicts. CIRerunObserveUnknown and any
//     adapter error prove nothing: the zero observation keeps the engine's
//     unproven path (bounded park, never a retry of the POST). A genuine
//     identity mismatch maps to Mismatch. Every definite verdict carries the
//     exact target run ID and the live latest attempt, so the engine's
//     strictly-newer, run-ID-bound classification is never fed unbound
//     evidence. CandidateGreen is positive: every observed latest-attempt job
//     and every bound check-run must conclude success; missing evidence never
//     counts green.
//   - RequestRerun passes the admitted target to the adapter's single POST.
//     Only a typed proven refusal (403/404 with a complete capture) maps to
//     "refused"; a conflict (the run is already running or rerunning) and an
//     uncertain transport outcome both map to "unknown", which the engine
//     reconciles through one Observe — never a second POST.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
)

// ciRerunResolveRepo re-resolves the live repo configuration for the exact
// adapter calls that need the current ci_rerun policy (the single POST
// re-verifies the policy at its own call site). Production passes the same
// resolver the Engine already uses; a nil resolver fails closed.
type ciRerunResolveRepo func(ctx context.Context, repo string) (config.Repo, error)

// githubCIRerun is the typed bridge in front of the real adapter.
type githubCIRerun struct {
	client  *github.Client
	resolve ciRerunResolveRepo
}

// NewCIRerunGateway returns the gateway backed by the real github.Client.
// The production daemon constructor wires it in serve() with the same
// github.Client and repo resolver every other engine boundary uses. The
// gateway itself is inert until a repository carries an enabled ci_rerun
// policy (nil policy or Enabled=false rejects before any request), so the
// shipped default configuration keeps the original flow byte for byte
// (docs/design/daemon.md §5.1).
func NewCIRerunGateway(client *github.Client, resolve ciRerunResolveRepo) ciRerunGateway {
	return &githubCIRerun{client: client, resolve: resolve}
}

func (g *githubCIRerun) repoFor(ctx context.Context, repoName string) (config.Repo, error) {
	if g.resolve == nil {
		return config.Repo{}, errors.New("ci rerun: no repo resolver configured")
	}
	repo, err := g.resolve(ctx, repoName)
	if err != nil {
		return config.Repo{}, fmt.Errorf("ci rerun: resolve repo config: %w", err)
	}
	if repo.Repo == "" {
		return config.Repo{}, errors.New("ci rerun: resolved repo identity is empty")
	}
	if repo.Repo != repoName {
		// A resolver returning a different identity would bind reads and
		// writes to mismatched credentials: fail closed before any request.
		return config.Repo{}, fmt.Errorf("ci rerun: resolver returned %q for repo %q: identity mismatch", repo.Repo, repoName)
	}
	return repo, nil
}

func (g *githubCIRerun) Evaluate(ctx context.Context, repo config.Repo, prNumber int, branch, head, _ string) (*ciRerunTarget, bool, error) {
	cand := github.CIRerunCandidate{PRNumber: prNumber, Branch: branch, Head: head, BaseBranch: repo.BaseBranch}
	if !cand.Valid() {
		// Incomplete candidate identity: ineligible, original flow.
		return nil, false, nil
	}
	result, err := g.client.CIRerunEvaluate(ctx, repo, cand)
	if err != nil {
		// Evidence-unavailable read failure: fail closed to the original flow.
		return nil, false, err
	}
	if result.Decision != github.CIRerunReplaySafe {
		return nil, false, nil
	}
	t := result.Target
	if t.RunID <= 0 || t.Attempt < 1 || t.JobID <= 0 || t.WorkflowPath == "" || t.JobName == "" {
		// A replay-safe admission without a complete target identity is a
		// bridge projection gap: fail closed.
		return nil, false, fmt.Errorf("ci rerun: admitted target has an incomplete identity (run %d, attempt %d, job %d)", t.RunID, t.Attempt, t.JobID)
	}
	return &ciRerunTarget{
		Repo:            repo.Repo,
		PRNumber:        prNumber,
		HeadSHA:         head,
		BaseBranch:      repo.BaseBranch,
		Branch:          branch,
		RunID:           t.RunID,
		OriginalAttempt: t.Attempt,
		FailedJobID:     t.JobID,
		WorkflowPath:    t.WorkflowPath,
		Step:            t.StepName,
		RunURL:          fmt.Sprintf("https://github.com/%s/actions/runs/%d", repo.Repo, t.RunID),
		JobKey:          t.WorkflowPath + ":" + t.JobName,
		SkippedEvidence: true, // replay-safe shape: declared tests never executed
	}, true, nil
}

func (g *githubCIRerun) Observe(ctx context.Context, target *ciRerunTarget) (ciRerunObservation, error) {
	if target == nil || target.RunID <= 0 || target.OriginalAttempt < 1 || target.FailedJobID <= 0 ||
		target.Branch == "" || target.BaseBranch == "" {
		return ciRerunObservation{}, errors.New("ci rerun: invalid observation identity")
	}
	repo, err := g.repoFor(ctx, target.Repo)
	if err != nil {
		return ciRerunObservation{}, err
	}
	cand := github.CIRerunCandidate{PRNumber: target.PRNumber, Branch: target.Branch,
		Head: target.HeadSHA, BaseBranch: target.BaseBranch}
	ghTarget := github.CIRerunTarget{RunID: target.RunID, Attempt: target.OriginalAttempt,
		JobID: target.FailedJobID, JobName: ciRerunJobName(target), WorkflowPath: target.WorkflowPath}
	obs, err := g.client.CIRerunObserve(ctx, repo, cand, ghTarget)
	if err != nil {
		// Transport-level read failure: unproven evidence, never a retry
		// trigger for the outstanding POST.
		return ciRerunObservation{}, err
	}
	switch obs.Status {
	case github.CIRerunCandidateChanged:
		return ciRerunObservation{Mismatch: true}, nil
	case github.CIRerunObserveUnknown, github.CIRerunObserveUnset:
		// The read proves nothing: zero values keep the unproven path.
		return ciRerunObservation{}, nil
	}
	status := "pending"
	if obs.RunStatus == "completed" {
		switch obs.RunConclusion {
		case "success":
			status = "success"
		case "failure":
			status = "failure"
		case "cancelled":
			status = "cancelled"
		default:
			// Timed out, startup failure, action required: indeterminate at
			// this boundary; the engine treats it as unproven.
			status = ""
		}
	}
	return ciRerunObservation{
		RunID:          target.RunID,
		Attempt:        obs.CurrentAttempt,
		Status:         status,
		CandidateGreen: ciRerunCandidateGreen(obs),
	}, nil
}

func (g *githubCIRerun) RequestRerun(ctx context.Context, target *ciRerunTarget) (ciRerunPostResult, error) {
	if target == nil || target.RunID <= 0 || target.OriginalAttempt < 1 || target.FailedJobID <= 0 ||
		target.WorkflowPath == "" {
		return ciRerunPostResult{}, errors.New("ci rerun: invalid write target")
	}
	repo, err := g.repoFor(ctx, target.Repo)
	if err != nil {
		return ciRerunPostResult{}, err
	}
	ghTarget := github.CIRerunTarget{RunID: target.RunID, Attempt: target.OriginalAttempt,
		JobID: target.FailedJobID, JobName: ciRerunJobName(target), WorkflowPath: target.WorkflowPath}
	outcome, err := g.client.CIRerunJob(ctx, repo, ghTarget)
	if err != nil {
		// Policy-disabled or unpinned target: the write was refused before
		// any request. That is a definitive local refusal, not an unknown.
		return ciRerunPostResult{Outcome: "refused", Detail: err.Error()}, nil
	}
	switch outcome.Status {
	case github.CIRerunWriteStarted:
		return ciRerunPostResult{Outcome: "started", Detail: outcome.Detail}, nil
	case github.CIRerunWriteRefused:
		return ciRerunPostResult{Outcome: "refused", Detail: outcome.Detail}, nil
	default:
		// Conflict (already running/rerunning), uncertain transport outcome
		// and not-sent all reconcile through Observe: never a second POST.
		return ciRerunPostResult{Outcome: "unknown", Detail: outcome.Detail}, nil
	}
}

// ciRerunJobName recovers the adapter's job display name from the stable
// workflow/job key. It is display-only evidence; the exact job ID stays the
// write identity.
func ciRerunJobName(target *ciRerunTarget) string {
	if target.JobKey == "" {
		return ""
	}
	_, name, _ := strings.Cut(target.JobKey, ":")
	return name
}

// ciRerunCandidateGreen projects the positive fresh-green gate: every
// observed latest-attempt job and every bound check-run on the candidate
// head must conclude success, and at least one of each must be present.
// Pending, skipped or missing evidence never counts green.
func ciRerunCandidateGreen(obs github.CIRerunObservation) bool {
	if len(obs.Jobs) == 0 || len(obs.Checks) == 0 {
		return false
	}
	for _, job := range obs.Jobs {
		if job.Conclusion != "success" {
			return false
		}
	}
	for _, check := range obs.Checks {
		if check.Conclusion != "success" {
			return false
		}
	}
	return true
}

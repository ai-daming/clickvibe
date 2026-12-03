// Package merge implements the per-(repo, base) serialized merge guard.
//
// Invariants enforced here (see architecture spec §6.5):
//   - All guards are evaluated while holding the (repo, base_branch) lock;
//     repos and different base branches never block each other.
//   - The PR's current HEAD SHA must match the reviewed SHA.
//   - CI checks must be verified green and no conflicts may exist.
//   - The begin() hook persists intent *before* the mutating remote call.
//   - An indeterminate write outcome is reported as ErrUnknownOutcome; no
//     retries are attempted. The parent may reconcile.
//   - An already-merged PR whose identity matches is a definitive success.
package merge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// Sentinel errors returned by Guard.Merge.
var (
	// ErrStaleReview is returned when the PR's current HEAD no longer matches
	// the reviewed SHA.
	ErrStaleReview = errors.New("merge: pr head sha differs from reviewed sha")

	// ErrChecksPending is returned when required CI checks are still running.
	ErrChecksPending = errors.New("merge: ci checks still pending")

	// ErrChecksFailed is returned when required CI checks are not green.
	ErrChecksFailed = errors.New("merge: ci checks not green")

	// ErrConflict is returned when the PR has merge conflicts.
	ErrConflict = errors.New("merge: pr has merge conflicts")

	// ErrUnknownOutcome is returned when the merge result cannot be
	// determined (indeterminate write). No retry is performed; the caller is
	// expected to reconcile.
	ErrUnknownOutcome = errors.New("merge: indeterminate merge outcome, reconcile required")

	// ErrWrongBase is returned when the PR does not target the expected base
	// branch.
	ErrWrongBase = errors.New("merge: pr targets unexpected base branch")
)

// PullRequest is the projection of a remote PR the guard operates on.
type PullRequest struct {
	Number int
	URL    string
	Title  string
	Body   string

	State      string // e.g. "open", "closed", "merged"
	HeadSHA    string
	BaseSHA    string
	BaseBranch string
	HeadBranch string

	Conflicting   bool
	ChecksGreen   bool
	ChecksPending bool
	Mergeable     string
	MergeStatus   string
	IsDraft       bool
	Checks        []CheckEvidence
}

// CheckEvidence is the GitHub snapshot supplied to the independent reviewer.
type CheckEvidence struct {
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`
	State      string `json:"state"`
	Conclusion string `json:"conclusion"`
}

// Remote abstracts the PR host (e.g. GitHub via gh). Implementations must
// pass expectedHead to the remote's atomic head guard when merging.
type Remote interface {
	GetPR(ctx context.Context, repo config.Repo, number int) (PullRequest, error)
	MergePR(ctx context.Context, repo config.Repo, number int, expectedHead string) error
}

// Guard serializes merges per (normalized repo, base branch) and enforces the
// pre-merge invariants before delegating the mutating call to Remote.
type Guard struct {
	remote Remote

	mu    sync.Mutex
	locks map[lockKey]*lockState
}

type lockKey struct {
	repo string
	base string
}

// lockState is a semaphore of capacity 1 backed by a buffered channel, which
// makes waiting Select-able against context cancellation.
type lockState struct {
	ch chan struct{}
}

func newLockState() *lockState {
	return &lockState{ch: make(chan struct{}, 1)}
}

// New returns a Guard backed by remote.
func New(remote Remote) *Guard {
	return &Guard{
		remote: remote,
		locks:  make(map[lockKey]*lockState),
	}
}

// repoKey normalizes a repo for lock bookkeeping (owner/repo are treated
// case-insensitively for dedup, matching the spec's data isolation rules).
func repoKey(repo config.Repo) string {
	return strings.ToLower(strings.TrimSpace(repo.Repo))
}

// acquire takes the lock for (repo, base) or returns on ctx cancellation.
// Locks for other repos or bases are never blocked.
func (g *Guard) acquire(ctx context.Context, key lockKey) (func(), error) {
	g.mu.Lock()
	st, ok := g.locks[key]
	if !ok {
		st = newLockState()
		g.locks[key] = st
	}
	g.mu.Unlock()

	select {
	case st.ch <- struct{}{}:
		release := func() {
			select {
			case <-st.ch:
			default:
			}
		}
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Merge runs the full merge guard and, if every check passes, merges PR
// number in repo.
//
// repo.BaseBranch is the configured required base branch; the PR must target
// it. reviewedSHA is the SHA that was approved by review; it must be
// non-empty and the PR's current HEAD must still equal it. begin is invoked
// after all guards pass and before the mutating remote call, so the caller
// can persist intent (e.g. mark the task as merging); if begin fails,
// nothing is merged. An already-merged PR with the exact reviewed SHA and
// expected base is a definitive success: begin is not invoked and no remote
// merge is issued.
//
// On success the returned PullRequest is reported as merged. If the merge
// command's outcome cannot be determined, ErrUnknownOutcome is returned and
// the caller must reconcile — Merge never retries and never reports success
// on failure.
func (g *Guard) Merge(ctx context.Context, repo config.Repo, number int, reviewedSHA string, begin func() error) (PullRequest, error) {
	// Validate configuration and intent before any remote interaction.
	base := strings.TrimSpace(repo.BaseBranch)
	if repoKey(repo) == "" || number <= 0 {
		return PullRequest{}, fmt.Errorf("merge: a configured repository and positive PR number are required")
	}
	if base == "" {
		return PullRequest{}, fmt.Errorf("merge: repo %s has no configured base branch", repoKey(repo))
	}
	if strings.TrimSpace(reviewedSHA) == "" {
		return PullRequest{}, fmt.Errorf("merge: empty reviewed sha for pr #%d", number)
	}

	// Lock is taken at (normalized repo, configured base) granularity. The
	// remote is fetched only under the lock, so a concurrent mismatched
	// observation can never steer the lock to another base.
	release, err := g.acquire(ctx, lockKey{repo: repoKey(repo), base: base})
	if err != nil {
		return PullRequest{}, fmt.Errorf("merge: acquire lock: %w", err)
	}
	defer release()

	pr, err := g.remote.GetPR(ctx, repo, number)
	if err != nil {
		return PullRequest{}, fmt.Errorf("merge: get pr #%d under lock: %w", number, err)
	}

	// Trusted identity: the fetched PR must be the requested numeric ID.
	if pr.Number != number {
		return pr, fmt.Errorf("merge: pr identity mismatch: got #%d, want #%d", pr.Number, number)
	}

	// Wrong base is a definitive refusal with no writes.
	if pr.BaseBranch != base {
		return pr, fmt.Errorf("%w: pr #%d targets %q, want %q", ErrWrongBase, number, pr.BaseBranch, base)
	}

	if err := g.check(pr, reviewedSHA); err != nil {
		return pr, err
	}

	// Already merged with the exact reviewed SHA and expected base: nothing
	// left to do — no begin hook, no mutating remote call.
	if pr.State == "merged" {
		return pr, nil
	}

	// Persist intention before invoking the merge — invariant ④: after this
	// point an unclear result must surface as ErrUnknownOutcome for reconcile.
	if err := ctx.Err(); err != nil {
		return pr, err
	}
	if begin == nil {
		return pr, fmt.Errorf("merge: persisting intent is required")
	}
	if err := begin(); err != nil {
		return pr, fmt.Errorf("merge: persist intent: %w", err)
	}

	if err := g.remote.MergePR(ctx, repo, number, reviewedSHA); err != nil {
		// Indeterminate write: do not retry, do not report success. The remote
		// adapter may have merged before failing; the parent reconciles.
		return pr, fmt.Errorf("%w: pr #%d: %v", ErrUnknownOutcome, number, err)
	}

	pr.State = "merged"
	return pr, nil
}

// check validates a PR under lock. It must only be reached for a PR on the
// expected base branch with a non-empty reviewedSHA. An already-merged PR is
// definitive success only with the exact reviewed SHA; anything else with a
// non-open state is surfaced for reconcile rather than guessed.
func (g *Guard) check(pr PullRequest, reviewedSHA string) error {
	if pr.State == "merged" {
		if pr.HeadSHA == reviewedSHA {
			return nil
		}
		// It was merged, but not with the SHA we reviewed: the identity does
		// not match, so the outcome for our intent is indeterminate.
		return fmt.Errorf("%w: pr already merged with head %s, reviewed %s", ErrUnknownOutcome, pr.HeadSHA, reviewedSHA)
	}
	if pr.State != "open" {
		// closed (or unknown state) without merge: not mergeable, surface for
		// reconcile rather than guessing.
		return fmt.Errorf("%w: pr state %q", ErrUnknownOutcome, pr.State)
	}

	if pr.HeadSHA != reviewedSHA {
		return ErrStaleReview
	}
	if pr.Conflicting {
		return ErrConflict
	}
	if pr.ChecksPending {
		return ErrChecksPending
	}
	if !pr.ChecksGreen {
		return ErrChecksFailed
	}
	return nil
}

// Package merge implements the per-(repo, base) serialized merge guard.
//
// Invariants enforced here (see architecture spec §6.4):
//   - All guards are evaluated while holding the (repo, base_branch) lock;
//     repos and different base branches never block each other.
//   - The authoritative origin/<base_branch> head, fetched under the lock,
//     must equal the frozen reviewed base SHA; otherwise the caller receives
//     a *BaseBranchStaleError so the Lead can sync the baseline and re-review.
//   - The PR's current HEAD SHA must match the reviewed SHA.
//   - CI checks must be verified green and no conflicts may exist.
//   - The begin() hook persists intent *before* the mutating remote call.
//   - After an acknowledged merge PUT, a fresh PR snapshot under the lock
//     must show merged state at the exact number, reviewed HEAD and base.
//   - An indeterminate write outcome is reported as ErrUnknownOutcome; no
//     retries are attempted. The parent may reconcile.
//   - An already-merged PR whose identity matches is a definitive success.
package merge

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// commitOIDPattern matches a full GitHub 40-character lowercase hex OID.
var commitOIDPattern = regexp.MustCompile(`\A[0-9a-f]{40}\z`)

// ValidCommitOID reports whether s is a full 40-hex Git commit OID. It gates
// every exact commit GET: malformed identifiers never reach the transport.
func ValidCommitOID(s string) bool { return commitOIDPattern.MatchString(s) }

// CheckBase reads the authoritative Git tip and checks the frozen baseline
// when one exists. An empty baseline lets callers apply their ancestry
// policy to the observed tip. The caller owns the lock and state transition.
func CheckBase(ctx context.Context, frozen string, fetch func(context.Context) (string, error)) (string, error) {
	current, err := fetch(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrFetchBase, err)
	}
	if strings.TrimSpace(current) == "" {
		return "", fmt.Errorf("%w: missing fetched SHA", ErrFetchBase)
	}
	if frozen != "" && current != frozen {
		return current, &BaseBranchStaleError{CurrentSHA: current, ReviewedSHA: frozen}
	}
	return current, nil
}

func diagnosticOID(oid string) string {
	if !ValidCommitOID(oid) {
		return "<invalid>"
	}
	return oid[:12]
}

func diagnosticState(state string) string {
	switch state {
	case "open", "closed", "merged":
		return state
	default:
		return "<invalid>"
	}
}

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

	// ErrFetchBase is returned when the authoritative fetch of
	// origin/<base_branch> fails. It always wraps the underlying cause and is
	// deliberately distinct from *BaseBranchStaleError: an unavailable fetch
	// must never be mistaken for proven drift.
	ErrFetchBase = errors.New("merge: fetch origin base branch failed")
)

// BaseBranchStaleError reports that origin/<base_branch> no longer points at
// the frozen reviewed base SHA. Callers detect it with errors.As and route the
// task back to the Lead for baseline sync and re-review (base_branch_stale).
type BaseBranchStaleError struct {
	// CurrentSHA is the authoritative origin base branch head at check time.
	CurrentSHA string
	// ReviewedSHA is the frozen base SHA the review approved against.
	ReviewedSHA string
}

func (e *BaseBranchStaleError) Error() string {
	return fmt.Sprintf("merge: base branch stale: reviewed base %s, current origin head %s", e.ReviewedSHA, e.CurrentSHA)
}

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

	// SameRepositoryHead requires explicit evidence that the PR head
	// belongs to the base repository before deleting its branch.
	SameRepositoryHead bool

	// MergeCommitOID is the merge commit GitHub reports for a merged PR
	// (`gh pr view mergeCommit.oid`). The guard itself never consumes it;
	// the delivery finalization uses it as the authoritative anchor for the
	// repo-scoped merge-commit proof.
	MergeCommitOID string

	Conflicting   bool
	ChecksGreen   bool
	ChecksPending bool
	Mergeable     string
	MergeStatus   string
	IsDraft       bool
	Checks        []CheckEvidence

	RequiredFailedChecks []CheckEvidence // Failures from the required-check snapshot for this PR identity.
}

// CheckEvidence is the GitHub snapshot supplied to the independent reviewer.
type CheckEvidence struct {
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`
	State      string `json:"state"`
	Conclusion string `json:"conclusion"`
}

// Commit is the projection of a Git commit used as merge evidence. Parents
// keeps Git's own order: index 0 is the first parent (the base the merge
// landed on), index 1 the second (the merged head).
type Commit struct {
	SHA     string
	Parents []string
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
// it. reviewedSHA is the HEAD SHA approved by review and reviewedBaseSHA the
// frozen origin/<base_branch> SHA the review was based on; both must be
// non-empty. fetchBase must return the authoritative origin base head; it is
// invoked under the (repo, base) lock, after the PR is observed open and
// before begin or any mutating call. If the fetched head differs from
// reviewedBaseSHA, a *BaseBranchStaleError is returned. Proven drift takes
// precedence over stale heads, conflicts and CI for an otherwise open valid
// PR, so a simultaneously drifted merge is routed to the Lead's baseline sync
// rather than a plain re-review. A fetch failure surfaces as ErrFetchBase
// wrapping its cause and is never reported as drift. The PR snapshot's own
// BaseSHA is corroborating evidence only; if it disagrees with the
// authoritative fetched head, Merge fails closed rather than guessing which
// observation is right.
//
// begin is invoked after all guards pass and before the mutating remote call,
// so the caller can apply pre-write policy and then persist intent. A begin
// error is wrapped and prevents the write. An already-merged PR with the
// exact reviewed SHA and expected base is a definitive success: begin is not
// invoked, the base is not re-verified (the merge itself advanced it), and
// no remote merge is issued.
//
// After an acknowledged PUT, Merge returns the fresh PR snapshot once it
// confirms the merge. If confirmation fails, Merge returns ErrUnknownOutcome
// for reconciliation and wraps the underlying read error when available.
//
// The merged-PR snapshot this guard returns is a state readback only. It is
// not the delivery proof: finalization separately verifies the reported
// merge commit's identity and ordered parents against the frozen pair
// before any source-issue side effect.
func (g *Guard) Merge(ctx context.Context, repo config.Repo, number int, reviewedSHA, reviewedBaseSHA string, fetchBase func(context.Context) (string, error), begin func() error) (PullRequest, error) {
	if begin == nil {
		return g.MergeWithSnapshot(ctx, repo, number, reviewedSHA, reviewedBaseSHA, fetchBase, nil)
	}
	return g.MergeWithSnapshot(ctx, repo, number, reviewedSHA, reviewedBaseSHA, fetchBase, func(PullRequest) error {
		return begin()
	})
}

// MergeWithSnapshot gives the final gate the same PR snapshot checked by the guard.
func (g *Guard) MergeWithSnapshot(ctx context.Context, repo config.Repo, number int, reviewedSHA, reviewedBaseSHA string, fetchBase func(context.Context) (string, error), begin func(PullRequest) error) (PullRequest, error) {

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
	if strings.TrimSpace(reviewedBaseSHA) == "" {
		return PullRequest{}, fmt.Errorf("merge: empty reviewed base sha for pr #%d", number)
	}
	if fetchBase == nil {
		return PullRequest{}, fmt.Errorf("merge: fetching the origin base head is required")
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
		return pr, fmt.Errorf("%w: pr #%d base branch mismatch", ErrWrongBase, number)
	}

	// Definitive state gates, evaluated before base verification. A merge
	// itself advances origin/<base>, so an already-merged PR with the exact
	// reviewed SHA is a success without re-verifying the base; anything else
	// non-open is surfaced for reconcile rather than guessed.
	if pr.State == "merged" {
		if pr.HeadSHA == reviewedSHA {
			return pr, nil
		}
		return pr, fmt.Errorf("%w: pr already merged with head %s, reviewed %s", ErrUnknownOutcome, diagnosticOID(pr.HeadSHA), diagnosticOID(reviewedSHA))
	}
	if pr.State != "open" {
		return pr, fmt.Errorf("%w: pr state %s", ErrUnknownOutcome, diagnosticState(pr.State))
	}

	// Strict baseline verification (§6.4): the authoritative origin/<base>
	// head is fetched while holding the (repo, base) lock, before intent is
	// persisted or any write happens. Drift outranks stale heads, conflicts
	// and CI so a simultaneously drifted merge takes the Lead sync route.
	currentBase, err := CheckBase(ctx, reviewedBaseSHA, fetchBase)
	if err != nil {
		return pr, fmt.Errorf("merge: verify Git base for PR #%d: %w", number, err)
	}
	// The PR snapshot's base SHA is consistency evidence only (GitHub caches
	// it); the fetched head above is authoritative. When drift is confirmed it
	// is reported first; failing that, any disagreement still fails closed.
	if pr.BaseSHA != "" && pr.BaseSHA != currentBase {
		return pr, fmt.Errorf("%w: pr #%d base sha %s disagrees with fetched origin %s", ErrUnknownOutcome, number, diagnosticOID(pr.BaseSHA), diagnosticOID(currentBase))
	}

	if err := g.check(pr, reviewedSHA); err != nil {
		return pr, err
	}

	// Persist intention before invoking the merge — invariant ④: after this
	// point an unclear result must surface as ErrUnknownOutcome for reconcile.
	if err := ctx.Err(); err != nil {
		return pr, err
	}
	if begin == nil {
		return pr, fmt.Errorf("merge: persisting intent is required")
	}
	if err := begin(pr); err != nil {
		return pr, fmt.Errorf("merge: persist intent: %w", err)
	}

	if err := g.remote.MergePR(ctx, repo, number, reviewedSHA); err != nil {
		// Indeterminate write: do not retry, do not report success. The remote
		// adapter may have merged before failing; the parent reconciles.
		return pr, fmt.Errorf("%w: pr #%d: %v", ErrUnknownOutcome, number, err)
	}

	// Confirm the merged PR while still holding the lock and using the
	// caller's context.
	fresh, err := g.remote.GetPR(ctx, repo, number)
	if err != nil {
		return pr, fmt.Errorf("%w: pr #%d: verifying the merged PR failed: %w", ErrUnknownOutcome, number, err)
	}
	if fresh.Number != number {
		return pr, fmt.Errorf("%w: pr #%d: readback observed PR #%d", ErrUnknownOutcome, number, fresh.Number)
	}
	if fresh.State != "merged" {
		return pr, fmt.Errorf("%w: pr #%d: readback observed state %s after the acknowledged merge", ErrUnknownOutcome, number, diagnosticState(fresh.State))
	}
	if fresh.HeadSHA != reviewedSHA {
		return pr, fmt.Errorf("%w: pr #%d: readback observed head %s, reviewed %s", ErrUnknownOutcome, number, diagnosticOID(fresh.HeadSHA), diagnosticOID(reviewedSHA))
	}
	if fresh.BaseBranch != base {
		return pr, fmt.Errorf("%w: pr #%d: readback observed a different base branch", ErrUnknownOutcome, number)
	}
	return fresh, nil
}

// check validates an open PR under lock: head identity, conflicts and CI.
// It must only be reached for a PR on the expected base branch with a
// non-empty reviewed SHA whose state gates and strict base verification have
// already passed in Merge.
func (g *Guard) check(pr PullRequest, reviewedSHA string) error {
	if pr.HeadSHA != reviewedSHA {
		return fmt.Errorf("%w: expected %s, got %s", ErrStaleReview, diagnosticOID(reviewedSHA), diagnosticOID(pr.HeadSHA))
	}
	if pr.IsDraft || pr.Conflicting {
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

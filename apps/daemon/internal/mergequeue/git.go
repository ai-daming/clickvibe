// Package mergequeue prepares and publishes ordered merge candidates with
// ordinary Git mechanics: one bulk fetch of the base and the task refs into
// a private temp repository, detached checkout of the verified base, no-ff
// merges with a stable identity, an explicit expected-base (CAS) push, and
// a read-only inspect for reconciliation. No GitHub API is used and no
// remote write is ever retried; uncertain outcomes are reported for the
// reconciler instead.
package mergequeue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// Sentinel errors returned by Prepare, Publish, Inspect and Check.
var (
	// ErrBaseMoved reports that the destination branch no longer matches the
	// expected base SHA: proven before a write by a read, or after a rejected
	// write by machine-readable stale info.
	ErrBaseMoved = errors.New("mergequeue: base branch moved")

	// ErrTargetMissing identifies an absent destination ref.
	ErrTargetMissing = errors.New("mergequeue: target branch missing")

	// ErrChangeMoved reports that a task ref no longer points at the exact
	// Head supplied by the coordinator.
	ErrChangeMoved = errors.New("mergequeue: task ref moved")

	// ErrMergeConflict reports an ordinary merge conflict (actual unmerged
	// index entries), not any other Git failure.
	ErrMergeConflict = errors.New("mergequeue: merge conflict")

	// ErrInvalidChange identifies a permanent failure intrinsic to the
	// submitted revision rather than the Git remote or local environment.
	ErrInvalidChange = errors.New("mergequeue: invalid change")

	// ErrPublishUnknown reports an uncertain publish outcome. The write may
	// or may not have happened; reconcile with Inspect. Never retried.
	ErrPublishUnknown = errors.New("mergequeue: publish outcome unknown, reconcile required")

	// ErrCheckFailed reports a failed integration check, or a check that
	// mutated tracked state or HEAD in the candidate worktree.
	ErrCheckFailed = errors.New("mergequeue: integration check failed")

	// errCheckProxy indicates a network failure that leaves the change queued.
	errCheckProxy = errors.New("mergequeue: check blocked by network failure")
)

// ConflictError reports a merge conflict at the zero-based change index.
// It always satisfies errors.Is(err, ErrMergeConflict). Detail carries the
// bounded, secret-redacted single-line Git diagnostic.
type ConflictError struct {
	Index  int
	Err    error
	Detail string
}

func (e *ConflictError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("mergequeue: change %d: %v: %s", e.Index, e.Err, e.Detail)
	}
	return fmt.Sprintf("mergequeue: change %d: %v", e.Index, e.Err)
}

func (e *ConflictError) Unwrap() error { return e.Err }

// ChangeMovedError reports a task ref whose fetched tip no longer matches
// the coordinator's expected Head at the zero-based change index. It always
// satisfies errors.Is(err, ErrChangeMoved).
type ChangeMovedError struct {
	Index    int
	Ref      string
	Expected string
	Actual   string
}

func (e *ChangeMovedError) Error() string {
	return fmt.Sprintf("mergequeue: change %d: %s now %s, expected %s", e.Index, e.Ref, e.Actual, e.Expected)
}

func (e *ChangeMovedError) Unwrap() error { return ErrChangeMoved }

// Git prepares and publishes merge candidates in temp repositories rooted
// at Root.
type Git struct {
	// Root is the daemon-owned directory that hosts every temp repository.
	Root  string
	Proxy config.Proxy

	// OpenInspectionCache, when set, resolves the configured repository
	// identity (for example "ai-daming/clickvibe") plus the exact remote
	// to a persistent bare inspection cache directory, creating and
	// validating it (bare, non-shallow, bound to the exact remote) as the
	// authoritative owner. It is authoritative for Inspect: any resolver
	// error fails the inspection closed instead of falling back to a
	// temporary repository. The adapter never mutates or re-initializes
	// the cache.
	OpenInspectionCache func(context.Context, string, string) (string, error)

	// refReadAttemptTimeout overrides the per-attempt deadline in tests.
	refReadAttemptTimeout time.Duration
	// transportStall overrides the sustained lack of progress that Git's
	// HTTP transport tolerates before aborting a transfer on its own
	// (gitexec.TransportStallEnv). Zero uses gitexec.DefaultTransportStall.
	transportStall time.Duration
	// lendCacheTimeout overrides the budget of one attempt to borrow the
	// repository's bare cache while a candidate is prepared. Zero means
	// defaultLendCacheTimeout.
	lendCacheTimeout time.Duration
}

// GitChange is one queued task: a fully qualified refs/heads/... ref plus
// the exact Head SHA the coordinator snapshotted.
type GitChange struct {
	Ref  string
	Head string
}

// Candidate is a prepared merge. Close removes only the worktree that
// Prepare created and owns.
type Candidate struct {
	// Dir is the candidate worktree (also its Git repository).
	Dir string
	// Base is the destination branch tip the candidate was prepared from.
	Base string
	// Head is the final merge commit produced by Prepare.
	Head string

	// bound destination recorded by Prepare; unexported so only a
	// Prepare-produced candidate is Close/Publish-eligible.
	remote string
	branch string // fully qualified
	// owned is the exact directory path Prepare created; Close removes
	// this path even if the public Dir field was mutated by a caller.
	owned string
}

// Close removes the worktree Prepare created and owns. It never removes
// anything else; a candidate not produced by Prepare is refused.
func (c *Candidate) Close() error {
	if c == nil {
		return nil
	}
	if c.remote == "" || c.branch == "" || c.owned == "" {
		return errors.New("mergequeue: candidate not created by Prepare, refusing to remove")
	}
	if err := os.RemoveAll(c.owned); err != nil {
		return fmt.Errorf("mergequeue: remove candidate worktree: %w", err)
	}
	return nil
}

const (
	// Stable committer identity for every generated merge commit.
	committerName  = "clickvibe-mergequeue"
	committerEmail = "mergequeue@clickvibe.local"
	// slotPrefix hosts privately fetched refs inside temp repositories.
	slotPrefix = "refs/mergequeue/"
)

var (
	oidPattern = regexp.MustCompile(`\A[0-9a-fA-F]{40}\z|\A[0-9a-fA-F]{64}\z`)
	// matches the machine-readable porcelain rejection line:
	// "!\t<old>:<new>\t[rejected] (stale info)"
	staleInfoPattern  = regexp.MustCompile(`(?m)^!\t\S+\t\[rejected\] \(stale info\)$`)
	checkCurlError    = regexp.MustCompile(`^curl: \([0-9]+\) `)
	checkConnectError = regexp.MustCompile(`^Failed to connect to (\S+) port ([0-9]+)(?: after [0-9]+ ms)?: (?:Could not connect to server|Couldn't connect to server|Connection refused|Timeout was reached|Connection timed out)$`)
	// The via route identifies the proxy host. checkCurlViaRefusal is the
	// same refusal with the curl tool prefix; the prefix pins curl exit 7
	// (CURLE_COULDNT_CONNECT) so no other curl code can impersonate it.
	checkViaRefusal     = regexp.MustCompile(`^Failed to connect to \S+ port [0-9]+ via (\S+) after [0-9]+ ms: Could not connect to server$`)
	checkCurlViaRefusal = regexp.MustCompile(`^curl: \(7\) ` + strings.TrimPrefix(checkViaRefusal.String(), "^"))
	checkSOCKSReject    = regexp.MustCompile(`^User was rejected by the SOCKS5 server \([0-9]{1,3} [0-9]{1,3}\)\.$`)
	// CONNECT is a proxy-only request, so a tunnel failure names the proxy
	// hop in the same record as the failure. 407 is recoverable proxy
	// authentication; 5xx is a recoverable proxy-side gateway timeout
	// (curl 8.18 emits, for example, "curl: (7) CONNECT tunnel failed,
	// response 504"). The remaining legacy CONNECT spellings stay for older
	// toolchains. A 3xx or other 4xx response is not recoverable by
	// waiting and keeps the ordinary repair route.
	checkConnectTunnelFailure = regexp.MustCompile(`^(?:CONNECT tunnel failed, response (?:407|5[0-9]{2})|Received HTTP code (?:407|5[0-9]{2}) from proxy after CONNECT|Proxy CONNECT aborted|Proxy CONNECT timed out|Proxy CONNECT aborted due to timeout)$`)
)

func (g Git) validateChange(ctx context.Context, change GitChange, index int) error {
	if !strings.HasPrefix(change.Ref, "refs/heads/") {
		return fmt.Errorf("%w: change %d: ref %q must be a fully qualified refs/heads/... name", ErrInvalidChange, index, g.diagnostic(change.Ref))
	}
	cmd := g.command(ctx, "", "git", "check-ref-format", change.Ref)
	code, _, err := g.runGit(ctx, cmd, "check-ref-format")
	if err != nil {
		if code == 1 {
			return fmt.Errorf("%w: change %d: invalid source ref %q: %s", ErrInvalidChange, index, g.diagnostic(change.Ref), err)
		}
		return fail(err, "validate source ref for change %d", index)
	}
	if !validOID(change.Head) {
		return fmt.Errorf("%w: change %d: head %q is not a full commit SHA", ErrInvalidChange, index, g.diagnostic(change.Head))
	}
	return nil
}

// Prepare fetches the current base branch and every task ref in one bulk
// fetch into an isolated temp repository under Root, verifies each task
// ref still points at its exact Head, and builds an ordered chain of
// ordinary no-ff merges on top of the base. expectedBase, when non-empty,
// must match the fetched base or Prepare returns ErrBaseMoved. Unrelated
// histories fail without force. On any failure the temp repository is
// removed.
//
// With a repository named in the options, the temp repository first borrows
// the objects of that repository's bare cache, so the bulk fetch makes the
// remote send only what the cache lacks (see lendCache).
func (g Git) Prepare(ctx context.Context, remote, branch, expectedBase string, changes []GitChange, options ...PrepareOptions) (*Candidate, error) {
	qual, err := g.validateBranchContext(ctx, branch)
	if err != nil {
		return nil, err
	}
	if err := validateRemote(remote); err != nil {
		return nil, err
	}
	if expectedBase != "" && !validOID(expectedBase) {
		return nil, fmt.Errorf("mergequeue: expectedBase %q is not a full commit SHA", expectedBase)
	}
	for i, c := range changes {
		if err := g.validateChange(ctx, c, i); err != nil {
			return nil, err
		}
	}
	var opts PrepareOptions
	if len(options) > 0 {
		opts = options[0]
	}

	dir, err := g.newTempRepo(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(dir)
		}
	}()

	if opts.Repo != "" && g.OpenInspectionCache != nil {
		// The cache is an optimization on a budget of its own. Resolving it
		// waits on the repository lock, which a base fetch may hold for as
		// long as it runs, and that wait must not come out of the fetch
		// budget below. When the cache cannot be used in time the repository
		// is left as it was, the cause is logged, and the fetch downloads
		// everything, exactly as it would have without a cache.
		budget := g.lendCacheTimeout
		if budget <= 0 {
			budget = defaultLendCacheTimeout
		}
		lendCtx, cancel := context.WithTimeout(ctx, budget)
		// A cancelled candidate is not a missed cache: the fetch that follows
		// is about to fail for the same reason, and that failure is reported.
		if err := g.lendCache(lendCtx, opts.Repo, remote, dir); err != nil && ctx.Err() == nil {
			log.Printf("mergequeue: candidate prepared without the repository cache for %s: %s",
				github.SummarizeDiagnostic(opts.Repo), github.SummarizeDiagnostic(err.Error()))
		}
		cancel()
	}

	// One bulk fetch: the base plus every task ref into private slots.
	refspecs := []string{"+" + qual + ":" + slotPrefix + "base"}
	for i, c := range changes {
		refspecs = append(refspecs, "+"+c.Ref+":"+fmt.Sprintf("%schange%d", slotPrefix, i))
	}
	fetchCtx, stopFetch := context.WithTimeout(ctx, candidateCheckTimeout)
	_, err = g.fetch(fetchCtx, dir, remote, refspecs)
	stopFetch()
	if err != nil {
		if isMissingRemoteRef(err, qual) {
			return nil, missingTarget(qual)
		}
		// Only when the fetch failure explicitly reports one of the
		// submitted source refs missing, classify it as moved or deleted
		// without losing the fetch diagnostic for any other failure.
		for _, c := range changes {
			if !isMissingRemoteRef(err, c.Ref) {
				continue
			}
			if verr := g.Verify(ctx, remote, changes); verr != nil {
				var moved *ChangeMovedError
				if errors.As(verr, &moved) {
					return nil, verr
				}
			}
			break
		}
		return nil, fail(err, "fetch base and changes")
	}

	base, err := g.git(ctx, dir, "rev-parse", slotPrefix+"base")
	if err = fail(err, "resolve fetched base"); err != nil {
		return nil, err
	}
	base = strings.TrimSpace(base)
	if expectedBase != "" && !strings.EqualFold(base, expectedBase) {
		return nil, fmt.Errorf("mergequeue: base %s moved to %s: %w", expectedBase, base, ErrBaseMoved)
	}

	for i, c := range changes {
		actual, err := g.git(ctx, dir, "rev-parse", fmt.Sprintf("%schange%d", slotPrefix, i))
		if err = fail(err, "resolve fetched change"); err != nil {
			return nil, err
		}
		actual = strings.TrimSpace(actual)
		if !strings.EqualFold(actual, c.Head) {
			return nil, &ChangeMovedError{Index: i, Ref: c.Ref, Expected: c.Head, Actual: actual}
		}
	}

	if _, err := g.git(ctx, dir, "checkout", "--quiet", "--detach", base); err != nil {
		return nil, fail(err, "checkout base")
	}

	head := base
	for i, c := range changes {
		if strings.EqualFold(head, c.Head) {
			continue
		}
		// Skip duplicate no-op merges: an already-merged ancestor.
		if code, err := g.gitCode(ctx, dir, "merge-base", "--is-ancestor", c.Head, head); err == nil && code == 0 {
			continue
		} else if err != nil {
			return nil, fail(err, "check ancestry of change %d", i)
		}
		if err := g.merge(ctx, dir, i, c); err != nil {
			return nil, err
		}
		out, err := g.git(ctx, dir, "rev-parse", "HEAD")
		if err = fail(err, "resolve merged head"); err != nil {
			return nil, err
		}
		head = strings.TrimSpace(out)
	}

	ok = true
	return &Candidate{Dir: dir, Base: base, Head: head, remote: remote, branch: qual, owned: dir}, nil
}

// Verify performs one read-only ls-remote over the exact task refs and
// reports a *ChangeMovedError (zero-based index, Actual empty when the ref
// is absent) for the first missing or moved ref. A nil result proves every
// ref still points at its expected Head.
func (g Git) Verify(ctx context.Context, remote string, changes []GitChange) error {
	if err := validateRemote(remote); err != nil {
		return err
	}
	for i, c := range changes {
		if err := g.validateChange(ctx, c, i); err != nil {
			return err
		}
	}
	if len(changes) == 0 {
		return nil
	}
	args := make([]string, 0, len(changes)+3)
	args = append(args, "ls-remote", "--refs", "--", remote)
	for _, c := range changes {
		args = append(args, c.Ref)
	}
	readCtx, stopRead := context.WithTimeout(ctx, publishRefReadTimeout)
	defer stopRead()
	out, err := g.gitRead(readCtx, g.refAttemptTimeout(), "", args...)
	if err != nil {
		return fail(err, "list remote refs")
	}
	tips := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, found := strings.Cut(strings.TrimSpace(line), "\t")
		if !found {
			continue
		}
		tips[strings.TrimSpace(ref)] = strings.TrimSpace(sha)
	}
	for i, c := range changes {
		actual, present := tips[c.Ref]
		if !present || !strings.EqualFold(actual, c.Head) {
			return &ChangeMovedError{Index: i, Ref: c.Ref, Expected: c.Head, Actual: actual}
		}
	}
	return nil
}

// merge applies one change as an ordinary no-ff merge commit with a fixed
// identity, a message derived from the source object SHA, signing and the
// editor disabled, and both author and committer dates set deterministically
// to one second after the newest parent commit timestamp. Conflicts are
// classified via actual unmerged index entries only.
func (g Git) merge(ctx context.Context, dir string, index int, c GitChange) error {
	parentEpoch, err := g.maxParentEpoch(ctx, dir, "HEAD", c.Head)
	if err != nil {
		return err
	}
	stamp := strconv.FormatInt(parentEpoch+1, 10)
	dateEnv := []string{
		"GIT_AUTHOR_DATE=@" + stamp,
		"GIT_COMMITTER_DATE=@" + stamp,
		"GIT_AUTHOR_NAME=" + committerName,
		"GIT_AUTHOR_EMAIL=" + committerEmail,
		"GIT_COMMITTER_NAME=" + committerName,
		"GIT_COMMITTER_EMAIL=" + committerEmail,
	}
	_, err = g.gitEnv(ctx, dir, dateEnv, []string{
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.editor=:",
		"merge", "--no-ff", "--no-edit",
		"-m", "Merge " + c.Head, c.Head,
	})
	if err == nil {
		return nil
	}
	// Distinguish genuine conflicts (unmerged index entries) from unrelated
	// Git failures such as unrelated histories.
	if code, uerr := g.gitCode(ctx, dir, "ls-files", "--unmerged"); uerr == nil && code == 0 {
		if entries, lerr := g.git(ctx, dir, "ls-files", "--unmerged"); lerr == nil && strings.TrimSpace(entries) != "" {
			return &ConflictError{Index: index, Err: ErrMergeConflict, Detail: err.Error()}
		}
	}
	if code, ancestryErr := g.gitCode(ctx, dir, "merge-base", "HEAD", c.Head); ancestryErr == nil && code == 1 {
		return fmt.Errorf("%w: change %d has no common Git ancestor with the integration candidate: %s",
			ErrInvalidChange, index, err.Error())
	}
	return fail(err, "merge change %d", index)
}

// maxParentEpoch returns the newest committer epoch among the given
// commits, all of which exist locally.
func (g Git) maxParentEpoch(ctx context.Context, dir string, commits ...string) (int64, error) {
	args := append([]string{"show", "-s", "--format=%ct"}, commits...)
	out, err := g.git(ctx, dir, args...)
	if err = fail(err, "read parent commit timestamps"); err != nil {
		return 0, err
	}
	max := int64(0)
	for _, line := range strings.Fields(out) {
		v, perr := strconv.ParseInt(line, 10, 64)
		if perr != nil {
			return 0, fmt.Errorf("mergequeue: parse commit timestamp %q: %w", line, perr)
		}
		if v > max {
			max = v
		}
	}
	return max, nil
}

// Publish verifies the candidate exactly, proves the expected SHA is an
// ancestor of Candidate.Head, and performs one conditional push with the
// expected base as the CAS lease, shipping the exact Candidate.Head. The
// expected SHA may be the just-published verified prefix chosen by the
// coordinator; it is proven locally, not assumed to be Candidate.Base.
// A remote tip already equal to Candidate.Head is a safe no-op success.
// A rejected write with proven stale info, or a read confirming the target
// moved away from the expected SHA, reports ErrBaseMoved. Any other write
// failure wraps ErrPublishUnknown with a bounded redacted reason. The
// remote write is never rerun.
func (g Git) Publish(ctx context.Context, remote, branch string, candidate *Candidate) error {
	qual, err := g.validateBranchContext(ctx, branch)
	if err != nil {
		return err
	}
	if err := validateRemote(remote); err != nil {
		return err
	}
	if candidate == nil || candidate.remote == "" || candidate.branch == "" {
		return errors.New("mergequeue: candidate not created by Prepare")
	}
	if candidate.remote != remote || candidate.branch != qual {
		return fmt.Errorf("mergequeue: candidate is bound to a different destination; refusing to publish to %s", safeTarget(qual))
	}
	if !validOID(candidate.Base) || !validOID(candidate.Head) {
		return errors.New("mergequeue: candidate SHAs are not full commit SHAs")
	}

	// Guard exact candidate HEAD plus checked ancestry, all local reads.
	actual, err := g.git(ctx, candidate.Dir, "rev-parse", "HEAD")
	if err != nil {
		return fail(err, "verify candidate worktree")
	}
	if !strings.EqualFold(strings.TrimSpace(actual), candidate.Head) {
		return fmt.Errorf("mergequeue: candidate worktree HEAD %s differs from prepared head %s",
			strings.TrimSpace(actual), candidate.Head)
	}
	if code, err := g.gitCode(ctx, candidate.Dir, "merge-base", "--is-ancestor", candidate.Base, candidate.Head); err != nil {
		return fail(err, "prove base ancestry")
	} else if code != 0 {
		return fmt.Errorf("mergequeue: candidate head %s does not contain base %s", candidate.Head, candidate.Base)
	}

	// Read-only preflight: a remote tip already at Candidate.Head is a
	// definitive already-published success (no write); a tip differing from
	// the expected SHA is a proven move (no write). The write's CAS remains
	// authoritative afterwards.
	readCtx, stopRead := context.WithTimeout(ctx, publishRefReadTimeout)
	tip, err := g.remoteTip(readCtx, remote, qual)
	stopRead()
	if err != nil {
		return fail(err, "read remote branch")
	}
	if tip == "" {
		return missingTarget(qual)
	}
	if strings.EqualFold(tip, candidate.Head) {
		return nil
	}
	if !strings.EqualFold(tip, candidate.Base) {
		return fmt.Errorf("mergequeue: remote %s now %s, expected %s: %w", safeTarget(qual), tip, candidate.Base, ErrBaseMoved)
	}

	// One conditional write: explicit expected old branch SHA plus the exact
	// candidate head; no force, so a non-ancestor update is refused remotely.
	// The push runs on the remaining publish budget, never less than
	// publishWriteTimeout.
	_, err = g.git(ctx, candidate.Dir,
		"-c", "commit.gpgsign=false",
		"push", "--porcelain", "--force-with-lease="+qual+":"+candidate.Base,
		remote, candidate.Head+":"+qual)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("mergequeue: publish %s: %w: %w", safeTarget(qual), ErrPublishUnknown, fail(err, "conditional push"))
	}
	var ge *gitError
	if errors.As(err, &ge) && staleInfoPattern.MatchString(ge.stdout) {
		return fmt.Errorf("mergequeue: remote %s rejected stale base %s: %w", safeTarget(qual), candidate.Base, ErrBaseMoved)
	}
	// The outcome of any other failed push is unknown as well. The class of
	// the failure rides along as information only: this write is reconciled
	// before anything is replayed, whatever its class.
	publishErr := fmt.Errorf("mergequeue: publish %s: %w: %s", safeTarget(qual), ErrPublishUnknown, err.Error())
	if class, ok := gitexec.FailureClassOf(err); ok {
		return gitexec.WithFailureClass(publishErr, class)
	}
	return publishErr
}

// errInspectBudgetExhausted reports a read ladder that overran the whole
// probe budget. Like each of its attempts, a remote read that ran out of its
// budget resolves by waiting, so the error carries the waitable class.
func errInspectBudgetExhausted() error {
	return gitexec.WaitableDeadline(fmt.Errorf(
		"mergequeue: read remote branch: total budget %s exhausted: %w", inspectProbeTimeout, context.DeadlineExceeded))
}

// InspectOptions tunes one Inspect call. The zero value keeps the
// compatibility behavior of an isolated temporary repository.
type InspectOptions struct {
	// Repo identifies the configured repository whose bare cache should be
	// used. The cache resolver verifies the binding to the exact remote.
	Repo string
	// FetchTimeout bounds the target fetch including retries. Zero uses
	// the default; parent cancellation always wins.
	FetchTimeout time.Duration
}

const (
	// Candidate transfer and checks share this budget in the queue.
	candidateCheckTimeout = 20 * time.Minute
	// One remote ref read (ls-remote) keeps a two-minute attempt: a slow but
	// healthy route answers in tens of seconds, and a shorter attempt cut off
	// requests that were about to succeed. A stalled route no longer waits
	// that long: the shared transport stall ends it with concrete waitable
	// evidence, and the bounded ladder below retries on a fresh connection;
	// the attempt deadline stays only as the backstop for hangs the
	// transport cannot observe, such as a blackhole connect.
	remoteRefAttemptTimeout = 2 * time.Minute
	// remoteRefReadBudget fits the whole bounded read ladder, three attempts,
	// with the default backoff and the pipe wait after each canceled attempt.
	// A budget equal to one attempt makes both deadlines coincide, so the
	// timeout retry can never fire.
	remoteRefReadBudget = 3*remoteRefAttemptTimeout + 10*time.Second
	// Each publish preflight read, source ref verification and the tip check
	// before the conditional write, gets a budget of its own.
	publishRefReadTimeout = remoteRefReadBudget
	// publishWriteTimeout is what publishTimeout reserves for the conditional
	// push after the pre-write tip read. It is a floor, not a bound: the push
	// runs on whatever the publish budget has left, so it always gets a full
	// attempt and, where the read was quick, may take longer. A write that is
	// still progressing is not cut off at the reservation, only when the
	// whole publish budget runs out, because its killed outcome is unknown
	// and has to be reconciled.
	publishWriteTimeout = remoteRefAttemptTimeout
	// publishTimeout holds the pre-write tip read, the short local reads
	// around it, and the push's reserved attempt.
	publishTimeout = remoteRefReadBudget + publishWriteTimeout + 2*time.Second

	// inspectProbeTimeout bounds the initial ls-remote probe including its
	// internal read retries. It matches the read budget, which already covers
	// the whole ladder, so a ladder that times out three times reports its
	// last attempt; the budget path stays for a ladder that overruns it.
	inspectProbeTimeout = remoteRefReadBudget
	// inspectTransferTimeout is the default bound for the target fetch,
	// including retries.
	inspectTransferTimeout = time.Hour
	// inspectLockPoll is the polling interval for the cross-process
	// per-target inspection lock.
	inspectLockPoll = 100 * time.Millisecond
)

// Inspect reports the current remote tip of branch plus whether the exact
// candidate is the tip itself or an ancestor of it. Fetches request only the
// target branch. A configured bare cache supplies the history when its object
// format matches the remote; incomplete evidence is returned as an error.
func (g Git) Inspect(ctx context.Context, remote, branch, candidateHead string, options ...InspectOptions) (string, bool, error) {
	qual, err := g.validateBranchContext(ctx, branch)
	if err != nil {
		return "", false, err
	}
	if err := validateRemote(remote); err != nil {
		return "", false, err
	}
	if candidateHead != "" && !validOID(candidateHead) {
		return "", false, fmt.Errorf("mergequeue: candidateHead %q is not a full commit SHA", candidateHead)
	}
	if err := ctx.Err(); err != nil {
		return "", false, fmt.Errorf("mergequeue: inspect canceled: %w", err)
	}

	// One cheap read first, bounded to its own probe context including the
	// internal read retries: a tip already at the candidate (or an absent
	// branch) needs no transfer; only a differing tip justifies fetching
	// for ancestry.
	probeCtx, stopProbe := context.WithTimeout(ctx, inspectProbeTimeout)
	tip, err := g.remoteTip(probeCtx, remote, qual)
	budgetExhausted := probeCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	stopProbe()
	if err != nil {
		if budgetExhausted && errors.Is(err, context.DeadlineExceeded) {
			return "", false, errInspectBudgetExhausted()
		}
		return "", false, fail(err, "read remote branch")
	}
	if candidateHead == "" {
		// Tip-only inspection: report the current remote branch tip.
		return tip, false, nil
	}
	if strings.EqualFold(tip, candidateHead) {
		return tip, true, nil
	}
	if tip == "" {
		return tip, false, nil
	}

	var opts InspectOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.FetchTimeout <= 0 {
		opts.FetchTimeout = inspectTransferTimeout
	}
	if opts.Repo != "" {
		return g.inspectWithCache(ctx, opts, remote, qual, tip, candidateHead)
	}
	return g.inspectTemporary(ctx, remote, qual, candidateHead, opts.FetchTimeout)
}

// inspectTemporary is the compatibility path: an isolated temporary repo
// that is always discarded. SHA-256 re-initialization is safe here because
// nothing persists.
func (g Git) inspectTemporary(ctx context.Context, remote, qual, candidateHead string, fetchTimeout time.Duration) (string, bool, error) {
	dir, err := g.newTempRepo(ctx)
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(dir)

	fetchCtx, stopFetch := context.WithTimeout(ctx, fetchTimeout)
	_, err = g.fetch(fetchCtx, dir, remote, []string{"+" + qual + ":" + slotPrefix + "inspect"})
	stopFetch()
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && isMissingRemoteRef(err, qual) {
			return "", false, nil
		}
		return "", false, fail(err, "fetch inspection target")
	}
	localTip, err := g.git(ctx, dir, "rev-parse", slotPrefix+"inspect")
	if err = fail(err, "resolve inspected tip"); err != nil {
		return "", false, err
	}
	tip := strings.TrimSpace(localTip)

	// Batch-check the candidate head against the locally fetched history;
	// a missing object means the candidate is not merged and is never
	// fetched from the remote.
	if present, err := g.commitPresent(ctx, dir, candidateHead); err != nil {
		return "", false, err
	} else if !present {
		return tip, false, nil
	}
	code, err := g.gitCode(ctx, dir, "merge-base", "--is-ancestor", candidateHead, tip)
	if err != nil {
		return "", false, fail(err, "check candidate ancestry")
	}
	return tip, code == 0, nil
}

// commitPresent reports whether the exact commit object exists locally,
// via one read-only cat-file --batch-check.
func (g Git) commitPresent(ctx context.Context, dir, sha string) (bool, error) {
	cmd := g.command(ctx, dir, "git", "cat-file", "--batch-check")
	cmd.Stdin = strings.NewReader(sha + "\n")
	_, out, err := g.runGit(ctx, cmd, "cat-file")
	if err != nil {
		return false, fail(err, "check candidate presence")
	}
	return !strings.Contains(out, " missing"), nil
}

// Check runs the shell command inside the candidate worktree and fails on
// canceled checks, failed checks, tracked changes to the index or worktree,
// or a HEAD mutation. Untracked build output is allowed. Ordinary check
// failures carry a typed, secret-redacted summary and a bounded sanitized
// tail for the coordinator's stored diagnostics; when late chatter has
// pushed the first stderr record out of the tail window, a bounded capture
// of that record recovers the early actionable cause. Recognized proxy
// failures and context cancellation are reported separately so the
// coordinator can preserve the queued change.
func (g Git) Check(ctx context.Context, c *Candidate, command string) error {
	if c == nil || c.remote == "" || c.branch == "" || c.Dir == "" {
		return errors.New("mergequeue: candidate not created by Prepare")
	}
	if !validOID(c.Head) {
		return errors.New("mergequeue: candidate head is not a full commit SHA")
	}
	if strings.TrimSpace(command) == "" {
		return errors.New("mergequeue: check command is empty")
	}

	cmd := g.command(ctx, c.Dir, "/bin/sh", "-c", command)
	var out checkOutput
	capture := &checkCapture{out: &out}
	match := proxyDiagMatcher(g.Proxy.URL)
	early := &checkEarlyRecord{}
	stdout := checkOutputStream{capture: capture, scan: proxyScan{match: match}}
	stderr := checkOutputStream{capture: capture, scan: proxyScan{match: match}, early: early}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mergequeue: check canceled: %w", err)
	}
	failed := func(cause string) error {
		redactor := newCheckRedactor(cmd.Env, c.remote)
		// Select the summary from the sanitized capture before applying the
		// file's byte budget, since replacements can expand dense output.
		safe := redactor.redact(out.completeLines())
		if cause == "" {
			exit := redactor.redact(checkProcessCause(runErr))
			var streamTails string
			if out.full && stdout.tail.size > 0 && stderr.tail.size > 0 {
				// The pipe readers can drain out of order or split a
				// record. Rank their complete records independently of
				// which bytes survived in the shared tail.
				streamTails = redactor.redact(stdout.tail.terminatedLines()) + "\n" +
					redactor.redact(stderr.tail.terminatedLines())
			}
			cause = selectCheckSummary(safe, out.full, redactor.redact(early.kept), exit, streamTails)
			if cause == "" {
				cause = redactor.redact(checkProcessCause(runErr) + " (no usable output)")
			}
		} else {
			cause = redactor.redact(cause)
		}
		cause = boundCheckSummary(strings.Join(strings.Fields(cause), " "))
		return &checkFailure{summary: cause, tail: utf8Tail(safe, checkOutputLimit)}
	}
	if runErr != nil {
		// Run has finished copying both streams. Complete matches take
		// precedence over records that only become complete at EOF.
		capture.mu.Lock()
		if capture.detail == "" {
			capture.detail = stderr.scan.endRecord()
		}
		if capture.detail == "" {
			capture.detail = stdout.scan.endRecord()
		}
		detail := capture.detail
		capture.mu.Unlock()
		if detail != "" {
			// The recognized proxy record is the evidence the shared
			// classifier reads, so the class is the one every other Git path
			// reports for the same record: proxy authentication needs a
			// human, while a refused connection, a cut tunnel or a gateway
			// answer resolves by waiting. The route is the same for all.
			// A record proxyDiagMatcher accepts must therefore be one the
			// classifier knows: an unknown one would leave the change queued
			// and still report the deterministic class.
			return gitexec.ClassifyFailure(fmt.Errorf("%w: %s", errCheckProxy, g.commandCause(runErr.Error(), detail)), detail)
		}
		return failed("")
	}

	head, err := g.git(ctx, c.Dir, "rev-parse", "HEAD")
	if ctx.Err() != nil {
		return fmt.Errorf("mergequeue: check canceled: %w", ctx.Err())
	}
	if err != nil {
		return failed("verify HEAD: " + checkGitCause(err))
	}
	if !strings.EqualFold(strings.TrimSpace(head), c.Head) {
		return failed(fmt.Sprintf("check mutated HEAD from %s to %s", c.Head, strings.TrimSpace(head)))
	}
	status, err := g.git(ctx, c.Dir, "status", "--porcelain", "--untracked-files=no")
	if ctx.Err() != nil {
		return fmt.Errorf("mergequeue: check canceled: %w", ctx.Err())
	}
	if err != nil {
		return failed("verify tracked state: " + checkGitCause(err))
	}
	if strings.TrimSpace(status) != "" {
		first, _, _ := strings.Cut(status, "\n")
		return failed("check modified tracked state: " + first)
	}
	return nil
}

// resetCandidate restores the candidate's tracked index and worktree to
// its exact prepared HEAD after a failed check, so a revalidation under a
// newer command observes the prepared content instead of the failed run's
// leftovers. HEAD never moves and untracked output stays; Close still
// removes only the worktree Prepare owns.
func (g Git) resetCandidate(ctx context.Context, c *Candidate) error {
	if c == nil || c.remote == "" || c.branch == "" || c.Dir == "" {
		return errors.New("mergequeue: candidate not created by Prepare")
	}
	resetCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if _, err := g.git(resetCtx, c.Dir, "reset", "--hard", "HEAD"); err != nil {
		return fail(err, "restore candidate worktree")
	}
	return nil
}

// checkEarlyRecordLimit bounds the retained first stderr record.
const checkEarlyRecordLimit = 1024

// checkEarlyRecord keeps the first bounded, complete stderr record so an
// actionable early cause can still be recovered when late teardown chatter
// pushes it out of the tail window. Records longer than the bound are
// discarded whole: a clipped record could split a credential before
// redaction. Framing stays inside the stderr stream, so a partial stdout
// record can never complete an stderr cause, and a trailing partial stderr
// record is never finalized. Once a private-key BEGIN or END marker appears
// before any retained line (even obscured by terminal escapes), the fallback
// disarms entirely: a following body line would carry no framing a redactor
// can recognize, so chatter must never promote it.
type checkEarlyRecord struct {
	line      []byte
	kept      string
	oversized bool
	disarmed  bool
}

func (e *checkEarlyRecord) scan(p []byte) {
	if e.disarmed {
		return
	}
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if !e.oversized {
			if len(e.line)+len(part) > checkEarlyRecordLimit {
				e.oversized = true
				e.line = e.line[:0]
			} else {
				e.line = append(e.line, part...)
			}
		}
		if !complete {
			return
		}
		e.endRecord()
		if e.kept != "" || e.disarmed {
			return
		}
		p = rest
	}
}

func (e *checkEarlyRecord) endRecord() {
	if e.kept == "" && !e.oversized {
		record := strings.TrimSpace(printableDiagnostic(string(e.line)))
		switch {
		case privateKeyBegin.MatchString(record) || orphanedPrivateKeyEnd.MatchString(record):
			e.disarmed = true
		case record != "" && !genericFailure.MatchString(record):
			e.kept = record
		}
	}
	e.line = e.line[:0]
	e.oversized = false
}

// checkCapture serializes the stdout and stderr copy goroutines behind the
// shared sanitized tail capture plus the first complete proxy match between
// streams. Each checkOutputStream keeps an independent scanner, so a record
// interrupted in one stream cannot be completed by the other; recognized
// diagnostics finalize at record boundaries during the run or at EOF in
// Check.
type checkCapture struct {
	out    *checkOutput
	mu     sync.Mutex
	detail string
}

type checkOutputStream struct {
	capture *checkCapture
	scan    proxyScan
	tail    checkOutput
	early   *checkEarlyRecord // stderr only: bounded first-record recovery
}

func (s *checkOutputStream) Write(p []byte) (int, error) {
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	if s.capture.detail == "" {
		_, _ = s.scan.Write(p)
		s.capture.detail = s.scan.detail
	}
	if s.early != nil && s.early.kept == "" {
		s.early.scan(p)
	}
	_, _ = s.tail.Write(p)
	return s.capture.out.Write(p)
}

// proxyDiagMatcher extracts a network failure cause when a proxy is configured.
func proxyDiagMatcher(proxyURL string) func(string) string {
	proxy, err := url.Parse(proxyURL)
	if err != nil || proxy.Hostname() == "" {
		return nil
	}
	host := proxy.Hostname()
	port := proxy.Port()
	if port == "" {
		switch proxy.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		}
	}
	socks := proxy.Scheme == "socks5" || proxy.Scheme == "socks5h"
	return func(line string) string {
		var detail string
		gitFramed := false
		if rest, ok := strings.CutPrefix(line, "fatal: unable to access '"); ok {
			_, detail, _ = strings.Cut(rest, "': ")
			gitFramed = true
		} else if prefix := checkCurlError.FindString(line); prefix != "" {
			detail = strings.TrimPrefix(line, prefix)
		}
		// A generic curl connect timeout carries no route evidence: verified
		// with curl 8.18, a bypassed direct TLS stall, a direct blackhole
		// connect, and a hung proxy CONNECT all emit the identical record
		// "curl: (28) Connection timed out after N milliseconds", and the
		// check runner only sees the child's output, never its sockets. An
		// ambiguous timeout is therefore an ordinary check failure: repair
		// is always recoverable, while keeping a direct failure queued
		// would stall the queue on a healthy network. Only the
		// route-attributed proxy diagnostics below preserve the queued
		// delivery for resume.
		if checkConnectTunnelFailure.MatchString(detail) {
			return detail
		}
		if unresolvedHost, ok := strings.CutPrefix(detail, "Could not resolve proxy: "); ok &&
			strings.EqualFold(unresolvedHost, host) {
			return detail
		}
		if match := checkConnectError.FindStringSubmatch(detail); match != nil &&
			strings.EqualFold(strings.Trim(match[1], "[]"), host) && match[2] == port {
			return detail
		}
		// The via route identifies the proxy host. The printed port belongs
		// to the destination, so this diagnostic cannot distinguish proxies
		// that use different ports on the same host. Git 2.53 (libcurl 8.18)
		// reports the identical refusal wrapped in a fatal diagnostic with
		// exit 128 and no curl prefix, so the same detail matches there,
		// while a curl-framed line still requires exit code 7.
		via := ""
		if route := checkCurlViaRefusal.FindStringSubmatch(line); route != nil {
			via = route[1]
		} else if gitFramed {
			if route := checkViaRefusal.FindStringSubmatch(detail); route != nil {
				via = route[1]
			}
		}
		if via != "" && (strings.EqualFold(via, host) ||
			strings.Contains(host, ":") && strings.EqualFold(via, "["+host+"]")) {
			return detail
		}
		if socks && checkSOCKSReject.MatchString(detail) {
			return detail
		}
		return ""
	}
}

// proxyScan finds the first matching bounded record in one stream.
// Oversized records are discarded through their next boundary.
type proxyScan struct {
	match     func(string) string
	line      []byte
	oversized bool
	detail    string
}

func (s *proxyScan) Write(p []byte) (int, error) {
	n := len(p)
	if s.match == nil || s.detail != "" {
		return n, nil
	}
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if !s.oversized {
			if len(part) > checkOutputLimit-len(s.line) {
				s.oversized = true
				s.line = s.line[:0]
			} else {
				s.line = append(s.line, part...)
			}
		}
		if !complete {
			break
		}
		s.endRecord()
		if s.detail != "" {
			break
		}
		p = rest
	}
	return n, nil
}

// endRecord handles a newline or EOF, dropping any oversized record.
func (s *proxyScan) endRecord() string {
	if s.detail == "" && s.match != nil && !s.oversized && len(s.line) != 0 {
		s.detail = s.match(strings.TrimSpace(string(s.line)))
	}
	s.line = s.line[:0]
	s.oversized = false
	return s.detail
}

// internal helpers -----------------------------------------------------------

// newTempRepo creates an isolated temp repository rooted at Git.Root with
// a clean template and no local hooks; operator config and credential
// helpers stay available.
func (g Git) newTempRepo(ctx context.Context) (string, error) {
	if g.Root == "" {
		return "", errors.New("mergequeue: Git.Root must be set")
	}
	if err := os.MkdirAll(g.Root, 0o700); err != nil {
		return "", fmt.Errorf("mergequeue: create root: %w", err)
	}
	dir, err := os.MkdirTemp(g.Root, "mergequeue-")
	if err != nil {
		return "", fmt.Errorf("mergequeue: create temp repo: %w", err)
	}
	if _, err := g.git(ctx, dir, "init", "--quiet"); err != nil {
		os.RemoveAll(dir)
		return "", fail(err, "init temp repo")
	}
	if _, err := g.git(ctx, dir, "config", "core.hooksPath", "/dev/null"); err != nil {
		os.RemoveAll(dir)
		return "", fail(err, "disable local hooks")
	}
	return dir, nil
}

// fetch runs one bulk fetch under a bounded read retry. Attempts carry no
// fixed cutoff of their own: the transport stall (command env) ends a
// transfer that has stopped moving with concrete waitable evidence, and a
// transfer that keeps moving runs for the caller's whole phase budget, so
// the same point is never cut twice. Non-HTTP transports have no stall
// mechanism; their hangs run to the phase budget and resolve through the
// waitable pause instead of an in-budget retry. When the remote turns out
// to use a SHA-256 object store, the fresh repo is re-inited in that
// format once before the next attempt; transient network failures share
// the same retry budget. It is only valid on freshly created temp
// repositories.
func (g Git) fetch(ctx context.Context, dir, remote string, refspecs []string) (string, error) {
	args := append([]string{"fetch", "--no-tags", remote}, refspecs...)
	var out string
	reinited := false
	pendingReinit := false
	err := gitexec.RetryReadWithAttemptTimeout(ctx, 0, nil, func(attemptCtx context.Context, _ int) (bool, error) {
		if pendingReinit {
			pendingReinit = false
			reinited = true
			if rerr := g.reinitSHA256(ctx, dir); rerr != nil {
				return false, rerr
			}
		}
		o, ferr := g.git(attemptCtx, dir, args...)
		if ferr == nil {
			out = o
			return false, nil
		}
		var ge *gitError
		if errors.As(ferr, &ge) && !ge.stderrTruncated {
			if strings.Contains(ge.stderr, "mismatched algorithms") && !reinited {
				pendingReinit = true
				return true, ferr
			}
			if ge.code > 0 && gitexec.IsTransientReadFailure(ge.stderr) {
				return true, ferr
			}
		}
		return false, ferr
	})
	return out, err
}

// reinitSHA256 rebuilds a fresh temp repository in SHA-256 object format
// with the same no-hooks setup as newTempRepo.
func (g Git) reinitSHA256(ctx context.Context, dir string) error {
	if rerr := os.RemoveAll(dir); rerr != nil {
		return fmt.Errorf("mergequeue: re-init for sha256: %w", rerr)
	}
	if merr := os.MkdirAll(dir, 0o700); merr != nil {
		return fmt.Errorf("mergequeue: re-init for sha256: %w", merr)
	}
	if _, ierr := g.git(ctx, dir, "init", "--quiet", "--object-format=sha256"); ierr != nil {
		return fail(ierr, "init temp repo as sha256")
	}
	if _, herr := g.git(ctx, dir, "config", "core.hooksPath", "/dev/null"); herr != nil {
		return fail(herr, "disable local hooks")
	}
	return nil
}

// remoteTip reads the remote branch tip via a read-only ls-remote. An
// absent branch returns an empty tip.
func (g Git) remoteTip(ctx context.Context, remote, qual string) (string, error) {
	out, err := g.gitRead(ctx, g.refAttemptTimeout(), "", "ls-remote", remote, qual)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, found := strings.Cut(strings.TrimSpace(line), "\t")
		if !found || ref != qual {
			continue
		}
		return strings.TrimSpace(sha), nil
	}
	return "", nil
}

func (g Git) refAttemptTimeout() time.Duration {
	if g.refReadAttemptTimeout > 0 {
		return g.refReadAttemptTimeout
	}
	return remoteRefAttemptTimeout
}

// git runs one noninteractive git command without hooks and returns stdout.
func (g Git) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := g.gitEnv(ctx, dir, nil, args)
	return out, err
}

// gitRead runs one read-only git command under the shared bounded retry.
// A per-attempt timeout applies alongside the existing retry of
// nonzero exits classified as transient from complete, untruncated stderr.
// Parent cancellation and permanent failures surface immediately.
func (g Git) gitRead(ctx context.Context, attemptTimeout time.Duration, dir string, args ...string) (string, error) {
	var out string
	err := gitexec.RetryReadWithAttemptTimeout(ctx, attemptTimeout, nil, func(attemptCtx context.Context, _ int) (bool, error) {
		o, ferr := g.git(attemptCtx, dir, args...)
		if ferr == nil {
			out = o
			return false, nil
		}
		var ge *gitError
		if errors.As(ferr, &ge) && ge.code > 0 && !ge.stderrTruncated &&
			gitexec.IsTransientReadFailure(ge.stderr) {
			return true, ferr
		}
		return false, ferr
	})
	return out, err
}

// gitCode runs one git command and reports its exit code. Exit 1 is an
// ordinary "false" result for plumbing such as merge-base --is-ancestor;
// any other failure is an error.
func (g Git) gitCode(ctx context.Context, dir string, args ...string) (int, error) {
	code, _, err := g.gitCodeAll(ctx, dir, nil, args)
	if err == nil {
		return code, nil
	}
	var ge *gitError
	if errors.As(err, &ge) && ge.code == 1 {
		return 1, nil
	}
	return code, err
}

func (g Git) gitEnv(ctx context.Context, dir string, extraEnv, args []string) (string, error) {
	_, out, err := g.gitCodeAll(ctx, dir, extraEnv, args)
	return out, err
}

func (g Git) gitCodeAll(ctx context.Context, dir string, extraEnv, args []string) (int, string, error) {
	full := append([]string{"-c", "gc.auto=0"}, args...)
	cmd := g.command(ctx, dir, "git", full...)
	cmd.Env = append(cmd.Env, extraEnv...)
	return g.runGit(ctx, cmd, gitVerb(args))
}

func (g Git) runGit(ctx context.Context, cmd *exec.Cmd, verb string) (int, string, error) {
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	var stderr checkOutput
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return 0, stdout.String(), nil
	}
	// Only complete lines are retained; an overflowed capture is flagged so
	// an uncertain stderr is never used as retry evidence, and raw output is
	// never exposed past the bounded, redacted cause below.
	ge := &gitError{stderr: stderr.completeLines(), stderrTruncated: stderr.full,
		stdout: stdout.String(), code: -1, verb: verb}
	if err := ctx.Err(); err != nil {
		ge.cause = fmt.Errorf("git %s canceled: %w", verb, err)
		ge.endedByDeadline = errors.Is(err, context.DeadlineExceeded)
		return ge.code, stdout.String(), ge
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		ge.code = exit.ExitCode()
	}
	output := ge.stderr
	if verb == "push" && strings.TrimSpace(ge.stdout) != "" {
		// Porcelain push can report the actual rejection on stdout.
		output = ge.stdout + "\n" + output
	} else if strings.TrimSpace(output) == "" {
		output = ge.stdout
	}
	ge.cause = fmt.Errorf("git %s: %s", verb, g.commandCause(runErr.Error(), output))
	ge.evidence = output
	return ge.code, stdout.String(), ge
}

func (g Git) command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	var cmd *exec.Cmd
	if name == "git" {
		// The shared execution layer already owns process-group setup,
		// bounded wait and cancellation for git children.
		cmd = gitexec.Command(ctx, args...)
	} else {
		cmd = exec.CommandContext(ctx, name, args...)
		sysproc.SetProcessGroup(cmd)
		cmd.WaitDelay = 2 * time.Second
		cmd.Cancel = func() error {
			err := sysproc.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, sysproc.ErrProcessAbsent) {
				return os.ErrProcessDone
			}
			return err
		}
	}
	cmd.Dir = dir
	env := append(checkEnv(), gitIdentEnv()...)
	if name == "git" && gitexec.IsRemoteVerb(gitVerb(args)) {
		// The shared transport stall: a transfer that stops moving aborts
		// itself with concrete waitable evidence instead of running to a
		// fixed cutoff. Local verbs ignore the configuration.
		env = append(env, gitexec.TransportStallEnv(g.stall())...)
	}
	cmd.Env = g.Proxy.ApplyEnv(env)
	return cmd
}

// stall returns the sustained lack of progress one Git transfer tolerates.
func (g Git) stall() time.Duration {
	if g.transportStall > 0 {
		return g.transportStall
	}
	return gitexec.DefaultTransportStall
}

// gitError retains raw captures for Git result classification within the
// adapter. Its cause is safe to return to callers.
type gitError struct {
	cause           error
	code            int // process exit code, -1 when unavailable
	stdout          string
	stderr          string // bounded complete lines, adapter-internal only
	stderrTruncated bool   // capture overflowed: stderr is not trustworthy evidence
	verb            string // Git subcommand the failure belongs to
	endedByDeadline bool   // the context deadline ended the command
	evidence        string // the same record the cause was built from
}

func (e *gitError) Error() string { return e.cause.Error() }

func (e *gitError) Unwrap() error { return e.cause }

// FailureClass reports the external-failure class the command's own
// record proves. A remote command a deadline ended resolves by waiting;
// cancellation carries no evidence. An exit failure with an untruncated
// capture reads the same evidence the cause was built from, so the class
// can never contradict the reported cause; a truncated capture proves
// nothing.
func (e *gitError) FailureClass() (gitexec.FailureClass, bool) {
	if e.endedByDeadline {
		if gitexec.IsRemoteVerb(e.verb) {
			return gitexec.FailureWaitable, true
		}
		return gitexec.FailureDeterministic, false
	}
	if e.code > 0 && !e.stderrTruncated {
		return gitexec.ClassifyEvidence(e.evidence), true
	}
	return gitexec.FailureDeterministic, false
}

// fail adds the operation context and keeps raw command captures in the
// adapter, preserving cancellation and other error identities. The
// external-failure class the command proved rides on the returned error.
func fail(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	var class gitexec.FailureClass
	var classified bool
	if ge, ok := err.(*gitError); ok {
		class, classified = ge.FailureClass()
		err = ge.cause
	}
	wrapped := fmt.Errorf("mergequeue: %s: %w", fmt.Sprintf(format, args...), err)
	if classified {
		return gitexec.WithFailureClass(wrapped, class)
	}
	return wrapped
}

func (g Git) diagnostic(detail string) string {
	return github.SummarizeDiagnostic(g.Proxy.RedactURLCredentials(detail))
}

func (g Git) commandCause(cause, output string) string {
	return g.diagnostic(cause + "\n" + output)
}

// gitVerb picks a bounded command name for diagnostics.
func gitVerb(args []string) string {
	for len(args) >= 2 && args[0] == "-c" {
		args = args[2:]
	}
	if len(args) != 0 {
		return args[0]
	}
	return "git"
}

func isMissingRemoteRef(err error, qual string) bool {
	var gitErr *gitError
	if !errors.As(err, &gitErr) {
		return false
	}
	for _, line := range strings.Split(gitErr.stderr, "\n") {
		if strings.TrimSpace(line) == "fatal: couldn't find remote ref "+qual {
			return true
		}
	}
	return false
}

func safeTarget(branch string) string {
	return github.SummarizeDiagnostic(strings.TrimPrefix(branch, "refs/heads/"))
}

func missingTarget(branch string) error {
	return fmt.Errorf("target branch %q is missing on the Git remote: %w", safeTarget(branch), ErrTargetMissing)
}

// validateBranchContext accepts a short branch name or a refs/heads/... name,
// validates it with git check-ref-format, and returns the qualified form.
func (g Git) validateBranchContext(ctx context.Context, branch string) (string, error) {
	if strings.TrimSpace(branch) == "" {
		return "", errors.New("mergequeue: branch must not be empty")
	}
	qualified := branch
	if !strings.HasPrefix(branch, "refs/") {
		qualified = "refs/heads/" + branch
	}
	if !strings.HasPrefix(qualified, "refs/heads/") {
		return "", errors.New("mergequeue: invalid target branch, expected a refs/heads/... name")
	}
	// Let Git decide ref syntax, using the same environment as delivery.
	cmd := g.command(ctx, "", "git", "check-ref-format", "--allow-onelevel", qualified)
	if _, _, err := g.runGit(ctx, cmd, "check-ref-format"); err != nil {
		return "", fail(err, "validate target branch")
	}
	return qualified, nil
}

func validOID(s string) bool { return oidPattern.MatchString(s) }

func validateRemote(remote string) error {
	if strings.TrimSpace(remote) == "" {
		return errors.New("mergequeue: remote must not be empty")
	}
	if strings.HasPrefix(remote, "-") {
		return errors.New("mergequeue: remote must not start with a dash")
	}
	if strings.ContainsFunc(remote, unicode.IsControl) {
		return errors.New("mergequeue: remote contains control characters")
	}
	return nil
}

// gitIdentEnv provides the stable merge identity and deterministic dates
// are supplied per command; the base identity is fixed everywhere so no
// ambient user config can leak in.
func gitIdentEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + committerName,
		"GIT_AUTHOR_EMAIL=" + committerEmail,
		"GIT_COMMITTER_NAME=" + committerName,
		"GIT_COMMITTER_EMAIL=" + committerEmail,
	}
}

// checkEnv builds a noninteractive environment for git and shell
// invocations. Operator Git config and credential helpers stay available;
// ambient GIT_* plumbing variables are dropped so no inherited value can
// redirect repository state. LC_ALL=C keeps porcelain parsing stable.
func checkEnv() []string {
	filtered := os.Environ()[:0]
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		filtered = append(filtered, kv)
	}
	return append(filtered,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_EDITOR=:",
		"LC_ALL=C",
	)
}

// local.go - the local backend: plain Git plus GitSocial issue and review
// messages stored as commits on the gitmsg/pm and gitmsg/review branches of
// the project repository. Every write is a Git commit the cache can rebuild
// from; no origin, no network, no gh. Native message hashes are the IDs the
// host hands out, so a project copy in another directory keeps working.
//
// The GitSocial cache is one process-global SQLite database, so every entry
// point re-points it at this host's data directory and re-syncs the project
// under cacheMu before it reads or writes; a write made to the repository by
// another process becomes visible to the next entry. The server serializes
// hosts, so the mutex only has to keep the switch itself consistent.
package host

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	gscache "github.com/gitsocial-org/gitsocial/library/core/cache"
	"github.com/gitsocial-org/gitsocial/library/core/fetch"
	"github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gsprotocol "github.com/gitsocial-org/gitsocial/library/core/protocol"
	"github.com/gitsocial-org/gitsocial/library/core/resolve"
	"github.com/gitsocial-org/gitsocial/library/extensions/pm"
	"github.com/gitsocial-org/gitsocial/library/extensions/review"
	"github.com/gitsocial-org/gitsocial/library/extensions/social"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// issueLabelScope carries the idempotency request marker of an issue as a
// digest, so a crafted request ID cannot inject labels or headers.
const issueLabelScope = "request"

// IssueHasRequestMarker implements protocol.RequestMarkerVerifier: an
// issue carries this request's marker when its request-scope label equals
// the digest of requestID — the exact convention findCreate matches.
func (h *localHost) IssueHasRequestMarker(issue protocol.Issue, requestID string) bool {
	if requestID == "" {
		return false
	}
	for _, label := range issue.Labels {
		if strings.HasPrefix(label, issueLabelScope+":") && label[len(issueLabelScope)+1:] == requestDigest(requestID) {
			return true
		}
	}
	return false
}

// prIssueLabelPrefix binds a pull request to the bare hash of its issue.
const prIssueLabelPrefix = "clickvibe-issue="

// maxCauseChars bounds every failure cause; secrets are redacted before it.
const maxCauseChars = 300

var (
	tokenPattern = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`)
	patPattern   = regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)
)

// The GitSocial cache is one SQLite database per process. Hosts of different
// data directories must not interleave, so opening a different cache resets
// the global one under cacheMu.
var (
	cacheMu      sync.Mutex
	openCacheDir string
)

type localHost struct {
	project  protocol.Project
	cacheDir string
}

func openLocal(p protocol.Project, dataDir string) (protocol.Host, error) {
	if dataDir == "" {
		return nil, errCause("host open", fmt.Sprintf("project %q needs a data directory", p.Name))
	}
	if p.Base == "" {
		return nil, errCause("host open", fmt.Sprintf("project %q needs a base branch", p.Name))
	}
	if p.Path == "" {
		return nil, errCause("host open", fmt.Sprintf("project %q needs a repository path", p.Name))
	}
	if !filepath.IsAbs(p.Path) {
		return nil, errCause("host open", fmt.Sprintf("project %q path %q is not absolute", p.Name, p.Path))
	}
	if _, err := os.Stat(p.Path); err != nil {
		return nil, errCause("host open", fmt.Sprintf("project %q repository is missing", p.Name))
	}
	if _, err := gitOut(p.Path, "rev-parse", "--git-dir"); err != nil {
		return nil, errCause("host open", fmt.Sprintf("project %q is not a git repository", p.Name))
	}
	if out, err := gitOut(p.Path, "config", "user.email"); err != nil || strings.TrimSpace(out) == "" {
		return nil, errCause("host open", fmt.Sprintf("project %q has no git user.email to write messages with", p.Name))
	}
	h := &localHost{
		project:  p,
		cacheDir: filepath.Join(dataDir, "gitsocial"),
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return nil, err
	}
	return h, nil
}

// prepareLocked re-points the process-global cache and re-reads the project,
// so a modification another process made to the repository becomes visible.
// The caller must hold cacheMu.
func (h *localHost) prepareLocked() error {
	if openCacheDir != h.cacheDir {
		if openCacheDir != "" {
			gscache.Reset()
			openCacheDir = ""
		}
		if err := gscache.Open(h.cacheDir); err != nil {
			return errCause("host open", fmt.Sprintf("project %q: git social cache: %s", h.project.Name, err))
		}
		openCacheDir = h.cacheDir
	}
	if _, err := fetch.SyncWorkspaceLocal(h.workspace(), localSyncs()); err != nil {
		return errCause("host sync", fmt.Sprintf("project %q: %s", h.project.Name, err))
	}
	return nil
}

func localSyncs() []fetch.WorkspaceSyncFunc {
	return []fetch.WorkspaceSyncFunc{pm.SyncWorkspaceBatch, review.SyncWorkspaceBatch, social.SyncWorkspaceBatch}
}

func (h *localHost) workspace() gitmsg.Workspace {
	return gitmsg.ReadWorkspace(h.project.Path)
}

func (h *localHost) List(ctx context.Context) ([]protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return nil, err
	}
	ws := h.workspace()
	res := pm.GetIssues(ws.RepoURL, "", []string{"open", "closed"}, "", 0)
	if !res.Success {
		return nil, errCause("issue list", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	out := make([]protocol.Issue, 0, len(res.Data))
	for _, issue := range res.Data {
		mapped := localIssue(issue)
		if h.project.RequiredLabel != "" && !hasLabel(mapped.Labels, h.project.RequiredLabel) {
			continue
		}
		out = append(out, mapped)
	}
	slices.SortStableFunc(out, func(a, b protocol.Issue) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

func (h *localHost) Get(ctx context.Context, id string) (protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, err
	}
	ws := h.workspace()
	res := pm.GetIssue(ws, id)
	if !res.Success {
		if res.Error.Code == "NOT_FOUND" {
			return protocol.Issue{}, fmt.Errorf("issue get: %w", protocol.ErrIssueNotFound)
		}
		return protocol.Issue{}, errCause("issue get", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return localIssue(res.Data), nil
}

// FindCreate reports the issue an earlier Create call of requestID
// produced, using exactly the lookup Create uses — all states, matching the
// request label — without writing anything. The local store reads its own
// state synchronously, so a miss proves that no issue was created.
func (h *localHost) FindCreate(ctx context.Context, requestID string) (protocol.Issue, bool, error) {
	issue, found, err := h.findCreate(ctx, requestID)
	return issue, found, err
}

func (h *localHost) findCreate(ctx context.Context, requestID string) (protocol.Issue, bool, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, false, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, false, err
	}
	return h.findCreateLocked(requestID)
}

// findCreateLocked is the marker lookup without locking; the caller holds
// cacheMu.
func (h *localHost) findCreateLocked(requestID string) (protocol.Issue, bool, error) {
	if requestID == "" {
		return protocol.Issue{}, false, nil
	}
	marker := requestDigest(requestID)
	ws := h.workspace()
	existing := pm.GetIssues(ws.RepoURL, "", []string{"open", "closed"}, "", 0)
	if !existing.Success {
		return protocol.Issue{}, false, errCause("issue create", fmt.Sprintf("project %q: idempotency read failed: %s: %s", h.project.Name, existing.Error.Code, existing.Error.Message))
	}
	for _, issue := range existing.Data {
		if requestOf(issue.Labels) == marker {
			return localIssue(issue), true, nil
		}
	}
	return protocol.Issue{}, false, nil
}

func (h *localHost) Create(ctx context.Context, title, body, requestID string) (protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, err
	}
	ws := h.workspace()
	marker := ""
	if requestID != "" {
		marker = requestDigest(requestID)
		// One authoritative request: read back before writing, and never
		// create when the read fails, or a replay could double-book. The
		// failure is a definite preflight failure — nothing was written —
		// so the caller may retry it safely.
		issue, found, err := h.findCreateLocked(requestID)
		if err != nil {
			return protocol.Issue{}, &protocol.PreflightError{Err: err}
		}
		if found {
			return issue, nil
		}
	}
	opts := pm.CreateIssueOptions{}
	if marker != "" {
		opts.Labels = append(opts.Labels, pm.Label{Scope: issueLabelScope, Value: marker})
	}
	if h.project.RequiredLabel != "" {
		opts.Labels = append(opts.Labels, pm.Label{Value: h.project.RequiredLabel})
	}
	res := pm.CreateIssue(ws, title, body, opts)
	if !res.Success {
		return protocol.Issue{}, errCause("issue create", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return localIssue(res.Data), nil
}

// UpdateBody edits an issue's title and body in GitSocial. Only the Server,
// as the single writer of confirmed body corrections, calls it.
func (h *localHost) UpdateBody(ctx context.Context, id, title, body string) (protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, err
	}
	ws := h.workspace()
	res := pm.UpdateIssue(ws, id, pm.UpdateIssueOptions{Subject: &title, Body: &body})
	if !res.Success {
		return protocol.Issue{}, errCause("issue edit", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return localIssue(res.Data), nil
}

// Base resolves the configured local target branch to its current commit.
// Callers serialize refresh/resolution per repository with other writers;
// the returned SHA can then be verified without holding that boundary.
func (h *localHost) Base(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+h.project.Base)
	if err != nil {
		return "", errCause("base read", fmt.Sprintf("project %q branch %q: %s", h.project.Name, h.project.Base, err))
	}
	return tip, nil
}

func (h *localHost) Lookup(ctx context.Context, issueID, branch string) (protocol.PR, error) {
	if err := ctx.Err(); err != nil {
		return protocol.PR{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.PR{}, err
	}
	return h.lookupLocked(issueID, branch)
}

// lookupLocked finds the pull request of one issue and branch in any state.
// The caller must hold cacheMu.
func (h *localHost) lookupLocked(issueID, branch string) (protocol.PR, error) {
	ws := h.workspace()
	res := review.GetPullRequests(ws.RepoURL, "", []string{"open", "merged", "closed"}, "", 0)
	if !res.Success {
		return protocol.PR{}, errCause("pr lookup", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	for _, pr := range res.Data {
		if !prHasLabel(pr, prIssueLabelPrefix+issueID) {
			continue
		}
		if _, headBranch := resolve.BranchTarget(pr.Head, ws.RepoURL); headBranch != branch {
			continue
		}
		return h.localPR(pr), nil
	}
	return protocol.PR{}, nil
}

func (h *localHost) Publish(ctx context.Context, issue protocol.Issue, branch, head, base, summary string) (protocol.PR, error) {
	if err := ctx.Err(); err != nil {
		return protocol.PR{}, err
	}
	if branch == "" {
		return protocol.PR{}, errCause("pr publish", "candidate branch is empty")
	}
	if branch == h.project.Base {
		return protocol.PR{}, errCause("pr publish", fmt.Sprintf("candidate branch %q is the base of project %q", branch, h.project.Name))
	}
	if head == "" {
		return protocol.PR{}, errCause("pr publish", "candidate head is empty")
	}
	if base == "" {
		return protocol.PR{}, errCause("pr publish", "baseline is empty")
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.PR{}, err
	}
	ws := h.workspace()
	// Reconcile by reading first: the same candidate is one pull request,
	// a reworked candidate updates the recorded one.
	existing, err := h.lookupLocked(issue.ID, branch)
	if err != nil {
		return protocol.PR{}, err
	}
	if existing.ID != "" && (existing.Merged || sameCommit(existing.Head, head)) {
		// The recorded pull request, not the caller's copy, decides: a
		// closed or misattributed record is refused, a merged one is done,
		// and an open one must carry this branch and baseline.
		rec, err := h.getPRLocked(ws, existing.ID)
		if err != nil {
			return protocol.PR{}, err
		}
		if rec.Closed {
			return protocol.PR{}, errCause("pr publish", fmt.Sprintf("PR %q is closed", existing.ID))
		}
		if !rec.Merged {
			if rec.Branch != branch {
				return protocol.PR{}, errCause("pr publish", fmt.Sprintf("PR %q records branch %q, not %q", existing.ID, rec.Branch, branch))
			}
			if !sameCommit(rec.Base, base) {
				return protocol.PR{}, errCause("pr publish", fmt.Sprintf("PR %q records baseline %s, not %s", existing.ID, rec.Base, base))
			}
		}
		return existing, nil
	}
	tip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+branch)
	if err != nil {
		return protocol.PR{}, errCause("pr publish", fmt.Sprintf("project %q branch %q is missing: %s", h.project.Name, branch, err))
	}
	if !sameCommit(tip, head) {
		return protocol.PR{}, errCause("pr publish", fmt.Sprintf("candidate of project %q moved: branch %q is at %s, not %s", h.project.Name, branch, tip, head))
	}
	baseTip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+h.project.Base)
	if err != nil {
		return protocol.PR{}, errCause("pr publish", fmt.Sprintf("base branch %q of project %q is missing: %s", h.project.Base, h.project.Name, err))
	}
	// A formal publish retry: when Git already contains the candidate, the
	// merge happened and only the record is missing, whatever the caller's
	// stale baseline says.
	if isAncestor(h.project.Path, head, baseTip) {
		if existing.ID != "" {
			return h.recordMergedLocked(ws, existing)
		}
		res := review.CreatePR(ws, firstLine(summary), issue.Title, review.CreatePROptions{
			Base:    fmt.Sprintf("%s#branch:%s", ws.RepoURL, h.project.Base),
			BaseTip: short(baseTip),
			Head:    branch,
			HeadTip: short(head),
			Labels:  []string{prIssueLabelPrefix + issue.ID},
		})
		if !res.Success {
			return protocol.PR{}, errCause("pr publish", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
		}
		return h.recordMergedLocked(ws, h.localPR(res.Data))
	}
	if !sameCommit(baseTip, base) {
		return protocol.PR{}, fmt.Errorf("pr publish: %w (%s)", protocol.ErrBaseChanged, protocol.Diagnostic(h.project.Base))
	}
	if existing.ID != "" {
		// A reworked candidate moves the recorded head tip of the existing
		// pull request instead of opening a second one.
		head12, base12 := short(head), short(base)
		upd := review.UpdatePR(ws, existing.ID, review.UpdatePROptions{HeadTip: &head12, BaseTip: &base12})
		if !upd.Success {
			return protocol.PR{}, errCause("pr publish", fmt.Sprintf("project %q: %s: %s", h.project.Name, upd.Error.Code, upd.Error.Message))
		}
		return h.getPRLocked(ws, existing.ID)
	}
	res := review.CreatePR(ws, firstLine(summary), issue.Title, review.CreatePROptions{
		Base:    fmt.Sprintf("%s#branch:%s", ws.RepoURL, h.project.Base),
		BaseTip: short(base),
		Head:    branch,
		HeadTip: short(head),
		Labels:  []string{prIssueLabelPrefix + issue.ID},
	})
	if !res.Success {
		return protocol.PR{}, errCause("pr publish", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return h.getPRLocked(ws, gsprotocol.RefHash(res.Data.ID))
}

func (h *localHost) RecordReview(ctx context.Context, pr protocol.PR, v protocol.Review) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.Head != pr.Head || v.Base != pr.Base {
		return errCause("review record", fmt.Sprintf("review is bound to head %s base %s, but the PR records head %s base %s", v.Head, v.Base, pr.Head, pr.Base))
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return err
	}
	ws := h.workspace()
	// The candidate identity comes from the review branch: a forged, closed
	// or misattributed PR is refused before any review message is written.
	if _, err := h.recordedPRLocked(ws, pr, "review record"); err != nil {
		return err
	}
	recorded, err := h.reviewRecordedLocked(pr, v)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	fail := func(code, message string) error {
		return errCause("review record", fmt.Sprintf("project %q: %s: %s", h.project.Name, code, message))
	}
	switch v.Decision {
	case "approve", "changes":
		state := review.ReviewStateApproved
		if v.Decision == "changes" {
			state = review.ReviewStateChangesRequested
		}
		fb := review.CreateFeedback(ws, reviewContent(v), review.CreateFeedbackOptions{
			PullRequest: pr.ID,
			ReviewState: state,
		})
		if !fb.Success {
			return fail(fb.Error.Code, fb.Error.Message)
		}
	case "wait":
		comment := social.CreateComment(ws, pr.ID, reviewContent(v), nil)
		if !comment.Success {
			return fail(comment.Error.Code, comment.Error.Message)
		}
	default:
		return errCause("review record", fmt.Sprintf("unknown decision %q", v.Decision))
	}
	// Read the verdict back before reporting success.
	recorded, err = h.reviewRecordedLocked(pr, v)
	if err != nil {
		return err
	}
	if !recorded {
		return errCause("review record", fmt.Sprintf("project %q: the recorded review did not read back", h.project.Name))
	}
	return nil
}

// ReviewRecorded reports, read-only, whether the identical review is already
// recorded on the pull request. The review must bind the recorded candidate.
func (h *localHost) ReviewRecorded(ctx context.Context, pr protocol.PR, v protocol.Review) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if v.Head != pr.Head || v.Base != pr.Base {
		return false, errCause("review lookup", fmt.Sprintf("review is bound to head %s base %s, but the PR records head %s base %s", v.Head, v.Base, pr.Head, pr.Base))
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return false, err
	}
	return h.reviewRecordedLocked(pr, v)
}

// reviewRecordedLocked matches the recorded verdicts of the pull request by
// content and identity. The caller must hold cacheMu.
func (h *localHost) reviewRecordedLocked(pr protocol.PR, v protocol.Review) (bool, error) {
	ws := h.workspace()
	key := gsprotocol.CommitKey{RepoURL: ws.RepoURL, Hash: gsprotocol.RefHash(pr.ID)}
	content := reviewContent(v)
	switch v.Decision {
	case "approve", "changes":
		want := review.ReviewStateApproved
		if v.Decision == "changes" {
			want = review.ReviewStateChangesRequested
		}
		res := review.GetFeedbackForPR(ws, key)
		if !res.Success {
			return false, errCause("review lookup", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
		}
		for _, fb := range res.Data {
			if fb.ReviewState == want && fb.Content == content && fb.Author.Email == ws.Email {
				return true, nil
			}
		}
		return false, nil
	case "wait":
		res := review.GetCommentsByKey(key, pr.ID)
		if !res.Success {
			return false, errCause("review lookup", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
		}
		for _, post := range res.Data {
			if post.Content == content && post.Author.Email == ws.Email {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, errCause("review lookup", fmt.Sprintf("unknown decision %q", v.Decision))
	}
}

func (h *localHost) Merge(ctx context.Context, pr protocol.PR) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pr.Branch == "" {
		return errCause("merge", "candidate branch is empty")
	}
	if pr.Branch == h.project.Base {
		return errCause("merge", fmt.Sprintf("candidate branch %q is the base of project %q", pr.Branch, h.project.Name))
	}
	if pr.Head == "" || pr.Base == "" {
		return errCause("merge", "candidate or baseline SHA is empty")
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return err
	}
	ws := h.workspace()
	// The candidate identity comes from the review branch: a forged, closed
	// or misattributed PR is refused before any Git write.
	rec, err := h.recordedPRLocked(ws, pr, "merge")
	if err != nil {
		return err
	}
	baseTip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+h.project.Base)
	if err != nil {
		return errCause("merge", fmt.Sprintf("baseline branch %q of project %q is missing: %s", h.project.Base, h.project.Name, err))
	}
	// Already recorded merged and the baseline contains the candidate: the
	// merge is done, succeed without writing anything again.
	if rec.State == review.PRStateMerged {
		if isAncestor(h.project.Path, pr.Head, baseTip) {
			return nil
		}
		return errCause("merge", fmt.Sprintf("PR %q is recorded merged, but baseline %q of project %q does not contain the candidate %s", pr.ID, h.project.Base, h.project.Name, pr.Head))
	}
	if status, err := gitOut(h.project.Path, "status", "--porcelain"); err != nil {
		return errCause("merge", fmt.Sprintf("project %q worktree status failed: %s", h.project.Name, err))
	} else if status != "" {
		return errCause("merge", fmt.Sprintf("project %q worktree is dirty", h.project.Name))
	}
	// The approval binds one candidate; it must still be exactly where the
	// review recorded it.
	headTip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+pr.Branch)
	if err != nil {
		return errCause("merge", fmt.Sprintf("candidate branch %q of project %q is missing: %s", pr.Branch, h.project.Name, err))
	}
	if !sameCommit(headTip, pr.Head) {
		return errCause("merge", fmt.Sprintf("candidate of project %q changed after review: branch %q is at %s, not %s", h.project.Name, pr.Branch, headTip, pr.Head))
	}
	// Git already contains the candidate: the merge happened, only the
	// record is missing. Record it and never merge again.
	if isAncestor(h.project.Path, pr.Head, baseTip) {
		_, err := h.recordMergedLocked(ws, pr)
		return err
	}
	// The approval also binds one baseline; an advanced baseline needs a
	// fresh review, never a rewrite of history.
	if !sameCommit(baseTip, pr.Base) {
		return fmt.Errorf("merge: %w (%s)", protocol.ErrBaseChanged, protocol.Diagnostic(h.project.Base))
	}
	// A standard merge is a fast-forward only; a diverged candidate needs a
	// new baseline and a new review.
	if !isAncestor(h.project.Path, pr.Base, pr.Head) {
		return errCause("merge", fmt.Sprintf("candidate %s is not a fast-forward of baseline %s in project %q", pr.Head, pr.Base, h.project.Name))
	}
	// One fast-forward, one attempt, no worktree left stale: on the base
	// checked out here through git merge --ff-only, otherwise a
	// compare-and-swap ref update, refused when another worktree holds the
	// base, because moving that ref would make it stale.
	current, curErr := gitOut(h.project.Path, "symbolic-ref", "--short", "HEAD")
	switch {
	case curErr == nil && current == h.project.Base:
		if out, err := gitRun(h.project.Path, "merge", "--ff-only", pr.Head); err != nil {
			return errCause("merge", fmt.Sprintf("fast-forward of branch %q in project %q failed: %s: %s", h.project.Base, h.project.Name, err, out))
		}
	case worktreeHoldsBase(h.project.Path, h.project.Base, h.project.Path):
		return errCause("merge", fmt.Sprintf("base branch %q of project %q is checked out in this worktree but HEAD is detached", h.project.Base, h.project.Name))
	case worktreeHoldsBase(h.project.Path, h.project.Base, ""):
		return errCause("merge", fmt.Sprintf("base branch %q of project %q is checked out in another worktree", h.project.Base, h.project.Name))
	default:
		if out, err := gitRun(h.project.Path, "update-ref", "refs/heads/"+h.project.Base, pr.Head, pr.Base); err != nil {
			return errCause("merge", fmt.Sprintf("ref update of branch %q in project %q failed: %s: %s", h.project.Base, h.project.Name, err, out))
		}
	}
	if _, err := h.recordMergedLocked(ws, pr); err != nil {
		return err
	}
	return nil
}

// recordMergedLocked writes the merged state onto the review branch and
// reads it back. The caller must hold cacheMu.
func (h *localHost) recordMergedLocked(ws gitmsg.Workspace, pr protocol.PR) (protocol.PR, error) {
	mergeBase, err := gitOut(h.project.Path, "merge-base", pr.Base, pr.Head)
	if err != nil {
		return protocol.PR{}, errCause("merge record", fmt.Sprintf("merge-base of %s and %s failed: %s", pr.Base, pr.Head, err))
	}
	merged := review.PRStateMerged
	mergeBase12, mergeHead12, head12 := short(mergeBase), short(pr.Head), short(pr.Head)
	res := review.UpdatePR(ws, pr.ID, review.UpdatePROptions{
		State:     &merged,
		MergeBase: &mergeBase12,
		MergeHead: &mergeHead12,
		HeadTip:   &head12,
	})
	if !res.Success {
		return protocol.PR{}, errCause("merge record", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	back, err := h.getPRLocked(ws, gsprotocol.RefHash(pr.ID))
	if err != nil {
		return protocol.PR{}, err
	}
	if !back.Merged {
		return protocol.PR{}, errCause("merge record", fmt.Sprintf("project %q read back a PR that is not merged", h.project.Name))
	}
	return back, nil
}

func (h *localHost) Close(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return err
	}
	ws := h.workspace()
	res := pm.CloseIssue(ws, id)
	if !res.Success {
		return errCause("issue close", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return nil
}

// worktreeHoldsBase reports whether some worktree of the repository at dir
// has the base branch checked out; other than projectPath when given.
func worktreeHoldsBase(dir, base, projectPath string) bool {
	out, err := gitOut(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return false
	}
	path := ""
	for _, line := range strings.Split(out+"\n", "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case strings.HasPrefix(line, "branch refs/heads/"):
			branch := strings.TrimPrefix(line, "branch refs/heads/")
			if branch == base && !samePath(path, projectPath) {
				return true
			}
		case line == "detached":
			path = ""
		}
	}
	return false
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, aerr := filepath.Abs(a)
	bb, berr := filepath.Abs(b)
	if aerr != nil || berr != nil {
		return a == b
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

// localPR maps a GitSocial pull request to the shared protocol. Head and Base
// are the branch tips observed now, so a caller holding an older PR keeps its
// approval binding and a stale one fails the merge comparison.
func (h *localHost) localPR(pr review.PullRequest) protocol.PR {
	out := protocol.PR{ID: gsprotocol.RefHash(pr.ID), Merged: pr.State == review.PRStateMerged, Closed: pr.State == review.PRStateClosed}
	_, headBranch := resolve.BranchTarget(pr.Head, pr.Repository)
	out.Branch = headBranch
	// GitSocial stores a short object ID. A developer may have already
	// advanced the branch, so resolve the recorded object rather than its tip.
	out.Head = pr.HeadTip
	if _, e := hex.DecodeString(pr.HeadTip); e == nil && len(pr.HeadTip) >= 12 {
		if sha, e := gitOut(h.project.Path, "rev-parse", "--verify", pr.HeadTip+"^{commit}"); e == nil {
			out.Head = sha
		}
	}
	if tip, err := gitOut(h.project.Path, "rev-parse", "refs/heads/"+h.project.Base); err == nil {
		out.Base = tip
	} else {
		out.Base = pr.BaseTip
	}
	return out
}

func (h *localHost) getPRLocked(ws gitmsg.Workspace, id string) (protocol.PR, error) {
	res := review.GetPR(ws, id)
	if !res.Success {
		return protocol.PR{}, errCause("pr read", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	return h.localPR(res.Data), nil
}

// ReadPR reads one specific pull request back by its recorded reference
// and maps it with the truth the platform itself recorded: the target
// branch and base commit come from the PR's own record, never from the
// project's configured branch — a PR that targeted another branch must
// stay visible as such to a resume verification (#992). Ordinary Lookup
// semantics are untouched. A reference that names no readable PR of this
// issue reads as absent.
func (h *localHost) ReadPR(ctx context.Context, issueID, id string) (protocol.PR, error) {
	if err := ctx.Err(); err != nil {
		return protocol.PR{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.PR{}, err
	}
	ws := h.workspace()
	res := review.GetPR(ws, id)
	if !res.Success {
		return protocol.PR{}, nil
	}
	rec := res.Data
	if gsprotocol.RefHash(rec.ID) != id || !prHasLabel(rec, prIssueLabelPrefix+issueID) {
		return protocol.PR{}, nil
	}
	out := h.localPR(rec)
	// Recorded target branch and base commit, not the configured tip.
	if _, baseBranch := resolve.BranchTarget(rec.Base, ws.RepoURL); baseBranch != "" {
		out.BaseBranch = baseBranch
	}
	if sha, e := hex.DecodeString(rec.BaseTip); e == nil && len(sha) >= 6 {
		if sha, e := gitOut(h.project.Path, "rev-parse", "--verify", rec.BaseTip+"^{commit}"); e == nil {
			out.Base = sha
		}
	}
	// The platform's own recorded merge result: the merge-head the review
	// branch recorded when the PR was merged, resolved to the full object
	// it names. It is present only on a merged PR's record — never derived
	// from the head or base — so a resume verification can check where the
	// merge actually landed (#992).
	if rec.MergeHead != "" {
		if sha, e := gitOut(h.project.Path, "rev-parse", "--verify", rec.MergeHead+"^{commit}"); e == nil {
			out.MergeCommit = sha
		}
	}
	return out, nil
}

// recordedPRLocked reads the recorded pull request back from the review
// branch and checks the caller's copy against it: the ID must exist, the
// branch, head and baseline must match, and the PR must not be closed. The
// caller must hold cacheMu.
func (h *localHost) recordedPRLocked(ws gitmsg.Workspace, pr protocol.PR, phase string) (review.PullRequest, error) {
	res := review.GetPR(ws, pr.ID)
	if !res.Success {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	rec := res.Data
	if gsprotocol.RefHash(rec.ID) != pr.ID {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("project %q read PR %q for ID %q", h.project.Name, gsprotocol.RefHash(rec.ID), pr.ID))
	}
	_, headBranch := resolve.BranchTarget(rec.Head, ws.RepoURL)
	if headBranch != pr.Branch {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("PR %q records branch %q, not %q", pr.ID, headBranch, pr.Branch))
	}
	if !sameCommit(rec.HeadTip, pr.Head) {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("PR %q records head %s, not %s", pr.ID, rec.HeadTip, pr.Head))
	}
	if !sameCommit(rec.BaseTip, pr.Base) {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("PR %q records baseline %s, not %s", pr.ID, rec.BaseTip, pr.Base))
	}
	if rec.State == review.PRStateClosed {
		return review.PullRequest{}, errCause(phase, fmt.Sprintf("PR %q is closed", pr.ID))
	}
	return rec, nil
}

// localIssue maps a GitSocial issue to the protocol record. A native
// canceled state reads as closed and carries Cancelled, so history can
// tell the two terminal states apart (#843).
func localIssue(issue pm.Issue) protocol.Issue {
	out := protocol.Issue{
		ID:        gsprotocol.RefHash(issue.ID),
		CreatedAt: issue.Timestamp.UTC(),
		Title:     issue.Subject,
		Body:      issue.Body,
		Closed:    issue.State != pm.StateOpen,
		Cancelled: issue.State == pm.StateCancelled,
	}
	for _, label := range issue.Labels {
		out.Labels = append(out.Labels, labelString(label))
	}
	for _, dep := range issue.BlockedBy {
		if dep.Hash != "" {
			out.Dependencies = append(out.Dependencies, dep.Hash)
		}
	}
	return out
}

// localHistoryPage bounds one page of the local paged history source,
// matching the GitHub host page size.
const localHistoryPage = 50

// HistoryIssues reads one page of the project's issues in every host state
// straight from the GitSocial pm store, oldest knowledge first (the store
// pages newest-first, so the Server sees the same opaque-cursor paging the
// GitHub host offers). It implements the Server's historyPager capability,
// so a local project no longer falls back to the partial known-scope view:
// every closed or canceled issue reachable in the store is paged through,
// including old ones without a local session. No state is persisted beyond
// what pm already keeps.
func (h *localHost) HistoryIssues(ctx context.Context, cursor string) ([]protocol.Issue, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return nil, "", err
	}
	native := ""
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, "", errCause("list issues", fmt.Sprintf("project %q: invalid history cursor", h.project.Name))
		}
		native = string(raw)
	}
	ws := h.workspace()
	res := pm.GetIssues(ws.RepoURL, "", []string{"open", string(pm.StateClosed), string(pm.StateCancelled)}, native, localHistoryPage)
	if !res.Success {
		return nil, "", errCause("list issues", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	out := make([]protocol.Issue, 0, len(res.Data))
	for _, issue := range res.Data {
		mapped := localIssue(issue)
		if h.project.RequiredLabel != "" && !hasLabel(mapped.Labels, h.project.RequiredLabel) {
			continue
		}
		out = append(out, mapped)
	}
	next := ""
	if len(res.Data) == localHistoryPage {
		last := res.Data[len(res.Data)-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(gscache.PageCursor(last.Timestamp, gsprotocol.ParseRef(last.ID).Value)))
	}
	return out, next, nil
}

func reviewContent(v protocol.Review) string {
	content := fmt.Sprintf("review decision=%s head=%s base=%s digest=%s", v.Decision, v.Head, v.Base, v.Digest)
	if v.Message != "" {
		content += "\n\n" + v.Message
	}
	return content
}

func labelString(label pm.Label) string {
	if label.Scope == "" {
		return label.Value
	}
	return label.Scope + ":" + label.Value
}

func requestOf(labels []pm.Label) string {
	for _, label := range labels {
		if label.Scope == issueLabelScope {
			return label.Value
		}
	}
	return ""
}

func hasLabel(labels []string, want string) bool {
	for _, label := range labels {
		if label == want {
			return true
		}
	}
	return false
}

func prHasLabel(pr review.PullRequest, want string) bool {
	for _, label := range pr.Labels {
		if label == want {
			return true
		}
	}
	return false
}

func requestDigest(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(sum[:16])
}

func sameCommit(a, b string) bool {
	return a == b || (len(a) >= 12 && len(b) >= 12 && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a)))
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func firstLine(s string) string {
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return line
	}
	return s
}

// isAncestor reports whether git sees ancestor as an ancestor of descendant.
func isAncestor(dir, ancestor, descendant string) bool {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = dir
	start := time.Now()
	err := cmd.Run()
	obs.External(context.Background(), "git merge-base", "", start, err)
	return err == nil
}

// gitOut runs one git command in dir and returns its trimmed stdout; a
// failure carries a bounded, single-line, redacted cause.
func gitOut(dir string, args ...string) (string, error) {
	out, err := gitRun(dir, args...)
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return out, nil
}

func gitRun(dir string, args ...string) (string, error) {
	return gitRunEnv(dir, nil, args...)
}

// gitRunEnv runs one git command in dir, with an optional explicit process
// environment (nil inherits the current one). Only stdout is returned: a
// successful command may still print advisory diagnostics (e.g. xcrun shim
// warnings on macOS) to stderr, and those must never pollute machine-read
// facts such as commit SHAs. A failure carries the command's exit error and
// its bounded, single-line, redacted stderr.
func gitRunEnv(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	start := time.Now()
	out, err := cmd.Output()
	obs.External(context.Background(), "git "+args[0], "", start, err)
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return redact(oneLine(string(ee.Stderr))), err
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// errCause names the lifecycle phase and carries a bounded, single-line,
// redacted cause.
func errCause(phase, cause string) error {
	return fmt.Errorf("%s: %s", phase, redact(oneLine(cause)))
}

// redact strips credential-shaped tokens from a failure cause.
func redact(s string) string {
	s = tokenPattern.ReplaceAllString(s, "[redacted]")
	return patPattern.ReplaceAllString(s, "[redacted]")
}

// oneLine bounds a cause to one line so every failure keeps its trailing
// cause without leaking multi-line diagnostics.
func oneLine(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", "; ")
	if len(s) > maxCauseChars {
		s = s[:maxCauseChars] + "…"
	}
	return s
}

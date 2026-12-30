package server

// Immediate task-branch cleanup at the terminal delivery close (#1127).
//
// A closed, fully delivered decision record is the strongest delivery
// proof the Server has: the merge was confirmed, the issue was closed and
// the terminal record was saved. At that moment the issue's own derived
// local task branch (refs/heads/clickvibe/<hash>) is usually no longer
// needed, so the Server tries to remove it right away instead of waiting
// for the weekly maintenance round. The removal reuses the same
// conservative boundary as maintenance:
//
//   - only the derived branch name of the closing issue is ever a
//     candidate, and only when the terminal record binds exactly that
//     branch, the delivered head and a real 40-hex base commit that is
//     inside the protected baseline's history;
//   - the branch tip must still equal the delivered head and be an
//     ancestor of the protected baseline;
//   - a protected branch, a worktree checkout, a symbolic ref target, a
//     branch any other live decision record still references and a
//     branch named by a live lease all keep the branch;
//   - the delete is `git update-ref --no-deref -d <ref> <tip>`, a
//     compare-and-swap on the tip, so a branch that moved in between
//     survives.
//
// Locking. Every terminal transition (afterMerge) already runs under the
// closing issue's keyed write authority, which holds the project's
// compatibility gate shared; some recovery paths also hold it
// exclusively. The cleanup therefore never takes the project lock again:
// the gate it would take is the one its caller already holds, and a
// re-entrant acquisition would deadlock. It only takes the shared
// repository refresh lock — the narrow lock that serializes Git ref
// writes against baseline refresh and the maintenance round — so the
// single-writer-per-repository invariant holds: the maintenance round
// takes the same repository lock (and the project lock, which excludes
// every migrated writer). A caller that does not hold the project lock
// (a direct test, a recovery outside a delivery pass) still cannot race
// the cleanup: the repository lock serializes it against maintenance and
// baseline refresh, and the compare-and-swap delete protects the ref
// itself. The hosted baseline refresh runs under that same repository
// lock, exactly as it does on the claim path.
//
// Completion. The cleanup runs synchronously right after the terminal
// save so the branch is reclaimed before the delivery pass returns. When
// the closing lease is still live at that moment (its own lease is never
// dropped solely for the cleanup), the branch is kept and the same
// cleanup is retried once after the normal release, which drops the
// lease only after the terminal state is durable; a genuinely live lease
// of another round keeps the branch. The cleanup never changes the
// terminal decision: a failed read, a refusal or a moved tip is reported
// as one bounded, redacted single-line diagnostic and the branch is left
// for the maintenance round to reclaim later.

import (
	"context"
	"log/slog"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gitCloseCleanupBudget bounds the close-time branch cleanup so a slow or
// contended repository never delays the terminal delivery pass.
const gitCloseCleanupBudget = 5 * time.Second

// closeTaskBranch removes the closing issue's own local task branch once
// the terminal delivery is durable. It never returns an error: the
// terminal state is already settled, and every failure keeps the branch
// for maintenance and leaves one bounded, redacted diagnostic.
func (s *Server) closeTaskBranch(ctx context.Context, pr p.Project, issueID string, d decision) {
	if !terminalBranchCandidate(issueID, d) {
		return
	}
	// The closing claim's own lease is still live here on the synchronous
	// Finish path; the release that follows the durable close retries the
	// cleanup once the lease is gone (releaseTerminalBranch). A lease of a
	// genuinely new round also keeps the branch, and that is reported by
	// the retry, not as an in-pass warning.
	if _, _, live := s.liveLeaseOf(pr.Name, issueID); live {
		return
	}
	x := d.Delivery
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitCloseCleanupBudget)
	defer cancel()
	note := s.removeDeliveredTaskBranch(cleanupCtx, pr, issueID, x.PR.Branch, x.PR.Head, x.PR.Base)
	if note == "" {
		return
	}
	slog.Warn("terminal branch cleanup: "+note, "project", pr.Name, "issue", issueID)
}

// terminalBranchCandidate reports whether the decision is the terminal,
// fully delivered record of issueID on its own derived task branch, the
// only shape the close-time cleanup may ever consider. A non-terminal
// record — open, partial, waiting for CI, rework, queue — never
// authorizes a removal.
func terminalBranchCandidate(issueID string, d decision) bool {
	x := d.Delivery
	return d.Hold == "closed" && x != nil && x.PR.Merged && x.Pending == "" &&
		issueID != "" && x.Issue == issueID && x.PR.Branch != "" && x.PR.Branch == branch(issueID) &&
		gitReportBranch.MatchString(x.PR.Branch) &&
		x.PR.Head != "" && len(x.PR.Base) == 40 && strings.Trim(x.PR.Base, "0123456789abcdef") == ""
}

// releaseTerminalBranch is the second attempt that follows the normal
// release of the closing lease: the terminal state is durable and the
// lease is gone, so a branch the in-pass cleanup kept only because its
// own lease was still live is reclaimed now. The decision is re-read so
// the attempt only ever acts on the persisted terminal record.
func (s *Server) releaseTerminalBranch(ctx context.Context, pr p.Project, issueID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitCloseCleanupBudget)
	defer cancel()
	d, err := readDecision(cleanupCtx, pr, issueID)
	if err != nil {
		// Without the persisted record the terminal decision cannot be
		// verified, so the attempt never acts; the cause stays a bounded,
		// redacted diagnostic instead of being discarded silently.
		slog.Warn("terminal branch cleanup after release: decision unreadable, attempt skipped",
			"project", pr.Name, "issue", issueID, "err", Safe(err))
		return
	}
	if !terminalBranchCandidate(issueID, d) {
		return
	}
	// A live lease of the issue — a genuinely new round — keeps its branch.
	if _, _, live := s.liveLeaseOf(pr.Name, issueID); live {
		return
	}
	note := s.removeDeliveredTaskBranch(cleanupCtx, pr, issueID, d.Delivery.PR.Branch, d.Delivery.PR.Head, d.Delivery.PR.Base)
	if note == "" {
		return
	}
	slog.Warn("terminal branch cleanup after release: "+note, "project", pr.Name, "issue", issueID)
}

// liveLeaseOf reports the live lease key of one issue: a lease that is
// neither released nor expired, i.e. one a current round still owns.
func (s *Server) liveLeaseOf(project, issue string) (string, lease, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	now := s.now()
	for k, l := range s.active {
		if l == nil || l.Released || !now.Before(l.Until) {
			continue
		}
		if l.matchesIssue(project, issue) {
			return k, *l, true
		}
	}
	return "", lease{}, false
}

// removeDeliveredTaskBranch runs the close-time removal under the shared
// repository refresh lock and returns a redacted diagnostic when the
// branch was kept, or "" when it was removed or was already absent. The
// caller already holds the project's compatibility gate as part of the
// issue write authority, so the project lock is never re-entered here.
// The note never carries a private branch name, a path or a credential:
// the branch is the derived task-branch shape and the Git failure is
// reduced to Safe().
func (s *Server) removeDeliveredTaskBranch(ctx context.Context, pr p.Project, issueID, name, head, base string) string {
	safe := safeBranchName(name)
	rl := s.repoLock(pr)
	if !rl.TryLock() {
		return "kept " + safe + ": repository busy"
	}
	defer rl.Unlock()
	gitDir, err := repoLayout(ctx, pr)
	if err != nil {
		return "kept " + safe + ": repository layout untrusted"
	}
	if gitLocksPresent(gitDir) {
		return "kept " + safe + ": git lock files present"
	}
	ref := "refs/heads/" + name
	tip, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return "kept " + safe + ": branch unreadable (" + Safe(err) + ")"
	}
	if tip == "" {
		return ""
	}
	// A hosted project's protected baseline is the already-fetched
	// remote-tracking ref, and the merge that just confirmed only moved the
	// branch on the remote: without a read of the host baseline the local
	// ref would still predate the merge and the ancestry proof could never
	// succeed at close time. The host's Base read is the same refresh a
	// claim performs under this repository lock — it fetches the base branch
	// into the remote-tracking ref and writes nothing to the remote. A
	// local project's baseline is a local branch and needs no refresh.
	if pr.Kind == "github" {
		if h := s.hosts[pr.Name]; h != nil {
			if _, err := h.Base(ctx); err != nil {
				return "kept " + safe + ": baseline refresh failed (" + Safe(err) + ")"
			}
		}
	}
	baseTip, err := git(ctx, pr.Path, nil, "rev-parse", baselineRef(pr))
	if err != nil || baseTip == "" {
		return "kept " + safe + ": baseline ref unreadable"
	}
	evidence, err := s.deliveredEvidence(ctx, pr, baseTip)
	if err != nil {
		return "kept " + safe + ": decision records unreadable"
	}
	ev, ok := evidence.byBranch[name]
	if !ok || ev.issue != issueID || ev.head != head {
		return "kept " + safe + ": no confirmed delivered record"
	}
	if live := s.leaseNamesBranch(pr.Name, name); live {
		return "kept " + safe + ": active lease"
	}
	if protected, err := protectedBranchNames(ctx, pr); err != nil {
		return "kept " + safe + ": protected branches unreadable"
	} else if protected[name] {
		return "kept " + safe + ": protected branch"
	}
	if checkedOut, err := checkedOutBranches(ctx, pr); err != nil {
		return "kept " + safe + ": worktrees unreadable"
	} else if checkedOut[name] {
		return "kept " + safe + ": checked out in a worktree"
	}
	if evidence.held[name] {
		return "kept " + safe + ": another record still references the branch"
	}
	if tip != head {
		return "kept " + safe + ": branch moved past the delivered tip"
	}
	if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", tip+"^{commit}", baseTip+"^{commit}"); err != nil {
		return "kept " + safe + ": delivered commit not on the protected baseline"
	}
	if ctx.Err() != nil {
		return "kept " + safe + ": cleanup budget exhausted"
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", "-d", ref, tip); err != nil {
		return "kept " + safe + ": reference update refused (" + Safe(err) + ")"
	}
	return ""
}

// leaseNamesBranch reports whether any live lease of the project names
// the branch: a lease shields only the branches it is working on.
func (s *Server) leaseNamesBranch(project, name string) bool {
	_, leased, _ := s.activeLeaseTargets(project)
	return leased[name]
}

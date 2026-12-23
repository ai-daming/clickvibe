package team

import (
	"context"
	"errors"
)

// #691 first-wave skeleton: the shared contracts for the in-flight worker's
// one-way baseline sync. Only the entry points and helper signatures are
// defined here so parallel workers can build against them; every function
// is a safe unavailable stub and the cv_sync tool is not yet exposed in
// tools.go. Later waves fill in the bodies and wire the tool.
//
// File boundaries for parallel workers:
//
//   - this file (worker_sync.go): syncBaseline entry, the private-clone
//     sync helpers, and their failure contract;
//   - tools.go: expose "cv_sync" in toolsFor's worker case only (never in
//     reply rounds, never for the reviewer role); invoke in toolSession
//     via team.syncBaseline;
//   - team.go: member.syncedBase tracking, the done path feeding
//     syncedBase instead of m.start into captureCommits, and the follow-up
//     round's base carried from t.res[m.id].base;
//   - privategit.go stays untouched: importPrivateCommits keeps packing
//     head ^base; its base argument just becomes the synced baseline;
//   - session.go / README.md / docs/design/standalone-team.md: prompt and
//     documentation waves only after the tool exists.
//
// Invariants the bodies must keep (see #691): the worker's private clone
// never regains a writable origin — baseline objects flow one-way from the
// trusted project repository into the private clone, and the merge runs
// entirely inside the sandbox; a dirty worktree or a merge conflict aborts
// cleanly with no residual merge state and an actionable diagnostic; when
// t.base has not advanced, the call is an idempotent no-op reporting the
// up-to-date state; Reviewer sessions never reach this code path.

// errSyncUnavailable marks the not-yet-implemented skeleton: the tool is
// never offered while this is the body, so the sentinel is unreachable
// through any member session.
var errSyncUnavailable = errors.New("cv_sync is not available in this build")

// syncBaseline is the entry point the future cv_sync tool invocation
// reaches for a worker session. It reads the team's current integration
// baseline t.base and, when it has advanced past the member's effective
// baseline (m.syncedBase, initially m.start), merges the new baseline
// commits one-way into the member's private worktree branch.
//
// Contract for the implementing wave:
//
//   - returns the new baseline commit on success (equal to t.base);
//   - t.base unchanged: returns the current baseline with no tree change
//     and an up-to-date status, an idempotent no-op;
//   - dirty worktree or merge conflict: the merge state is aborted so the
//     worktree is left exactly as found, and the error names the cause and
//     the conflicting paths;
//   - reviewers and reply rounds never call this.
//
// Stub: unavailable.
func (t *team) syncBaseline(ctx context.Context, m *member) (string, error) {
	return "", errSyncUnavailable
}

// importBaselineCommits streams the missing baseline objects one-way from
// the trusted project repository into the worker's private clone — the
// mirror image of importPrivateCommits — so the sandboxed merge can run
// without the clone ever holding a writable remote. from is the member's
// current synced baseline, into the team baseline t.base to import.
//
// Stub: unavailable.
func importBaselineCommits(ctx context.Context, repo, wt, from, into string) error {
	return errSyncUnavailable
}

// abortBaselineMerge rolls back any in-progress merge state in the
// worker's private worktree (merge head, MERGE_MSG, index lock) so a
// failed cv_sync leaves the tree exactly as the worker had it. It runs on
// the merge-failure path only and must not discard the worker's own
// uncommitted changes beyond restoring the pre-merge index state.
//
// Stub: unavailable.
func abortBaselineMerge(ctx context.Context, wt string) error {
	return errSyncUnavailable
}

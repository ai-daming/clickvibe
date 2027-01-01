package host

// The desk write-time split creation write for #955: the same operations
// gspm.CreateIssue performs in one atomic step — format the issue message,
// commit-tree onto the pm branch, update the branch reference — split so
// the desk write gate is consulted between the prepared commit object and
// the reference update. The historical no-gate path stays byte-for-byte
// gspm.CreateIssue (local_ignore.go); only a context carrying a gate
// reaches this file.

import (
	"context"
	"fmt"
	"strings"

	gsgit "github.com/gitsocial-org/gitsocial/library/core/git"
	gitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskGateCreate performs the gate-checked creation write and returns the
// created issue from a fresh cache read. Order of operations:
//
//  1. format the message through the library's own gspm.IssueMessage with resolved blocker references;
//  2. commit-tree the prepared message onto the pinned pm tip — the pm
//     branch versions are empty-tree commits, exactly what the library's
//     CreateCommitOnBranch builds — without moving any reference;
//  3. the write-time authorization checkpoint: a refusal here leaves only
//     an unreferenced commit object, the pm branch is untouched;
//  4. the actual reference update (compare-and-swap against the tip read
//     in step 2, so a concurrent writer fails the write closed);
//  5. a cache re-sync makes the new commit readable, and the issue is
//     read back from the cache by its hash before the caller's own fresh
//     readback in local_ignore.go.
func (h *localHost) deskGateCreate(ctx context.Context, ws gitmsg.Workspace, title, body, requestID string, opts gspm.CreateIssueOptions) (protocol.Issue, error) {
	if strings.TrimSpace(title) == "" {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: the issue subject cannot be empty; nothing was written", h.project.Name))
	}
	refs, err := h.localBlockers(protocol.DeclaredDependencies(body))
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	opts.BlockedBy, err = gspm.ResolveHeaderRefs(ws, refs, "blocked-by", gspm.ItemTypeIssue, nil)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	content, err := gspm.IssueMessage(title, body, opts)
	if err != nil {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: %v; nothing was written", h.project.Name, err))
	}
	ref := "refs/heads/" + gspm.PMBranch
	tip, tipErr := gsgit.ReadRef(h.project.Path, ref)
	parent := ""
	if tipErr == nil {
		parent = strings.TrimSpace(tip)
	}
	newHash, err := gsgit.CreateCommitTree(h.project.Path, content, parent)
	if err != nil {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: building the creation commit failed: %v; nothing was written", h.project.Name, err))
	}
	// The write-time authorization checkpoint (#955): the commit object
	// exists now, but no reference points at it. A refusal is a zero-
	// reference outcome; the caller reconciles by reading, never by
	// retrying the write against a stale authorization.
	if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteCreate, requestID); err != nil {
		return protocol.Issue{}, err
	}
	if parent == "" {
		err = gsgit.CreateBranch(h.project.Path, gspm.PMBranch, newHash)
	} else {
		err = gsgit.WriteRefFrom(h.project.Path, ref, newHash, parent)
	}
	if err != nil {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: the pm branch moved while the creation was prepared (tip %s); nothing was written, read the project again", h.project.Name, short(parent)))
	}
	// Ingest the hand-built commit into the pm cache before the readback,
	// exactly as the removal path does after its CAS write.
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: the creation committed %s but the cache sync failed (%v); check the repository before any further write", h.project.Name, short(newHash), err))
	}
	item, itemErr := gspm.GetPMItemByRef(ws, newHash)
	if itemErr != nil || item == nil {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: the creation committed %s but the issue is not readable from the cache (%v); check the repository before any further write", h.project.Name, short(newHash), itemErr))
	}
	return localIssue(gspm.PMItemToIssue(*item)), nil
}

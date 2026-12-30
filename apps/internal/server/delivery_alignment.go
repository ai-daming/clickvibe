package server

import (
	"context"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Two independent merges of the same parents can differ only in commit
// metadata. Start the next review at the PR tip in that case. Never rebind
// the earlier review, and never replace a branch that advanced in between.
func alignMerge(ctx context.Context, pr p.Project, host p.Host, branch, head string, remote p.PR) (string, error) {
	if remote.ID == "" || remote.Branch != branch || remote.Head == head || !p.GitOID(remote.Head) || !p.GitOID(head) || remote.Merged || remote.Closed {
		return head, nil
	}
	identity := func(sha string) (string, error) {
		return git(ctx, pr.Path, nil, "show", "-s", "--format=%T %P", sha, "--")
	}
	local, err := identity(head)
	if err != nil {
		return head, err
	}
	if reader, ok := host.(interface {
		FetchCommit(context.Context, string) error
	}); ok {
		if err := reader.FetchCommit(ctx, remote.Head); err != nil {
			return head, err
		}
	}
	other, err := identity(remote.Head)
	if err != nil || len(strings.Fields(other)) != 3 {
		return head, err
	}
	next := remote.Head
	if other != local {
		// The PR can still point at a parallel merge from an earlier
		// round. Only bridge a single missing merge, never a series of external edits.
		missing, err := git(ctx, pr.Path, nil, "rev-list", "--count", "--max-count=2", head+".."+remote.Head)
		if err != nil || missing != "1" {
			return head, err
		}
		first := strings.Fields(other)[1]
		merges, err := git(ctx, pr.Path, nil, "log", "--merges", "--ancestry-path", "--format=%T %P", first+".."+head, "--")
		if err != nil {
			return head, err
		}
		if !strings.Contains("\n"+merges+"\n", "\n"+other+"\n") {
			ok, err := subsumedBaselineMerge(ctx, pr, head, remote, strings.Fields(other), strings.Fields(local)[0])
			if err != nil || !ok {
				return head, err
			}
		}
		// Keep all later work, make the next normal push a fast-forward
		// and send this new commit through fresh review and checks.
		next, err = git(ctx, pr.Path, nil, "-c", "user.name=ClickVibe Server", "-c", "user.email=server@clickvibe", "-c", "commit.gpgsign=false", "commit-tree", strings.Fields(local)[0], "-p", head, "-p", remote.Head, "-m", "Reconcile equivalent PR merge with later candidate")
		if err != nil {
			return head, err
		}
	}
	if !p.GitOID(next) {
		return head, fmt.Errorf("invalid reconciliation commit")
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "refs/heads/"+branch, next, head); err != nil {
		return head, err
	}
	return next, nil
}

// Both parents are already reachable (only the merge itself was missing).
// A skipped baseline has no identical local merge. Prove that the PR
// merged a target ancestor without edits and that integrating it now
// leaves the complete candidate unchanged, including modes and deletions.
func subsumedBaselineMerge(ctx context.Context, pr p.Project, head string, remote p.PR, parts []string, tree string) (bool, error) {
	if !p.GitOID(remote.Base) {
		return false, nil
	}
	onTarget, err := isAncestorSHA(ctx, pr, parts[2], remote.Base)
	if err != nil || !onTarget {
		return false, err
	}
	firstOnTarget, err := isAncestorSHA(ctx, pr, parts[1], remote.Base)
	if err != nil || firstOnTarget {
		return false, err
	}
	original, err := synthTreeSHA(ctx, pr.Path, parts[1], parts[2])
	if err != nil || original != parts[0] {
		return false, nil
	}
	combined, err := synthTreeSHA(ctx, pr.Path, head, remote.Head)
	return err == nil && combined == tree, nil
}

// Persist only the last unconfirmed publication across claims and restarts.
type publicationMismatch struct {
	Branch, Candidate, Base, PR, Remote string
}

func publicationKey(branch, head, base string, actual p.PR) publicationMismatch {
	return publicationMismatch{Branch: branch, Candidate: head, Base: base, PR: actual.ID, Remote: actual.Head}
}

func (s *Server) changedCandidate(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR) error {
	x := d.Delivery
	if x.Pending == "publish" && actual.ID != "" && actual.Head != "" && actual.Head != x.PR.Head && !actual.Closed && !actual.Merged {
		key := publicationKey(x.PR.Branch, x.PR.Head, x.PR.Base, actual)
		reason := p.Diagnostic(fmt.Sprintf("候选 %s 发布未确认，PR %s 仍指向 %s", shortDigest(key.Candidate), shortDigest(key.PR), shortDigest(key.Remote)))
		if d.PublicationMismatch != nil && *d.PublicationMismatch == key {
			reason += "。相同版本重复发布失败，已暂停。请核对分支历史和推送权限后恢复。"
			s.auditDelivery(pr, i, d, "publish", attemptRefused, reason)
			keepRound(d, reason)
			d.Delivery = nil
			d.Wait = nil
			laneClear(d)
			d.Hold = "paused"
			d.clearResult()
			d.Detail = reason
			return d.save(ctx, pr, i.ID)
		}
		d.PublicationMismatch = &key
		return s.returnToLead(ctx, pr, i, d, p.Diagnostic(reason+"，退回 Lead 核对分支历史与发布失败原因。"))
	}
	cause := p.Diagnostic(fmt.Sprintf("pending write unconfirmed: PR id %s head %s", actual.ID, actual.Head))
	return s.returnToLead(ctx, pr, i, d, "候选 PR 在交付确认期间被外部改动（"+cause+"），退回独立核对。")
}

// markUncertain makes the explicit human verification marker authoritative.
func (x *delivery) markUncertain() {
	if x != nil {
		x.Uncertain, x.UncertainResolved = true, false
	}
}

// clearUncertain resolves an explicit marker while remembering that a
// cleared marker is still authoritative over stale legacy detail text.
func (x *delivery) clearUncertain() {
	if x == nil {
		return
	}
	if x.Uncertain {
		x.UncertainResolved = true
	}
	x.Uncertain = false
	x.UncertainNotice = ""
}

// deliveryRequiresHuman reports whether a delivery hold is the human
// verification stop s.uncertain persisted, rather than the automatic
// first-read reconciliation window. The explicit marker is authoritative.
// Records saved before the marker existed are recognized from the exact
// evidence s.uncertain wrote: "<pending>: <cause>". A pre-merge breakpoint
// (#688) writes the same "merge: " prefix but is a resumable human pause
// with its own recovery path, never an uncertain receipt. A fresh automatic
// window writes "Checking PR publication"/"Checking merge", and the gate's
// rest refusal keeps its prior "checks: " detail under its gate pending, so
// those legacy records stay on their existing paths.
func deliveryRequiresHuman(d *decision) bool {
	x := d.Delivery
	if x == nil {
		return false
	}
	if x.Uncertain {
		return true
	}
	if x.UncertainResolved {
		return false
	}
	if preMergeHold(d) {
		return false
	}
	if d.Hold != "needs_input" || d.Wait != nil || x.Pending == "" {
		return false
	}
	return strings.HasPrefix(d.Detail, x.Pending+": ")
}

// uncertainNoticeID derives the stable notification identifier of one
// uncertain delivery receipt: the same issue, pending stage and candidate
// receipt always derive the same id across repeated scans and restarts,
// while a genuinely different receipt derives a new one. The channel and
// Web receivers dedupe on it, and the persisted identifier suppresses a
// repeated scan in the Server itself before any callback is booked.
func uncertainNoticeID(project, issue string, d *decision) string {
	x := d.Delivery
	if x == nil {
		return ""
	}
	return hash("uncertain", project, issue, x.Pending, x.PR.ID, x.PR.Branch, x.PR.Head, x.PR.Base, x.Review.Digest, fmt.Sprintf("%d", x.Review.Round))
}

// armUncertain marks the delivery as a human verification hold and arms
// its stable notice identifier when this uncertain state has not been
// announced yet. It returns the identifier to announce, or "" when the
// same state is already marked/notified. The caller must persist before
// emitting the notice.
func armUncertain(d *decision, project, issue string) string {
	x := d.Delivery
	if x == nil {
		return ""
	}
	x.Uncertain, x.UncertainResolved = true, false
	id := uncertainNoticeID(project, issue, d)
	if id == "" || x.UncertainNotice == id {
		return ""
	}
	x.UncertainNotice = id
	return id
}

// Surface only work that the receipt scan can advance. A post-merge
// requirement change cannot be resolved by waiting for a receipt.
func reconcilingDelivery(d *decision, i p.Issue) bool {
	x := d.Delivery
	if d.Hold != "needs_input" || x == nil || x.Issue != i.ID || preMergeHold(d) || d.Proposal != nil || deliveryRequiresHuman(d) {
		return false
	}
	if x.PR.Merged && x.Review.Digest != "" && digest(i) != x.Review.Digest {
		return false
	}
	switch x.Pending {
	case "publish", "review", "merge", "close", "gate", "checks":
		return true
	}
	return false
}

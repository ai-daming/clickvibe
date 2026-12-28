// Proof-verified removal of the GitHub temporary-ignore label. The single
// guarded write this host ever issues on an issue's labels: it runs only
// after the stored proof — minted from the original create write's own
// response — proves, from repository facts, that the current label is the
// created object attached to that exact issue and has been attached
// continuously since creation. The one known narrow race that remains is
// a human removing and re-adding the same label AFTER the history
// verification completes and BEFORE the delete lands; every human change
// visible in the history preserves the label instead. See
// protocol.TemporaryIgnoreProofHost.
package github

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// RemoveTemporaryIgnoreWithProof removes TemporaryIgnoreLabel from the
// issue created by requestID, but only after the stored proof proves,
// from repository facts, that the label currently on the issue is the
// very label object the proof's create write attached to that exact
// issue, attached continuously since then:
//
//   - the issue carries the request marker (request binding, unchanged);
//   - the current labels and every history page demonstrably come from
//     the proof's issue node id;
//   - the issue's current labels contain a label whose node id equals the
//     proof's node id AND whose name is still the temporary ignore label
//     (a recreated look-alike has a different id; a renamed label fails
//     the name check — both preserve);
//   - the complete paginated label history contains, for that exact id,
//     exactly one LabeledEvent and zero UnlabeledEvents (a human removal
//     or a later re-attach produces an UnlabeledEvent or a second
//     LabeledEvent — both preserve);
//   - every label history event is identifiable (an unknown typename, a
//     nil or id-less label preserves), the pagination is complete, and
//     the totals stay within the verification bound.
//
// Every failure above is zero-write: the known issue is returned with a
// PreflightError naming the preserved label and the reason. The single
// removal write is issued by label id (removeLabelsFromLabelable), then a
// fresh read-back decides the outcome; an uncertain receipt is reconciled
// by reading the facts, never by rewriting. When a write happened but the
// read-back fails, the PRE-WRITE snapshot is returned with an error that
// says so — the caller must never treat it as current evidence.
func (h *Host) RemoveTemporaryIgnoreWithProof(ctx context.Context, issueID, requestID, proof string) (protocol.Issue, error) {
	p, ok := parseProof(proof)
	if requestID == "" {
		return protocol.Issue{}, &failure{phase: "remove temporary ignore", cause: "request id is empty"}
	}
	issue, err := h.removeTemporaryIgnorePreflight(ctx, issueID, requestID)
	if err != nil || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		// Preflight failure (fails closed), or the label is already absent:
		// read-only reconciliation, same as the plain path.
		return issue, err
	}
	if !ok {
		// The label is present but the credential does not prove ownership:
		// preserve it untouched. Nothing was written.
		return issue, preservedLabelError(issue.ID,
			"the stored credential does not prove this label came from the original create write (proof lost, unusable or absent), so it is preserved")
	}

	nodeNum, nerr := strconv.Atoi(strings.TrimSpace(issue.ID))
	if nerr != nil {
		return issue, &failure{phase: "remove temporary ignore", cause: "issue id is not a number"}
	}
	_, labels, events, ferr := h.ignoreFacts(ctx, nodeNum, p.IssueNodeID)
	if ferr != nil {
		// Unreadable, incomplete, or not bound to the proven issue node:
		// preserve, zero writes, bounded diagnostic with the cause kept.
		return issue, preservedLabelError(issue.ID,
			"the label history could not be verified exhaustively: "+errString(ferr))
	}

	current := findLabelByID(labels, p.NodeID)
	if current == nil {
		return issue, preservedLabelError(issue.ID,
			"no current label carries the created label's node id (the label was renamed away, removed or recreated), so it is preserved")
	}
	if !strings.EqualFold(current.Name, protocol.TemporaryIgnoreLabel) {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the created label object was renamed to %q and no longer matches %q, so it is preserved", current.Name, protocol.TemporaryIgnoreLabel))
	}

	labeled, unlabeled, unidentifiable := 0, 0, 0
	for _, e := range events {
		// The typename is judged FIRST: an event type this contract does
		// not know is unidentifiable history even when its label id does
		// not match the proof — the proof cannot vouch for what it cannot
		// read.
		switch e.Type {
		case "LabeledEvent", "UnlabeledEvent":
		default:
			unidentifiable++
			continue
		}
		if e.Label == nil || e.Label.ID == "" {
			unidentifiable++
			continue
		}
		if e.Label.ID != p.NodeID {
			continue // history of other labels, including the required one
		}
		switch e.Type {
		case "LabeledEvent":
			labeled++
		case "UnlabeledEvent":
			unlabeled++
		}
	}
	if unidentifiable > 0 {
		return issue, preservedLabelError(issue.ID,
			"the label history contains unidentifiable label events, so ownership cannot be proven and the label is preserved")
	}
	if unlabeled > 0 {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the label history shows %d removal event(s) of this label (a human removed it), so it is preserved", unlabeled))
	}
	if labeled != 1 {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the label history shows %d attach event(s) of this label where the create write accounts for exactly one, so it is preserved", labeled))
	}

	// Desk write-time authorization checkpoint (#955): every history
	// verification above has passed, so the single removeLabels mutation
	// is the very next external step; a refusal is a zero-write outcome.
	if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteRelease, requestID); err != nil {
		return issue, err
	}
	// Proven: one guarded, single write by label id, bound to the proven
	// issue node.
	mutation := fmt.Sprintf(
		`mutation{removeLabelsFromLabelable(input:{labelableId:%s,labelIds:[%s],clientMutationId:"clickvibe-remove-ti-%d"}){clientMutationId}}`,
		strconvQuote(p.IssueNodeID), strconvQuote(p.NodeID), nodeNum)
	if _, werr := h.graphql(ctx, "remove temporary ignore", mutation, nil); werr != nil {
		// Uncertain receipt: read the facts, never rewrite blindly.
		fresh, rerr := h.Get(ctx, issue.ID)
		if rerr != nil {
			return issue, &failure{phase: "remove temporary ignore",
				cause: "removal write result unknown (" + errString(werr) + ") and the read-back failed: " + errString(rerr) +
					"; the returned issue is the PRE-WRITE snapshot — the current labels could not be confirmed, retry the read only"}
		}
		if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
			return fresh, &failure{phase: "remove temporary ignore",
				cause: "removal write reported " + errString(werr) + " and the fresh read still shows the label; the outcome stays unresolved and nothing was rewritten"}
		}
		return fresh, nil
	}

	// Fresh read-back after the write: the caller sees the labels as the
	// backend holds them now.
	fresh, rerr := h.Get(ctx, issue.ID)
	if rerr != nil {
		// The write was accepted but its effect cannot be confirmed: return
		// the pre-write snapshot explicitly labelled as such, never as
		// current evidence.
		return issue, &failure{phase: "remove temporary ignore",
			cause: "removal write was accepted but the read-back failed: " + errString(rerr) +
				"; the returned issue is the PRE-WRITE snapshot — the current labels could not be confirmed, retry the read only"}
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		return fresh, &failure{phase: "remove temporary ignore",
			cause: "the fresh read-back still shows " + protocol.TemporaryIgnoreLabel + "; the removal did not take effect and nothing was rewritten"}
	}
	return fresh, nil
}

// removeTemporaryIgnorePreflight carries the request binding and absence
// reconciliation shared by the plain and proof removals: verify the issue
// is readable and carries this request's marker before anything else, and
// treat an already-absent label as a read-only fact. Every preflight
// failure happens before any write, so it is wrapped in a PreflightError
// — the caller must be able to distinguish "nothing written, may retry"
// from an uncertain mutation instead of left pending forever.
func (h *Host) removeTemporaryIgnorePreflight(ctx context.Context, issueID, requestID string) (protocol.Issue, error) {
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	num, err := issueNumber(issueID)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	before, err := h.Get(ctx, num)
	if err != nil {
		// Without a readable issue the request binding cannot be verified:
		// fail closed, no mutation.
		return protocol.Issue{}, &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
			cause: "cannot verify that issue #" + num + " carries this request's marker: " + errString(err)}}
	}
	if !strings.Contains(before.Body, RequestMarker(requestID)) {
		return before, &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
			cause: "issue #" + num + " does not carry this request's marker; refusing to change its labels"}}
	}
	return before, nil
}

// preservedLabelError wraps a zero-write preserve decision in a
// PreflightError so the caller can distinguish "nothing written" from
// "write result unknown". The message always names the preserved label.
func preservedLabelError(issueID, reason string) error {
	return &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
		cause: protocol.TemporaryIgnoreLabel + " on issue #" + issueID + " is preserved: " + reason + "; no write was issued"}}
}

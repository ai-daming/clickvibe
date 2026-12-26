// Temporary-ignore capability of the GitHub host: a protected create whose
// labels — the required project label, the clickvibe:ignore exclusion and
// the request marker — land in the same issue-create write, and a removal
// that touches only the exclusion label after verifying the issue belongs
// to the original request. See protocol.TemporaryIgnoreHost for the
// contract these methods implement.
package github

import (
	"context"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CreateWithTemporaryIgnore creates the issue with TemporaryIgnoreLabel,
// the project's required label and the request marker in the single
// `gh issue create --label … --label …` write GitHub natively supports, so
// the issue is never claimable from the moment it exists. No
// create-then-label fallback exists: if that sequence were ever required,
// the method must fail before any mutation instead.
func (h *Host) CreateWithTemporaryIgnore(ctx context.Context, title, body, requestID string) (protocol.Issue, error) {
	if requestID == "" {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "request id is empty"}
	}
	marker := RequestMarker(requestID)
	fullBody := createBody(body, requestID)

	// Same preflight as the ordinary create: an unparsable search is a
	// preflight failure (nothing was written) the caller may retry safely.
	issue, found, err := h.findCreate(ctx, requestID)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	if found {
		if !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
			// The same request already produced an ordinary issue. Reusing it
			// cannot grant the protection the request now asks for, and a
			// second create would duplicate the request's issue: fail without
			// writing and let the caller decide.
			return issue, &failure{phase: "create issue",
				cause: "request " + requestID + " already created issue #" + issue.ID + " without " + protocol.TemporaryIgnoreLabel + "; a protected creation cannot reuse it"}
		}
		return issue, nil
	}

	args := []string{"issue", "create", "--repo", h.project.Repo,
		"--title", title, "--body", fullBody}
	if h.project.RequiredLabel != "" {
		args = append(args, "--label", h.project.RequiredLabel)
	}
	args = append(args, "--label", protocol.TemporaryIgnoreLabel)

	out, werr := h.gh(ctx, "create issue", args...)
	if werr != nil || issueNumberFromURL(out) == "" {
		// Uncertain write (CLI error or lost URL receipt): re-read the same
		// marker once before failing; never blind-write a duplicate issue.
		if rec, found, rerr := h.findCreate(ctx, requestID); rerr == nil && found {
			return h.verifyProtectedCreate(rec, marker)
		}
	}
	if werr != nil {
		return protocol.Issue{}, werr
	}
	num := issueNumberFromURL(out)
	if num == "" {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "create did not return an issue URL to read back"}
	}
	fresh, gerr := h.Get(ctx, num)
	if gerr != nil {
		// The identity is confirmed by the create receipt even though the
		// fresh read failed; the caller keeps the issue and reconciles.
		return protocol.Issue{ID: num}, gerr
	}
	return h.verifyProtectedCreate(fresh, marker)
}

// verifyProtectedCreate judges the fresh read-back of a protected create:
// the marker and required label must be present, and a missing
// TemporaryIgnoreLabel is the known issue plus an error — the caller
// reports the actual risk instead of claiming protection.
func (h *Host) verifyProtectedCreate(fresh protocol.Issue, marker string) (protocol.Issue, error) {
	if !strings.Contains(fresh.Body, marker) {
		return fresh, &failure{phase: "create issue", cause: "read back missing the idempotency marker"}
	}
	if h.project.RequiredLabel != "" && !hasLabel(fresh.Labels, h.project.RequiredLabel) {
		return fresh, &failure{phase: "create issue", cause: "read back missing required label " + h.project.RequiredLabel}
	}
	if !hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		return fresh, &failure{phase: "create issue",
			cause: "read back missing " + protocol.TemporaryIgnoreLabel + "; the issue is not protected from claiming"}
	}
	return fresh, nil
}

// RemoveTemporaryIgnore removes TemporaryIgnoreLabel from the issue the
// request created, after establishing from the repository itself that the
// issue carries that request's marker. Ownership that cannot be verified
// — an unreadable issue, a missing or foreign marker — fails closed with
// no label write at all. An issue that already lacks the label is a fact
// of absence, never a reason to write again: the removal returns the
// fresh issue without mutating, whether the label was removed by a lost
// earlier receipt or by a human decision. Otherwise the removal is one
// `gh issue edit --remove-label` for the exclusion label only, confirmed
// by a fresh read.
func (h *Host) RemoveTemporaryIgnore(ctx context.Context, issueID, requestID string) (protocol.Issue, error) {
	num, err := issueNumber(issueID)
	if err != nil {
		return protocol.Issue{}, err
	}
	before, err := h.Get(ctx, num)
	if err != nil {
		// Without a readable issue the request binding cannot be verified:
		// fail closed, no mutation.
		return protocol.Issue{}, &failure{phase: "remove temporary ignore",
			cause: "cannot verify that issue #" + num + " belongs to request " + requestID + ": " + errString(err)}
	}
	marker := RequestMarker(requestID)
	if !strings.Contains(before.Body, marker) {
		return before, &failure{phase: "remove temporary ignore",
			cause: "issue #" + num + " does not carry the marker of request " + requestID + "; refusing to change its labels"}
	}
	if !hasLabel(before.Labels, protocol.TemporaryIgnoreLabel) {
		// Already absent — read-only reconciliation wins over any write.
		return before, nil
	}

	_, werr := h.gh(ctx, "remove temporary ignore",
		"issue", "edit", num, "--repo", h.project.Repo,
		"--remove-label", protocol.TemporaryIgnoreLabel)
	fresh, rerr := h.Get(ctx, num)
	if rerr != nil {
		if werr == nil {
			return protocol.Issue{ID: num}, markWrite(&failure{phase: "remove temporary ignore",
				cause: "label removal accepted but read-back failed: " + errString(rerr)})
		}
		// The removal command ran and its outcome is unknown however this
		// read failed: the caller reconciles by reading the repository.
		return protocol.Issue{ID: num}, markWrite(werr)
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		return fresh, &failure{phase: "remove temporary ignore",
			cause: protocol.TemporaryIgnoreLabel + " is still present after the removal; the issue remains excluded from claiming"}
	}
	return fresh, nil
}

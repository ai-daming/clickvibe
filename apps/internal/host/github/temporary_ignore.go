// Temporary-ignore capability of the GitHub host: a protected create whose
// labels — the required project label, the clickvibe:ignore exclusion and
// the request marker — land in the same issue-create write, and a removal
// path that never deletes labels because GitHub offers no guarded label
// write. See protocol.TemporaryIgnoreHost for the contract these methods
// implement.
package github

import (
	"context"
	"fmt"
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
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	marker := RequestMarker(requestID)
	fullBody := createBody(body, requestID)

	// Same preflight as the ordinary create: an unparsable search is a
	// preflight failure (nothing was written) the caller may retry safely.
	issue, found, err := h.findCreate(ctx, requestID)
	if found {
		if err != nil {
			// The located issue could not be fresh-read; keep the known ID.
			return issue, err
		}
		if !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
			// The same request already produced an ordinary issue. Reusing it
			// cannot grant the protection the request now asks for, and a
			// second create would duplicate the request's issue: fail without
			// writing and let the caller decide.
			return issue, &failure{phase: "create issue",
				cause: "issue #" + issue.ID + " of the same request already exists without " + protocol.TemporaryIgnoreLabel + "; a protected creation cannot reuse it"}
		}
		return h.verifyProtectedCreate(issue, marker)
	}
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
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
		if rec, found, rerr := h.findCreate(ctx, requestID); found {
			if rerr != nil {
				// Identity located, fresh read failed; keep the known ID.
				return rec, rerr
			}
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
// the request marker must be present, and the exclusion label is checked
// FIRST because a missing clickvibe:ignore is the actual claiming risk,
// reported even when other fields are missing too.
func (h *Host) verifyProtectedCreate(fresh protocol.Issue, marker string) (protocol.Issue, error) {
	if !hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		return fresh, &failure{phase: "create issue",
			cause: "read back missing " + protocol.TemporaryIgnoreLabel + "; the issue is not protected from claiming"}
	}
	if !strings.Contains(fresh.Body, marker) {
		return fresh, &failure{phase: "create issue", cause: "read back missing the idempotency marker"}
	}
	if h.project.RequiredLabel != "" && !hasLabel(fresh.Labels, h.project.RequiredLabel) {
		return fresh, &failure{phase: "create issue", cause: "read back missing required label " + h.project.RequiredLabel}
	}
	return fresh, nil
}

// RemoveTemporaryIgnore never removes the label. GitHub exposes no
// conditional or guarded label write — the REST endpoint
// `DELETE /repos/{repo}/issues/{n}/labels/{name}` and the GraphQL
// `removeLabelsFromLabelable` mutation carry no precondition, ETag guard
// or optimistic-concurrency token — so a human remove/re-add between any
// read and the delete cannot be excluded by the API, and the request
// marker alone never proves who owns the label currently on the issue.
// An automatic removal therefore cannot be performed safely, and this
// host refuses to issue any label deletion:
//   - a readable issue carrying the request's marker but still showing
//     TemporaryIgnoreLabel is returned unchanged WITH an error naming the
//     preserved label; the caller and the user decide what happens next
//     (a human may remove the label by hand);
//   - a readable issue carrying the marker WITHOUT the label is a fact of
//     absence, reconciled read-only: the fresh issue is returned with no
//     write, whether the label was removed by a lost earlier receipt or
//     by a human decision;
//   - an unreadable issue or a missing/foreign marker fails closed with
//     zero writes and no claim of protection.
func (h *Host) RemoveTemporaryIgnore(ctx context.Context, issueID, requestID string) (protocol.Issue, error) {
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	num, err := issueNumber(issueID)
	if err != nil {
		return protocol.Issue{}, err
	}
	before, err := h.Get(ctx, num)
	if err != nil {
		// Without a readable issue the request binding cannot be verified:
		// fail closed, no mutation.
		return protocol.Issue{}, &failure{phase: "remove temporary ignore",
			cause: "cannot verify that issue #" + num + " carries this request's marker: " + errString(err)}
	}
	marker := RequestMarker(requestID)
	if !strings.Contains(before.Body, marker) {
		return before, &failure{phase: "remove temporary ignore",
			cause: "issue #" + num + " does not carry this request's marker; refusing to change its labels"}
	}
	if !hasLabel(before.Labels, protocol.TemporaryIgnoreLabel) {
		// Already absent — read-only reconciliation wins over any write.
		return before, nil
	}
	// The label is still on the issue: it is preserved untouched. An
	// automatic delete would be unguarded against a human remove/re-add
	// and unproven in ownership, so the known issue is returned with the
	// reason instead of any write. The refusal is wrapped in a
	// PreflightError: this call performed no write, so the caller can
	// distinguish "nothing written" from "write result unknown".
	return before, &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
		cause: protocol.TemporaryIgnoreLabel + " is still on issue #" + num + " and is preserved: GitHub offers no guarded label removal, so automatic removal is not safe and is not attempted; remove the label by hand or decide how to proceed"}}
}

// requiredLabelConflicts refuses a temporary-ignore operation when the
// project's required label is the same label the temporary mechanism
// uses: removing it would strip the project's own admission requirement,
// and a create carrying it as temporary could never be undone. Nothing
// has been written when this fires.
func requiredLabelConflicts(project protocol.Project) error {
	if project.RequiredLabel == "" || !strings.EqualFold(project.RequiredLabel, protocol.TemporaryIgnoreLabel) {
		return nil
	}
	return &failure{phase: "temporary ignore",
		cause: fmt.Sprintf("the required label %q is the temporary ignore label %q itself; the temporary operation would create or remove the project's own admission requirement, so it was refused before any write", project.RequiredLabel, protocol.TemporaryIgnoreLabel)}
}

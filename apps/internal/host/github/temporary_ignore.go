// Temporary-ignore capability of the GitHub host: a protected create whose
// labels — the required project label, the clickvibe:ignore exclusion and
// the request marker — land in the same issue-create write, and the plain
// removal path that preserves the label unless a proof proves ownership
// (see temporary_ignore_proof.go). See protocol.TemporaryIgnoreHost for
// the contract these methods implement.
package github

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CreateWithTemporaryIgnore creates the issue with TemporaryIgnoreLabel,
// the project's required label and the request marker in one atomic write
// — the same GraphQL createIssue write the proof-carrying variant issues —
// so the issue is never claimable from the moment it exists. The proof
// credential is not surfaced through the plain interface: a caller that
// needs a later automatic removal must call CreateWithTemporaryIgnoreProof.
// No create-then-label fallback exists: if that sequence were ever
// required, the method must fail before any mutation instead.
func (h *Host) CreateWithTemporaryIgnore(ctx context.Context, title, body, requestID string) (protocol.Issue, error) {
	issue, _, err := h.CreateWithTemporaryIgnoreProof(ctx, title, body, requestID)
	return issue, err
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

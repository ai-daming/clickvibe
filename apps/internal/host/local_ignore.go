// local_ignore.go - the local backend's optional temporary-ignore
// capability (#951). GitSocial issues carry labels in the same commit that
// creates them, so the temporary ignore label, the project's required
// label and the request marker go out in one creation write — no
// create-then-label window exists. Removal is a selective label edit: the
// fresh label set minus the temporary label, one write, then a fresh
// readback that must confirm both the removal and that every other label
// survived. Ownership comes from the issue's request marker; a marker that
// cannot be verified fails closed before any write.
package host

import (
	"context"
	"fmt"

	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CreateWithTemporaryIgnore creates a GitSocial issue whose creation commit
// already carries the temporary ignore label next to the request marker and
// the project's required label. A requestID is mandatory: without it no
// later removal could verify ownership, so the create is refused before any
// write. A replay of the same request returns the existing issue without
// writing. The returned issue is read back fresh; when the readback lacks
// the temporary label the issue is returned together with an error naming
// the discrepancy, so the caller reports the actual risk instead of a
// protection that may not exist.
func (h *localHost) CreateWithTemporaryIgnore(ctx context.Context, title, body, requestID string) (protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, err
	}
	if requestID == "" {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: a request ID is required so the temporary label can be removed only by its own request; nothing was written", h.project.Name))
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, err
	}
	ws := h.workspace()
	marker := requestDigest(requestID)
	// One authoritative request: read back before writing, and never create
	// when the read fails, or a replay could double-book.
	issue, found, err := h.findCreateLocked(requestID)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	if found {
		return issue, nil
	}
	opts := gspm.CreateIssueOptions{}
	opts.Labels = append(opts.Labels, gspm.Label{Scope: issueLabelScope, Value: marker})
	if h.project.RequiredLabel != "" {
		opts.Labels = append(opts.Labels, gspm.Label{Value: h.project.RequiredLabel})
	}
	opts.Labels = append(opts.Labels, gspm.Label{Value: protocol.TemporaryIgnoreLabel})
	res := gspm.CreateIssue(ws, title, body, opts)
	if !res.Success {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	// Fresh readback: judge the repository, not the write's own report.
	back, err := h.issueLocked(ws, res.Data.ID)
	if err != nil {
		return protocol.Issue{}, err
	}
	if !hasLabel(back.Labels, protocol.TemporaryIgnoreLabel) {
		return back.Issue, errCause("temporary ignore create", fmt.Sprintf("project %q: issue %s exists but the fresh readback lacks %s; it may be claimable now", h.project.Name, back.ID, protocol.TemporaryIgnoreLabel))
	}
	return back.Issue, nil
}

// RemoveTemporaryIgnore removes only the temporary ignore label from the
// issue of issueID, after the issue's request marker proves it belongs to
// requestID's original create. Everything else — human-added labels, the
// required label, the request marker — is preserved: the removal writes the
// fresh label set minus the temporary label, exactly one write, then reads
// back fresh. A write whose outcome stays unclear is settled by reading,
// never by a second write. When the fresh readback still shows the label,
// or another label went missing, the issue is returned with an error; the
// caller reports the actual state, not a protection.
func (h *localHost) RemoveTemporaryIgnore(ctx context.Context, issueID, requestID string) (protocol.Issue, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Issue{}, err
	}
	if requestID == "" {
		return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: a request ID is required to verify ownership; nothing was written", h.project.Name))
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{}, err
	}
	ws := h.workspace()
	current, err := h.issueLocked(ws, issueID)
	if err != nil {
		return protocol.Issue{}, err
	}
	if requestOf(current.raw.Labels) != requestDigest(requestID) {
		return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s does not carry the request marker of this request; ownership cannot be verified, no labels changed", h.project.Name, issueID))
	}
	if !hasLabel(current.Labels, protocol.TemporaryIgnoreLabel) {
		// Current repository facts establish absence; reconcile read-only.
		return current.Issue, nil
	}
	remaining := make([]gspm.Label, 0, len(current.raw.Labels))
	for _, label := range current.raw.Labels {
		if label.Scope == "" && label.Value == protocol.TemporaryIgnoreLabel {
			continue
		}
		remaining = append(remaining, label)
	}
	res := gspm.UpdateIssue(ws, issueID, gspm.UpdateIssueOptions{Labels: &remaining})
	// Whatever the write reports, the next fact is a read, not another write.
	after, readErr := h.issueLocked(ws, issueID)
	if readErr != nil {
		if res.Success {
			return protocol.Issue{}, readErr
		}
		return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: write failed (%s) and readback failed (%s); check the repository before any further write", h.project.Name, issueID, res.Error.Code, readErr))
	}
	if res.Success {
		if hasLabel(after.Labels, protocol.TemporaryIgnoreLabel) {
			return after.Issue, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the write succeeded but the fresh readback still shows %s; do not repeat the removal without checking for a manual decision", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
		}
		if lost := missingOtherLabels(current.raw.Labels, after.raw.Labels); lost != "" {
			return after.Issue, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the removal dropped unexpected label(s) %s; report the actual state", h.project.Name, issueID, lost))
		}
		return after.Issue, nil
	}
	if hasLabel(after.Labels, protocol.TemporaryIgnoreLabel) {
		return after.Issue, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: write failed (%s) and the label is still present; do not retry without checking for a manual decision", h.project.Name, issueID, res.Error.Code))
	}
	// The write reported failure, but the repository shows the removal took
	// effect; the fresh facts stand.
	return after.Issue, nil
}

// issueLocked reads one issue fresh and keeps its native form for label
// decisions. The caller holds cacheMu.
func (h *localHost) issueLocked(ws gsgitmsg.Workspace, id string) (nativeIssue, error) {
	res := gspm.GetIssue(ws, id)
	if !res.Success {
		if res.Error.Code == "NOT_FOUND" {
			return nativeIssue{}, errCause("temporary ignore", fmt.Sprintf("project %q: issue %s: not found", h.project.Name, id))
		}
		return nativeIssue{}, errCause("temporary ignore", fmt.Sprintf("project %q: issue %s: %s: %s", h.project.Name, id, res.Error.Code, res.Error.Message))
	}
	return nativeIssue{Issue: localIssue(res.Data), raw: res.Data}, nil
}

// nativeIssue pairs the mapped protocol record with the native labels the
// removal edits and ownership checks inspect.
type nativeIssue struct {
	protocol.Issue
	raw gspm.Issue
}

// missingOtherLabels names the first plain label present in before but
// absent from after, ignoring the temporary label itself. "" means nothing
// else was lost.
func missingOtherLabels(before, after []gspm.Label) string {
	for _, label := range before {
		if label.Scope == "" && label.Value == protocol.TemporaryIgnoreLabel {
			continue
		}
		found := false
		for _, keep := range after {
			if keep == label {
				found = true
				break
			}
		}
		if !found {
			return labelString(label)
		}
	}
	return ""
}

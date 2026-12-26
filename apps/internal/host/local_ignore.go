// local_ignore.go - the local backend's optional temporary-ignore
// capability (#951). GitSocial issues carry labels in the same commit that
// creates them, so the temporary ignore label, the project's required
// label and the request marker go out in one creation write — no
// create-then-label window exists. Removal is a selective label edit: the
// fresh label set minus the temporary label, one write, then a fresh
// readback that must confirm both the removal and that every other label
// survived. Two conditions gate the write: the issue's request marker
// binds it to this request, and the pm branch's commit history proves
// that the label present now is the one the issue was born with — carried
// by the creation commit and present in every version since. A marker
// alone cannot prove that: a human may have removed the label and re-added
// it, and the next version of that history fails the continuity check, so
// the removal refuses and the manual decision stands.
package host

import (
	"context"
	"fmt"
	"strings"

	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gsprotocol "github.com/gitsocial-org/gitsocial/library/core/protocol"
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
// issue of issueID. Everything else — human-added labels, the required
// label, the request marker — is preserved: the removal writes the fresh
// label set minus the temporary label, exactly one write, then reads back
// fresh. A write whose outcome stays unclear is settled by reading, never
// by a second write. When the fresh readback still shows the label, or
// another label went missing, the issue is returned with an error; the
// caller reports the actual state, not a protection.
//
// The write runs only against a verified unchanged repository version:
// the version whose history proved birth and continuity must still be the
// latest when the removal commits. A repository that keeps changing under
// the read fails the removal with nothing written.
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
	// Decision loop: every candidate version passes ownership and history
	// provenance, and a second fresh read must show the candidate still is
	// the latest version, before the one write runs. Changed versions are
	// reconciled by reading again, never by writing against stale facts.
	var current nativeIssue
	var prevLatest string
	checked, stable := false, false
	for attempt := 0; attempt < unchangedVersionAttempts; attempt++ {
		fresh, readErr := h.issueLocked(ws, issueID)
		if readErr != nil {
			return protocol.Issue{}, readErr
		}
		if requestOf(fresh.raw.Labels) != requestDigest(requestID) {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s does not carry the request marker of this request; ownership cannot be verified, no labels changed", h.project.Name, issueID))
		}
		if !hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
			// Current repository facts establish absence; reconcile read-only.
			return fresh.Issue, nil
		}
		// The request marker binds issue identity, not the label's origin: a
		// human can remove the label and re-add it while the marker survives.
		// The pm branch history must show the label present from the creation
		// commit through every version since; anything else means the current
		// label is a later manual decision the removal must not touch. The
		// history walk also names the issue's latest version commit, which is
		// what the unchanged-version gate compares across reads — the mapped
		// issue ID stays the creation commit even after edits.
		born, continuous, latest, perr := h.ignoreProvenance(fresh.ID)
		if perr != nil {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: history evidence incomplete (%v); the current %s stays, no labels changed", h.project.Name, issueID, perr, protocol.TemporaryIgnoreLabel))
		}
		if !born {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the creation commit does not carry %s; it was added after creation and is treated as a manual decision, no labels changed", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
		}
		if !continuous {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: history shows %s was removed and re-added after creation; a manual decision stands, no labels changed", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
		}
		if checked && latest == prevLatest {
			// The version whose history just passed is still the latest.
			current, stable = fresh, true
			break
		}
		current, prevLatest, checked = fresh, latest, true
	}
	if !stable {
		return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the repository kept changing while the removal was prepared; nothing was written, read the issue again", h.project.Name, issueID))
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

// unchangedVersionAttempts bounds how many fresh reads a removal waits for
// before a repository that keeps changing under the decision fails closed.
const unchangedVersionAttempts = 4

// ignoreProvenance reconstructs the issue's version chain from the pm
// branch history. The mapped issue ID names the creation commit — it never
// changes as edits land — so the walk starts there and follows each
// version's edits reference forward, newest branch commit first, to find
// the latest version of this issue. bornWith reports whether the creation
// commit already carried the temporary ignore label; continuous reports
// whether every later version carried it too; latest names the newest
// version commit of the issue, which the caller uses as the unchanged-
// version fact. A non-nil error means the evidence is incomplete — a
// missing creation commit, a non-PM version, an unparsable edits
// reference, or bounds exceeded — and the caller must not remove anything.
func (h *localHost) ignoreProvenance(issueID string) (bornWith, continuous bool, latest string, err error) {
	root := gsprotocol.ParseRef(issueID).Value
	if root == "" {
		return false, false, "", fmt.Errorf("issue id %q carries no commit hash", issueID)
	}
	out, gitErr := gitOut(h.project.Path, "log", "--format=%H%x00%B%x1e", gspm.PMBranch)
	if gitErr != nil {
		return false, false, "", fmt.Errorf("pm branch history unreadable: %v", gitErr)
	}
	// Newest-first entries; each is full hash, NUL, message.
	type version struct {
		hash      string
		hasIgnore bool
		edits     string // truncated hash of the previous version, "" at creation
	}
	entries := make([]version, 0, 8)
	byHash := make(map[string]int, 8)
	for _, record := range strings.Split(out, "\x1e") {
		if len(entries) >= maxProvenanceLogEntries {
			break
		}
		record = strings.TrimPrefix(record, "\n")
		if record == "" {
			continue
		}
		nul := strings.Index(record, "\x00")
		if nul == -1 {
			return false, false, "", fmt.Errorf("pm history record without a commit hash")
		}
		hash, message := record[:nul], record[nul+1:]
		entry := version{hash: hash[:min(12, len(hash))]}
		msg := gsprotocol.ParseMessage(message)
		if msg != nil && msg.Header.Ext == "pm" && msg.Header.Fields["type"] == string(gspm.ItemTypeIssue) {
			entry.hasIgnore = labelCSVHas(msg.Header.Fields["labels"], protocol.TemporaryIgnoreLabel)
			entry.edits = gsprotocol.ParseRef(msg.Header.Fields["edits"]).Value
		} else {
			// Not a pm version (unparsable or another extension); it can never
			// join a version chain, and its edits reference stays unknown.
			entry.edits = "\x00unknown"
		}
		byHash[entry.hash] = len(entries)
		entries = append(entries, entry)
	}
	if _, ok := byHash[root]; !ok {
		return false, false, "", fmt.Errorf("creation commit %s is not in the pm branch history", short(root))
	}
	// Every entry whose edits chain verifiably reaches the creation commit
	// is a version of this issue; the newest of them is the latest version.
	chain := map[string]bool{}
	for i := range entries {
		reached, at := false, i
		for step := 0; step < maxProvenanceVersions && at >= 0; step++ {
			if entries[at].hash == root {
				reached = true
				break
			}
			next := entries[at].edits
			if next == "" || next == entries[at].hash {
				break // a different issue's creation commit, or a self-edit
			}
			var ok bool
			at, ok = byHash[next]
			if !ok {
				break // its parent is outside the bounded history
			}
		}
		if reached {
			chain[entries[i].hash] = true
		}
	}
	if len(chain) == 0 || !chain[root] {
		return false, false, "", fmt.Errorf("creation commit %s forms no version chain", short(root))
	}
	bornWith, continuous, latest, gotLatest := false, true, root, false
	for _, entry := range entries {
		if !chain[entry.hash] {
			continue
		}
		if entry.hash == root {
			bornWith = entry.hasIgnore
		}
		if !entry.hasIgnore {
			continuous = false
		}
		if !gotLatest { // newest-first, so the first chain hit is the latest
			latest, gotLatest = entry.hash, true
		}
	}
	return bornWith, continuous, latest, nil
}

// Bounds of the provenance evidence: how much branch history is read and
// how long a version chain may be before the evidence is declared
// incomplete rather than trusted.
const (
	maxProvenanceLogEntries = 4096
	maxProvenanceVersions   = 64
)

// labelCSVHas reports whether a gitmsg labels header CSV names the given
// plain label, whatever scope prefix an entry carries.
func labelCSVHas(csv, want string) bool {
	for _, entry := range strings.Split(csv, ",") {
		entry = strings.TrimSpace(entry)
		if i := strings.Index(entry, "/"); i != -1 {
			entry = entry[i+1:]
		}
		if entry == want {
			return true
		}
	}
	return false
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

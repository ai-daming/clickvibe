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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	gsgit "github.com/gitsocial-org/gitsocial/library/core/git"
	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gsprotocol "github.com/gitsocial-org/gitsocial/library/core/protocol"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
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
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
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
		// A replay must not report a protection the repository no longer
		// has: verify the issue still carries the label before returning it.
		back, backErr := h.issueLocked(ws, issue.ID)
		if backErr != nil {
			return issue, backErr // the known issue keeps its ID
		}
		if !hasLabel(back.Labels, protocol.TemporaryIgnoreLabel) {
			return back.Issue, errCause("temporary ignore create", fmt.Sprintf("project %q: replayed issue %s exists but the fresh readback lacks %s; it may be claimable now", h.project.Name, issue.ID, protocol.TemporaryIgnoreLabel))
		}
		return back.Issue, nil
	}
	opts := gspm.CreateIssueOptions{}
	opts.Labels = append(opts.Labels, gspm.Label{Scope: issueLabelScope, Value: marker})
	if h.project.RequiredLabel != "" {
		opts.Labels = append(opts.Labels, gspm.Label{Value: h.project.RequiredLabel})
	}
	opts.Labels = append(opts.Labels, gspm.Label{Value: protocol.TemporaryIgnoreLabel})
	// Desk write-time authorization checkpoint (#955): with a gate in the
	// context the creation write is split so the checkpoint sits between
	// the prepared commit object and the actual pm branch reference update
	// (see deskGateCreate). Without a gate the historical single atomic
	// gspm.CreateIssue write runs unchanged.
	if protocol.DeskWriteGateOf(ctx) != nil {
		created, cErr := h.deskGateCreate(ctx, ws, title, body, requestID, opts)
		if cErr != nil {
			return protocol.Issue{}, cErr
		}
		// Fresh readback: judge the repository, not the write's own report.
		back, backErr := h.issueLocked(ws, created.ID)
		if backErr != nil {
			return created, backErr // the known issue keeps its ID
		}
		if !hasLabel(back.Labels, protocol.TemporaryIgnoreLabel) {
			return back.Issue, errCause("temporary ignore create", fmt.Sprintf("project %q: issue %s exists but the fresh readback lacks %s; it may be claimable now", h.project.Name, back.ID, protocol.TemporaryIgnoreLabel))
		}
		return back.Issue, nil
	}
	res := gspm.CreateIssue(ws, title, body, opts)
	if !res.Success {
		return protocol.Issue{}, errCause("temporary ignore create", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	// Fresh readback: judge the repository, not the write's own report.
	// A readback failure must not lose the ID the write returned.
	created := localIssue(res.Data)
	back, err := h.issueLocked(ws, res.Data.ID)
	if err != nil {
		return created, err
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
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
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
	// The decision loop pins the whole pm branch tip as its snapshot, and
	// pins it BEFORE any evidence is read: the history walk reads that
	// exact hash (never the symbolic branch, which any concurrent write
	// moves mid-read), the pm cache is re-synced on every attempt so the
	// fresh read can actually reflect writes that landed earlier in the
	// decision, and the atomic ref swap later demands the tip still be
	// exactly the pinned one. The mutation fields — the labels the removal
	// writes and the message fields it preserves — are derived from the
	// exact verified issue version's own header at the pinned tip, never
	// from a possibly stale cache read; the cache read must agree with that
	// version (marker and labels) before anything is written.
	var labels []gspm.Label // the exact verified issue version's own labels
	var prevLatest, pinnedTip string
	checked, stable := false, false
	for attempt := 0; attempt < unchangedVersionAttempts; attempt++ {
		// A deterministic test hook may land a real concurrent repository
		// update inside this read/decision window; production leaves it nil.
		if attempt == 1 && ignoreDuringDecision != nil {
			ignoreDuringDecision(h)
		}
		if err := h.prepareLocked(); err != nil {
			return protocol.Issue{}, err
		}
		tip, tipErr := gsgit.ReadRef(h.project.Path, "refs/heads/"+gspm.PMBranch)
		if tipErr != nil || tip == "" {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the pm branch tip is unreadable (%v); nothing was written", h.project.Name, issueID, tipErr))
		}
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
		born, continuous, latest, latestLabels, perr := h.ignoreProvenance(tip, fresh.ID)
		if perr != nil {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: history evidence incomplete (%v); the current %s stays, no labels changed", h.project.Name, issueID, perr, protocol.TemporaryIgnoreLabel))
		}
		if !born {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the creation commit does not carry %s; it was added after creation and is treated as a manual decision, no labels changed", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
		}
		if !continuous {
			return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: history shows %s was removed and re-added after creation; a manual decision stands, no labels changed", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
		}
		if checked && latest == prevLatest && tip == pinnedTip &&
			requestOf(latestLabels) == requestDigest(requestID) &&
			anyTemporaryIgnoreLabel(latestLabels) &&
			sameNativeLabels(latestLabels, fresh.raw.Labels) {
			// The version whose history just passed is still the issue's
			// latest, the branch still points at the pinned snapshot, the
			// verified version itself carries the marker and the label, and
			// the fresh cache read agrees with it — the mutation fields are
			// the exact verified issue version's own, not a stale snapshot.
			labels = latestLabels
			stable = true
			break
		}
		prevLatest, pinnedTip, checked = latest, tip, true
	}
	if !stable {
		return protocol.Issue{}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the repository kept changing while the removal was prepared; nothing was written, read the issue again", h.project.Name, issueID))
	}
	remaining := make([]gspm.Label, 0, len(labels))
	for _, label := range labels {
		if isTemporaryIgnoreLabel(label) {
			continue
		}
		remaining = append(remaining, label)
	}
	// The decision settled on the pinned tip; build the removal against it.
	newTip, casErr := h.casRemoveWrite(ctx, requestID, remaining, prevLatest, pinnedTip, gsprotocol.ParseRef(issueID).Value)
	if casErr != nil {
		// A write-time authorization refusal must stay recognizable as a
		// zero-write preflight outcome across the wrapping boundary.
		if errors.Is(casErr, protocol.ErrDeskWriteRefused) {
			return protocol.Issue{ID: issueID}, casErr
		}
		return protocol.Issue{ID: issueID}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: %v", h.project.Name, issueID, casErr))
	}
	// Ingest the hand-built commit into the pm cache before the readback.
	if err := h.prepareLocked(); err != nil {
		return protocol.Issue{ID: issueID}, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the removal committed %s but the cache sync failed (%v); check the repository before any further write", h.project.Name, issueID, short(newTip), err))
	}
	// Whatever the write reports, the next fact is a read, not another write.
	after, readErr := h.issueLocked(ws, issueID)
	if readErr != nil {
		// The known issue keeps its ID even when the readback fails.
		return protocol.Issue{ID: issueID}, readErr
	}
	if hasLabel(after.Labels, protocol.TemporaryIgnoreLabel) {
		return after.Issue, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the write succeeded but the fresh readback still shows %s; do not repeat the removal without checking for a manual decision", h.project.Name, issueID, protocol.TemporaryIgnoreLabel))
	}
	if lost := missingOtherLabels(labels, after.raw.Labels); lost != "" {
		return after.Issue, errCause("temporary ignore remove", fmt.Sprintf("project %q: issue %s: the removal dropped unexpected label(s) %s; report the actual state", h.project.Name, issueID, lost))
	}
	return after.Issue, nil
}

// ignoreDuringDecision, when set, runs inside the removal decision loop
// (after the first attempt), so a test can land a real concurrent
// repository update while the host is reading and deciding — a window the
// pre-CAS hook below cannot reach. Production leaves it nil.
var ignoreDuringDecision func(h *localHost)

// ignoreBeforeCAS, when set, runs just before the removal's compare-and-
// swap ref update. Tests use it to land a real concurrent write after the
// host's last verified read, proving the swap fails closed; production
// leaves it nil.
var ignoreBeforeCAS func(h *localHost)

// casRemoveWrite builds the removal version of the issue's proven latest
// commit — every byte of that version preserved except the labels header —
// commits it on top of the pinned whole-branch tip, and moves the pm branch
// onto it only while the branch still points at the pinned tip. It returns
// the new tip hash; an error means nothing was written.
func (h *localHost) casRemoveWrite(ctx context.Context, requestID string, remaining []gspm.Label, version, pinnedTip, canonical string) (string, error) {
	full, err := gitOut(h.project.Path, "rev-parse", "--verify", version)
	if err != nil {
		return "", fmt.Errorf("proven version %s is not a commit: %v", short(version), err)
	}
	base, err := gitOut(h.project.Path, "rev-parse", "--verify", pinnedTip)
	if err != nil {
		return "", fmt.Errorf("pinned pm tip %s is not a commit: %v", short(pinnedTip), err)
	}
	full = strings.TrimSpace(full)
	message, err := gitOut(h.project.Path, "show", "-s", "--format=%B", full)
	if err != nil {
		return "", fmt.Errorf("proven version %s is unreadable: %v", short(version), err)
	}
	edited, err := withReplacedLabels(message, remaining, short(canonical))
	if err != nil {
		return "", err
	}
	// A version of one issue must carry an author time at least a second
	// after the previous version, so the cache keeps their order.
	stamp := time.Now()
	if out, tErr := gitOut(h.project.Path, "show", "-s", "--format=%at", full); tErr == nil {
		if prev, pErr := strconv.ParseInt(strings.TrimSpace(out), 10, 64); pErr == nil && stamp.Unix() <= prev {
			stamp = time.Unix(prev+1, 0)
		}
	}
	gitDate := fmt.Sprintf("@%d +0000", stamp.Unix())
	env := append(os.Environ(), "GIT_AUTHOR_DATE="+gitDate, "GIT_COMMITTER_DATE="+gitDate)
	newHash, err := gitEnvOut(h.project.Path, env, "commit-tree", gsgit.EmptyTreeHash, "-m", edited, "-p", base)
	if err != nil {
		return "", fmt.Errorf("building the removal commit failed: %v", err)
	}
	newHash = strings.TrimSpace(newHash)
	// Desk write-time authorization checkpoint (#955): the removal commit
	// object exists now, but no reference points at it; the gate is the
	// last step before the compare-and-swap reference update, so a newer
	// authorization that landed during the preparation refuses the write
	// with the pm branch untouched.
	if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteRelease, requestID); err != nil {
		return "", err
	}
	if ignoreBeforeCAS != nil {
		ignoreBeforeCAS(h)
	}
	ref := "refs/heads/" + gspm.PMBranch
	if err := gsgit.WriteRefFrom(h.project.Path, ref, newHash, base); err != nil {
		return "", fmt.Errorf("the pm branch moved while the removal was prepared (pinned tip %s); nothing was written, read the issue again", short(base))
	}
	return newHash, nil
}

// withReplacedLabels returns the commit message of a removal version: the
// labels header replaced by the given set and the edits header re-pointed
// at the proven version, so the GitSocial library reads the commit as
// the newest edit of that issue. The header is rewritten through the
// library's own protocol parse and format, so no label name is ever
// interpreted as a replacement pattern (`$` sequences survive verbatim)
// and no `labels=` substring inside another field's value can misplace a
// rewrite; content and reference sections outside the header line are
// preserved byte for byte.
func withReplacedLabels(message string, labels []gspm.Label, edits string) (string, error) {
	if edits == "" {
		return "", fmt.Errorf("the removal version needs the edits reference of its proven version")
	}
	start := gsprotocol.HeaderLineStart(message)
	if start == -1 {
		return "", fmt.Errorf("the proven version carries no GitMsg header")
	}
	headerLine := message[start:]
	if end := strings.IndexByte(headerLine, '\n'); end != -1 {
		headerLine = headerLine[:end]
	}
	header := gsprotocol.ParseHeader(headerLine)
	if header == nil || header.Ext != "pm" || header.Fields["type"] != string(gspm.ItemTypeIssue) {
		return "", fmt.Errorf("the proven version carries no parsable pm issue header")
	}
	values := make([]string, 0, len(labels))
	for _, label := range labels {
		if label.Scope != "" {
			values = append(values, label.Scope+"/"+label.Value)
		} else {
			values = append(values, label.Value)
		}
	}
	if _, ok := header.Fields["labels"]; !ok {
		return "", fmt.Errorf("the proven version carries no labels header")
	}
	header.Fields["labels"] = strings.Join(values, ",")
	header.Fields["edits"] = "#commit:" + edits + "@" + gspm.PMBranch
	return strings.Replace(message, headerLine, gsprotocol.CreateHeader(*header), 1), nil
}

// gitEnvOut runs git with an explicit environment (the hand-built removal
// commit sets its own author and committer dates) and records the external
// call like the shared runner does.
func gitEnvOut(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	start := time.Now()
	out, err := cmd.CombinedOutput()
	obs.External(context.Background(), "git "+args[0], "", start, err)
	if err != nil {
		return "", errCause("git "+args[0], string(out))
	}
	return strings.TrimSpace(string(out)), nil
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
func (h *localHost) ignoreProvenance(pinned string, issueID string) (bornWith, continuous bool, latest string, latestLabels []gspm.Label, err error) {
	root := gsprotocol.ParseRef(issueID).Value
	if root == "" {
		return false, false, "", nil, fmt.Errorf("issue id %q carries no commit hash", issueID)
	}
	// The history is read at the exact pinned hash, never at the symbolic
	// branch: a concurrent write that moves the branch mid-read cannot mix
	// two snapshots into one piece of evidence.
	out, gitErr := gitOut(h.project.Path, "log", "-n", strconv.Itoa(maxProvenanceLogEntries), "--format=%H%x00%B%x1e", pinned)
	if gitErr != nil {
		return false, false, "", nil, fmt.Errorf("pm branch history unreadable: %v", gitErr)
	}
	// Newest-first entries; each is full hash, NUL, message.
	type version struct {
		hash   string
		labels []gspm.Label // this version's own labels, parsed from the header
		edits  string       // truncated hash of the previous version, "" at creation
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
			return false, false, "", nil, fmt.Errorf("pm history record without a commit hash")
		}
		hash, message := record[:nul], record[nul+1:]
		entry := version{hash: hash[:min(12, len(hash))]}
		msg := gsprotocol.ParseMessage(message)
		if msg != nil && msg.Header.Ext == "pm" && msg.Header.Fields["type"] == string(gspm.ItemTypeIssue) {
			entry.labels = parseLabelCSV(msg.Header.Fields["labels"])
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
		return false, false, "", nil, fmt.Errorf("creation commit %s is not in the bounded pm branch history", short(root))
	}
	rootIdx := byHash[root]
	// Every entry whose edits chain verifiably reaches the creation commit
	// is a version of this issue; the newest of them is the latest version.
	// Entries newer than the creation commit that stop on a chain longer
	// than the evidence bound could still be this issue's versions — the
	// bound would hide a relevant version — so the evidence fails closed.
	// Entries older than the creation commit can never reach it, and a
	// missing explicit parent hash is definitive for them; a version of
	// this issue always names a parent that is itself in the bounded
	// window, because every version of the issue is newer than its
	// creation commit.
	chain := map[string]bool{}
	for i := range entries {
		reached, at := false, i
		exhausted := false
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
			if step == maxProvenanceVersions-1 {
				exhausted = true
			}
		}
		if reached {
			chain[entries[i].hash] = true
		} else if exhausted && i <= rootIdx {
			return false, false, "", nil, fmt.Errorf("a newer commit's version chain exceeds the %d-step evidence bound; the evidence could hide a version of this issue", maxProvenanceVersions)
		}
	}
	if len(chain) == 0 || !chain[root] {
		return false, false, "", nil, fmt.Errorf("creation commit %s forms no version chain", short(root))
	}
	bornWith, continuous, latest, latestLabels, gotLatest := false, true, root, []gspm.Label(nil), false
	for _, entry := range entries {
		if !chain[entry.hash] {
			continue
		}
		if entry.hash == root {
			bornWith = anyTemporaryIgnoreLabel(entry.labels)
		}
		if !anyTemporaryIgnoreLabel(entry.labels) {
			continuous = false
		}
		if !gotLatest { // newest-first, so the first chain hit is the latest
			latest, latestLabels, gotLatest = entry.hash, entry.labels, true
		}
	}
	return bornWith, continuous, latest, latestLabels, nil
}

// Bounds of the provenance evidence: how much branch history is read and
// how long a version chain may be before the evidence is declared
// incomplete rather than trusted.
const (
	maxProvenanceLogEntries = 4096
	maxProvenanceVersions   = 64
)

// isTemporaryIgnoreLabel reports whether a native label IS the temporary
// ignore label as the Server sees it: the exact unscoped native label, or
// its mapped equivalent Scope=<name> Value=<value>, which labelString maps
// to the same protocol string. Any other scoped form — e.g.
// team/clickvibe:ignore — is a different, human label: it never proves the
// temporary label in history, and the removal never touches it.
func isTemporaryIgnoreLabel(label gspm.Label) bool {
	name, value, _ := strings.Cut(protocol.TemporaryIgnoreLabel, ":")
	return (label.Scope == "" && label.Value == protocol.TemporaryIgnoreLabel) ||
		(label.Scope == name && label.Value == value)
}

// anyTemporaryIgnoreLabel reports whether any native label in the set is
// the temporary ignore label in its exact unscoped or mapped-equivalent
// form; a scoped look-alike such as team/clickvibe:ignore never counts.
func anyTemporaryIgnoreLabel(labels []gspm.Label) bool {
	for _, label := range labels {
		if isTemporaryIgnoreLabel(label) {
			return true
		}
	}
	return false
}

// parseLabelCSV parses a gitmsg labels header CSV into native labels. An
// entry with a scope prefix "scope/value" keeps its scope — no prefix is
// ever stripped, so a scoped look-alike can never pass for the plain
// temporary label.
func parseLabelCSV(csv string) []gspm.Label {
	var out []gspm.Label
	for _, entry := range strings.Split(csv, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if i := strings.Index(entry, "/"); i != -1 {
			out = append(out, gspm.Label{Scope: entry[:i], Value: entry[i+1:]})
		} else {
			out = append(out, gspm.Label{Value: entry})
		}
	}
	return out
}

// sameNativeLabels reports whether two native label sets are the same
// mapped label set, order-insensitively. The removal's decision snapshot
// must agree with the fresh cache read before anything is written.
func sameNativeLabels(a, b []gspm.Label) bool {
	if len(a) != len(b) {
		return false
	}
	as, bs := make([]string, 0, len(a)), make([]string, 0, len(b))
	for _, label := range a {
		as = append(as, labelString(label))
	}
	for _, label := range b {
		bs = append(bs, labelString(label))
	}
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}

// requiredLabelConflicts refuses a temporary-ignore operation when the
// project's required label is the same label the temporary mechanism
// uses: removing it would strip the project's own admission requirement,
// and a create carrying it as temporary could never be undone. The
// refusal is a PreflightError — nothing was written and a caller may
// retry after the configuration is fixed.
func requiredLabelConflicts(project protocol.Project) error {
	if project.RequiredLabel == "" || !strings.EqualFold(project.RequiredLabel, protocol.TemporaryIgnoreLabel) {
		return nil
	}
	return errCause("temporary ignore", fmt.Sprintf("project %q: the required label %q is the temporary ignore label %q itself; the temporary operation would create or remove the project's own admission requirement, so it was refused before any write", project.Name, project.RequiredLabel, protocol.TemporaryIgnoreLabel))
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
		if isTemporaryIgnoreLabel(label) {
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

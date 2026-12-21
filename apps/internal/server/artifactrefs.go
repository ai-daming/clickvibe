package server

// Artifact reference discovery for #640. A digest's retention follows all
// its real references, not only the path an artifact event happened to
// record:
//
//   - artifact events classify a digest by its managed relative path
//     (temporary/tests/screenshots are temporary, acceptance/delivery are
//     candidate formal material);
//   - streamed originals (Kind="original", originals/<digest>) are user
//     originals and stay readable permanently;
//   - formal review records, delivery summaries/evidence, human decisions
//     and incident records that name either an exact content digest or a
//     recorded managed relative path make that shared digest permanent;
//   - an explicit keep (pin) is checked from its own marker at decision
//     time, never inferred from a path.
//
// A candidate formal path alone is NOT adoption: an acceptance/ or
// delivery/ artifact that no formal record references still has the
// candidate formal retention (180 days) and is reclaimed then. A digest
// referenced by a formal role and by a temporary path at the same time is
// protected as permanent, so a shared digest is never reclaimed through
// its shorter reference.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// artifactRefState is the complete reference picture of one issue.
type artifactRefState struct {
	// Rels maps every recorded artifact digest to all recorded managed
	// relative paths (artifact events, plus originals/<digest> for a
	// streamed original so shared digests stay visible to the planner).
	Rels map[string][]string
	// Permanent maps a digest referenced by a permanent role to the fixed
	// retained reason: user_original, formal_review, delivery_reference,
	// human_decision or incident.
	Permanent map[string]string
}

// permanentReasonPriority orders reasons deterministically when a digest
// is referenced by several permanent roles.
func permanentReasonPriority(reason string) int {
	switch reason {
	case "user_original":
		return 1
	case "formal_review":
		return 2
	case "delivery_reference":
		return 3
	case "human_decision":
		return 4
	case "incident":
		return 5
	default:
		return 99
	}
}

func setPermanentReason(m map[string]string, digest, reason string) {
	if !artifactDigest(digest) {
		return
	}
	if cur, ok := m[digest]; ok && permanentReasonPriority(cur) <= permanentReasonPriority(reason) {
		return
	}
	m[digest] = reason
}

// collectArtifactRefState reads every archived and still-online event of
// the issue once, then resolves the permanent reference roles against the
// recorded paths. A malformed event is an error: a half-written reference
// must never enable a reclaim.
func (s *Server) collectArtifactRefState(project, issue string, a *issueArchive, d *decision) (artifactRefState, error) {
	st := artifactRefState{Rels: map[string][]string{}, Permanent: map[string]string{}}
	events := make([]p.Event, 0, len(a.Events))
	if a != nil {
		events = append(events, a.Events...)
	}
	dir := s.logdir(project, issue)
	files, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return st, err
	}
	if err == nil {
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				return st, err
			}
			var e p.Event
			if err := json.Unmarshal(b, &e); err != nil {
				return st, err
			}
			events = append(events, e)
		}
	}
	addRel := func(digest, rel string) {
		rel = filepath.ToSlash(rel)
		for _, r := range st.Rels[digest] {
			if r == rel {
				return
			}
		}
		st.Rels[digest] = append(st.Rels[digest], rel)
	}
	// Pass one: recorded classifications and user originals.
	for _, e := range events {
		switch e.Kind {
		case "artifact":
			if len(e.To) != 64 || e.Text == "" {
				return st, fmt.Errorf("artifact event %s has no digest or path", e.ID)
			}
			if _, err := hex.DecodeString(e.To); err != nil {
				return st, fmt.Errorf("artifact event %s has a malformed digest", e.ID)
			}
			addRel(e.To, e.Text)
		case p.OriginalKind:
			if !artifactDigest(e.To) {
				return st, fmt.Errorf("original event %s has a malformed digest", e.ID)
			}
			if rel, ok := p.OriginalRelDigest(e.Text); !ok || rel != e.To {
				return st, fmt.Errorf("original event %s has a malformed path", e.ID)
			}
			addRel(e.To, e.Text)
			setPermanentReason(st.Permanent, e.To, "user_original")
		}
	}
	pathDigests := map[string][]string{}
	for digest, rels := range st.Rels {
		for _, rel := range rels {
			pathDigests[rel] = append(pathDigests[rel], digest)
		}
	}
	addText := func(text, reason string) {
		for _, digest := range artifactDigestTokens(text) {
			setPermanentReason(st.Permanent, digest, reason)
		}
		for rel, digests := range pathDigests {
			if !textMentionsArtifactPath(text, rel) {
				continue
			}
			for _, digest := range digests {
				setPermanentReason(st.Permanent, digest, reason)
			}
		}
	}
	// Pass two: permanent reference roles carried by durable records.
	for _, e := range events {
		if e.Role == "human" || e.Agent == "operator" {
			addText(e.Text, "human_decision")
			addText(e.To, "human_decision")
			continue
		}
		if e.Role == "reviewer" && e.Kind == "decision" {
			addText(e.Text, "formal_review")
			continue
		}
		if e.Kind == "summary" {
			addText(e.Text, "delivery_reference")
			continue
		}
		if isIncidentEventKind(e.Kind) {
			addText(e.Text, "incident")
			addText(e.To, "incident")
		}
	}
	addDecisionFormalRefs(d, pathDigests, st.Permanent)
	return st, nil
}

// isIncidentEventKind names the durable failure/incident record kinds whose
// content references are preserved permanently (key failure facts survive).
func isIncidentEventKind(kind string) bool {
	switch kind {
	case "failure", "halt", "watchdog", "check", "incident":
		return true
	}
	return false
}

// addDecisionFormalRefs resolves the permanent formal references carried
// by the decision record: formal review rounds (not invitations or the
// Lead's reset records), the delivered round's review, and the delivery
// evidence/summary. ObjectDigest is an explicit content binding; any exact
// 64-hex digest or recorded managed relative path named by a formal field
// resolves to the same shared digest.
func addDecisionFormalRefs(d *decision, pathDigests map[string][]string, out map[string]string) {
	if d == nil {
		return
	}
	addText := func(text, reason string) {
		for _, digest := range artifactDigestTokens(text) {
			setPermanentReason(out, digest, reason)
		}
		for rel, digests := range pathDigests {
			if !textMentionsArtifactPath(text, rel) {
				continue
			}
			for _, digest := range digests {
				setPermanentReason(out, digest, reason)
			}
		}
	}
	addReview := func(r p.Review, reason string) {
		if artifactDigest(r.ObjectDigest) {
			setPermanentReason(out, r.ObjectDigest, reason)
		}
		for _, text := range reviewTextFields(r) {
			addText(text, reason)
		}
	}
	for _, r := range d.Rounds {
		if r.Decision == p.DecisionInvite || r.Decision == p.DecisionReset {
			continue
		}
		addReview(r, "formal_review")
	}
	if d.Delivery != nil {
		addReview(d.Delivery.Review, "delivery_reference")
		addText(d.Delivery.Evidence, "delivery_reference")
		addText(d.Delivery.Summary, "delivery_reference")
	}
}

// reviewTextFields collects every textual field of a formal review record
// that can name a reviewed or evidential artifact.
func reviewTextFields(r p.Review) []string {
	out := []string{r.Message, r.Object, r.Scope, r.Acceptance, r.Evidence, r.Architecture}
	for _, f := range r.Findings {
		out = append(out, f.Title, f.Detail, f.Basis)
	}
	for _, a := range r.Assignments {
		out = append(out, a.Scope)
	}
	return out
}

// artifactDigestTokens finds exact lowercase 64-hex content digests in
// text. A run must not be part of a longer alphanumeric word.
func artifactDigestTokens(text string) []string {
	out := []string{}
	for i := 0; i+64 <= len(text); {
		part := text[i : i+64]
		if artifactDigest(part) && (i == 0 || !isWordChar(text[i-1])) && (i+64 == len(text) || !isWordChar(text[i+64])) {
			out = append(out, part)
			i += 64
			continue
		}
		i++
	}
	return out
}

func isWordChar(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// textMentionsArtifactPath reports whether text names one recorded managed
// relative path as a whole token, never as a substring of a longer path.
func textMentionsArtifactPath(text, rel string) bool {
	if rel == "" {
		return false
	}
	for from := 0; from < len(text); {
		j := strings.Index(text[from:], rel)
		if j < 0 {
			return false
		}
		pos := from + j
		end := pos + len(rel)
		before := pos == 0 || !pathTokenChar(text[pos-1], true)
		after := end == len(text) || !pathTokenChar(text[end], false)
		if before && after {
			return true
		}
		from = pos + 1
	}
	return false
}

func pathTokenChar(c byte, before bool) bool {
	if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
		return true
	}
	if c == '/' {
		return true
	}
	if c == '.' {
		if before {
			return true
		}
		// A trailing sentence period or quote is punctuation, while
		// report.pdf.bak is a different path.
		return false
	}
	return false
}

// confirmedFormalDigests is the decision-only form kept for callers and
// existing tests: every digest permanently referenced by a formal field of
// the decision, without path resolution against recorded artifact events.
func confirmedFormalDigests(d *decision) map[string]bool {
	out := map[string]string{}
	addDecisionFormalRefs(d, nil, out)
	res := make(map[string]bool, len(out))
	for digest := range out {
		res[digest] = true
	}
	return res
}

// artifactContentBytes estimates the managed content bytes of one digest:
// the online original plus a compressed copy when present, or the streamed
// original's files. Metadata markers are not content and are not counted.
func artifactContentBytes(adir, digest string) int64 {
	var total int64
	if info, err := os.Lstat(filepath.Join(adir, digest)); err == nil && info.Mode().IsRegular() {
		total += info.Size()
	}
	if info, err := os.Lstat(filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)); err == nil && info.Mode().IsRegular() {
		total += info.Size()
	}
	if info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest)); err == nil && info.IsDir() {
		total += originalDirBytes(filepath.Join(adir, p.OriginalsRoot, digest))
	}
	return total
}

func originalDirBytes(dir string) int64 {
	var total int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
	}
	return total
}

// digestFileBytes measures the content bytes of one digest without any
// heuristic directory traversal (used by execution accounting).
func digestFileBytes(adir, digest string) int64 {
	var total int64
	if info, err := os.Lstat(filepath.Join(adir, digest)); err == nil && info.Mode().IsRegular() {
		total += info.Size()
	}
	if info, err := os.Lstat(filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)); err == nil && info.Mode().IsRegular() {
		total += info.Size()
	}
	return total
}

// artifactPendingReadonly reports whether any pending flag protects the
// digest without creating or locking any file (safe for a read-only
// preview). A damaged pending directory is an error, never "unmarked".
func artifactPendingReadonly(adir, digest string) (bool, error) {
	pdir := filepath.Join(adir, artifactPending)
	if _, err := os.Lstat(pdir); os.IsNotExist(err) {
		return false, nil
	}
	if !managedSubdir(adir, artifactPending) {
		return false, fmt.Errorf("pending directory is not a managed directory")
	}
	files, err := os.ReadDir(pdir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	prefix := digest + "-"
	for _, f := range files {
		if strings.HasPrefix(f.Name(), prefix) {
			return true, nil
		}
	}
	return false, nil
}

// originalDigest reports whether rel is originals/<digest> for digest.
func originalDigest(rel, digest string) bool {
	d, ok := p.OriginalRelDigest(rel)
	return ok && d == digest
}

// splitArtifactPath returns the first slash-normalized path segment.
func splitArtifactPath(rel string) string {
	return strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
}

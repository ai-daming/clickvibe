package protocol

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Minimal shared contract skeleton for issue #689: saving an already
// integrated candidate as development progress so the next Team resumes
// from it. This file defines shapes and rules only — no transport, no
// Server or Team behaviour. The legacy Result checkpoint
// (Head + CheckpointBase) stays authoritative until its replacement
// lands in the follow-up issues.

const (
	// ProgressRefNamespace anchors every development-progress ref under one
	// namespace. Progress refs never collide with task branches
	// (refs/heads/clickvibe/…), decision refs or refs/clickvibe/bundle.
	ProgressRefNamespace = "refs/clickvibe/progress/"

	// ExecBundleProgressPart is the multipart form field carrying a
	// progress upload on the existing POST /api/v1/exec/git/bundle
	// endpoint. A request carries either this part or the formal "result"
	// part, never both: progress writes never call Finish and never
	// release the lease. No new HTTP route is introduced.
	ExecBundleProgressPart = "progress"

	// ProgressMessageType is the first line of every internal progress
	// commit message. A commit without it is a real code commit and never
	// parsed as progress metadata.
	ProgressMessageType = "clickvibe-progress"

	// ProgressMessageVersion tags the metadata layout so a future change
	// can be detected instead of silently misread.
	ProgressMessageVersion = "v1"
)

// EmptyTreeOID is the well-known SHA-1 of the empty Git tree. Internal
// progress commits always use it: they carry metadata only, never content.
const EmptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// progressRefSummary keeps the ref summary conservative: lowercase
// letters, digits, hyphen, underscore and dot. Any other rune collapses to
// "-". Two different issue IDs can only map to one ref when their
// summaries are identical, which the trailing "-" squeeze makes
// practically impossible for real issue IDs.
var progressRefSummary = regexp.MustCompile(`[^a-z0-9._-]+`)

// ProgressRef returns the single development-progress ref for one issue.
// Every issue uses exactly one ref; later saves compare-and-swap against
// the current value instead of growing new refs. An empty or over-long
// summary is an error — the caller never silently shares a ref.
func ProgressRef(issueID string) (string, error) {
	summary := progressRefSummary.ReplaceAllString(strings.ToLower(strings.TrimSpace(issueID)), "-")
	summary = strings.Trim(summary, "-")
	if summary == "" {
		return "", errors.New("progress ref: empty issue summary")
	}
	if len(summary) > 200 {
		return "", errors.New("progress ref: issue summary too long")
	}
	return ProgressRefNamespace + summary, nil
}

// JobProgress is the optional development-progress block on an ordinary
// Job. Presence means: an integrated candidate was already saved under Ref
// and the next Team should resume from Candidate instead of starting
// empty. It carries no review or approval — resumption still passes
// through the normal integration, checks and review.
type JobProgress struct {
	// Ref is the full progress ref name (see ProgressRef) holding the
	// latest internal progress commit.
	Ref string `json:"ref"`
	// Candidate is the actual integrated code candidate: the parent of the
	// internal progress commit and the commit the next Team checks out.
	Candidate string `json:"candidate"`
	// Base is the target baseline Candidate was built on.
	Base string `json:"base"`
	// Target is the current target head at integration time, when it
	// differs from Base. Empty means Candidate already sits on Base.
	Target string `json:"target,omitempty"`
	// Digest is the issue version digest the saved work was done against.
	Digest string `json:"digest"`
	// Sources lists the contribution sources integrated into Candidate
	// (bounded identifiers, never raw conversation or model text).
	Sources []string `json:"sources,omitempty"`
	// Version is the latest confirmed progress commit SHA — the commit
	// Ref points at. The Node side maintains it serially: each save's
	// internal commit has Candidate as parent, and Version only advances
	// after the Server confirmed the write.
	Version string `json:"version"`
	// Expect is the ref value the save was confirmed against: the old ref
	// OID, or "" when the ref did not exist yet. A late or replayed write
	// whose Expect no longer matches must not overwrite the confirmed
	// version.
	Expect string `json:"expect,omitempty"`
}

// Valid checks the structural contract a receiver relies on before trusting
// a progress block. Ancestry and content checks stay with the Git layer.
func (jp JobProgress) Valid() error {
	if !strings.HasPrefix(jp.Ref, ProgressRefNamespace) {
		return errors.New("progress: ref outside the clickvibe progress namespace")
	}
	for _, oid := range []struct {
		name string
		v    string
	}{{"candidate", jp.Candidate}, {"base", jp.Base}, {"version", jp.Version}} {
		if !GitOID(oid.v) {
			return fmt.Errorf("progress: invalid %s revision", oid.name)
		}
	}
	if jp.Target != "" && !GitOID(jp.Target) {
		return errors.New("progress: invalid target revision")
	}
	if jp.Expect != "" && !GitOID(jp.Expect) {
		return errors.New("progress: invalid expected old revision")
	}
	if jp.Candidate == jp.Base {
		return errors.New("progress: candidate is the baseline")
	}
	if jp.Digest == "" {
		return errors.New("progress: missing issue digest")
	}
	if len(jp.Sources) > 32 {
		return errors.New("progress: too many contribution sources")
	}
	return nil
}

// ProgressUpload is the JSON body of the ExecBundleProgressPart form
// field. It is mutually exclusive with the formal Result part on the same
// endpoint.
type ProgressUpload struct {
	Progress JobProgress `json:"progress"`
}

// ProgressCommitMeta is the metadata an internal progress commit records in
// its message. The commit itself is always an empty-tree commit whose parent
// is the actual candidate; successive saves never chain internal commits to
// each other — each parent is the code candidate, so history stays the
// project's real history plus one metadata tip.
type ProgressCommitMeta struct {
	// Candidate, Base, Target and Digest mirror the JobProgress fields of
	// the same names.
	Candidate string   `json:"candidate"`
	Base      string   `json:"base"`
	Target    string   `json:"target,omitempty"`
	Digest    string   `json:"digest"`
	Sources   []string `json:"sources,omitempty"`
}

// ProgressCommitMessage renders the internal commit message: one type
// line, then bounded header fields. Sources render one per header so a
// repeated contribution never has to be comma-parsed.
func ProgressCommitMessage(m ProgressCommitMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n", ProgressMessageType, ProgressMessageVersion)
	fmt.Fprintf(&b, "ClickVibe-Progress-Candidate: %s\n", m.Candidate)
	fmt.Fprintf(&b, "ClickVibe-Progress-Base: %s\n", m.Base)
	if m.Target != "" {
		fmt.Fprintf(&b, "ClickVibe-Progress-Target: %s\n", m.Target)
	}
	fmt.Fprintf(&b, "ClickVibe-Progress-Digest: %s\n", m.Digest)
	for _, s := range m.Sources {
		if s == "" || strings.ContainsAny(s, "\n\r") {
			continue // never let a source inject header or message lines
		}
		fmt.Fprintf(&b, "ClickVibe-Progress-Source: %s\n", s)
	}
	return b.String()
}

// ParseProgressCommitMessage reads back the metadata of an internal
// progress commit. It returns false for any message that is not exactly a
// known progress message — real code commits and unknown versions are
// never guessed at.
func ParseProgressCommitMessage(msg string) (ProgressCommitMeta, bool) {
	lines := strings.Split(strings.TrimRight(msg, "\n"), "\n")
	if len(lines) < 4 {
		return ProgressCommitMeta{}, false
	}
	if lines[0] != ProgressMessageType+" "+ProgressMessageVersion || lines[1] != "" {
		return ProgressCommitMeta{}, false
	}
	var m ProgressCommitMeta
	seen := 0
	const (
		hasCandidate = 1 << iota
		hasBase
		hasDigest
	)
	for _, line := range lines[2:] {
		if line == "" {
			return ProgressCommitMeta{}, false // no free-form trailer text
		}
		name, value, ok := strings.Cut(line, ": ")
		if !ok || !strings.HasPrefix(name, "ClickVibe-Progress-") {
			return ProgressCommitMeta{}, false
		}
		switch strings.TrimPrefix(name, "ClickVibe-Progress-") {
		case "Candidate":
			m.Candidate, seen = value, seen|hasCandidate
		case "Base":
			m.Base, seen = value, seen|hasBase
		case "Target":
			m.Target = value
		case "Digest":
			m.Digest, seen = value, seen|hasDigest
		case "Source":
			if value == "" {
				return ProgressCommitMeta{}, false
			}
			m.Sources = append(m.Sources, value)
		default:
			return ProgressCommitMeta{}, false
		}
	}
	if seen != hasCandidate|hasBase|hasDigest {
		return ProgressCommitMeta{}, false
	}
	meta := ProgressCommitMeta(m)
	if ProgressCommitMetaValid(meta) != nil {
		return ProgressCommitMeta{}, false
	}
	return meta, true
}

// ProgressCommitMetaValid is the structural check shared by the message
// builder and the parser.
func ProgressCommitMetaValid(m ProgressCommitMeta) error {
	for _, oid := range []struct {
		name string
		v    string
	}{{"candidate", m.Candidate}, {"base", m.Base}} {
		if !GitOID(oid.v) {
			return fmt.Errorf("progress commit: invalid %s revision", oid.name)
		}
	}
	if m.Target != "" && !GitOID(m.Target) {
		return errors.New("progress commit: invalid target revision")
	}
	if m.Candidate == m.Base {
		return errors.New("progress commit: candidate is the baseline")
	}
	if m.Digest == "" {
		return errors.New("progress commit: missing issue digest")
	}
	return nil
}

// ProgressSaver is the optional save seam between the layers. The Team
// side requests a save for its real repository after a successful
// integration; the Node side implements the serial write path: build the
// empty-tree metadata commit on the candidate, pack the increment through
// the existing Git bundle channel, and advance Version only after the
// Server confirmed the compare-and-swap against Expect. Implementations
// must never block lease renewal and must never mask the original failure
// with a progress error.
type ProgressSaver interface {
	// SaveProgress persists one integrated candidate for the issue. expect
	// is the ref value the caller believes is current ("": ref must not
	// exist); a mismatch is reported as ErrProgressExpectMismatch and
	// leaves any existing saved progress untouched.
	SaveProgress(ctx context.Context, repo string, meta ProgressCommitMeta, expect string) error
	// LoadProgress reads back the latest saved progress for the issue,
	// returning the metadata and the ref's current value. An absent ref
	// returns ErrProgressAbsent — callers treat that as "no development
	// progress" and use the original start path.
	LoadProgress(ctx context.Context, repo string) (ProgressCommitMeta, string, error)
}

// ErrProgressAbsent reports that no development progress exists for the
// issue. It is a normal state, never an error path.
var ErrProgressAbsent = errors.New("development progress: none saved")

// ErrProgressExpectMismatch reports a lost compare-and-swap race. The
// caller re-reads through the Git channel before any bounded retry; it
// never overwrites a version it did not observe.
var ErrProgressExpectMismatch = errors.New("development progress: ref changed since read")

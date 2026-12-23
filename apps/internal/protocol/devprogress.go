package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Shared development-progress contract for issue #689: saving an already
// integrated candidate as development progress so the next Team resumes
// from it. This file defines shapes and rules only — no transport, no
// Server or Team behaviour.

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

// ProgressMaxSources bounds the contribution-source list on one saved
// candidate. The Team side picks at most this many contributing commit
// OIDs; more would make a progress upload unbounded.
const ProgressMaxSources = 32

// EmptyTreeOID is the well-known SHA-1 of the empty Git tree. Internal
// progress commits always use it: they carry metadata only, never content.
const EmptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// ProgressRef returns the single development-progress ref for one issue.
// The ref summary is the SHA-256 of the raw issue ID, so two different
// issue IDs can never map to the same ref and the name is always a legal
// single-level ref component. Every issue uses exactly one ref; later
// saves compare-and-swap against the current value instead of growing new
// refs. An empty issue ID is an error — the caller never silently shares
// a ref.
func ProgressRef(issueID string) (string, error) {
	if strings.TrimSpace(issueID) == "" {
		return "", errors.New("progress ref: empty issue ID")
	}
	sum := sha256.Sum256([]byte(issueID))
	return ProgressRefNamespace + hex.EncodeToString(sum[:]), nil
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
	// Version is the latest confirmed progress commit SHA — the empty-tree
	// metadata commit that Ref points at. The initial version is that first
	// confirmed internal commit itself; an issue without development
	// progress carries no JobProgress block at all (Job.Progress is nil),
	// so a valid block on the wire always has a Version OID. The Node side
	// maintains it serially: each save's internal commit has Candidate as
	// parent, and Version only advances after the Server confirmed the
	// compare-and-swap.
	Version string `json:"version"`
	// Expect carries the expected old ref value and exists only inside a
	// progress upload: the ref OID the save was confirmed against, or ""
	// when the ref did not exist yet (the initial save). A reader filling
	// a Job block leaves it empty. A late or replayed upload whose Expect
	// no longer matches must not overwrite the confirmed version.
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
	if strings.ContainsAny(jp.Digest, "\n\r") {
		return errors.New("progress: digest spans multiple lines")
	}
	if err := ProgressSourcesValid(jp.Sources); err != nil {
		return err
	}
	return nil
}

// ProgressSourcesValid bounds the contribution-source list: at least one
// full commit OID, at most ProgressMaxSources, every entry a valid OID.
func ProgressSourcesValid(sources []string) error {
	if len(sources) < 1 {
		return errors.New("progress: no contribution source")
	}
	if len(sources) > ProgressMaxSources {
		return fmt.Errorf("progress: more than %d contribution sources", ProgressMaxSources)
	}
	for i, s := range sources {
		if !GitOID(s) {
			return fmt.Errorf("progress: source %d is not a full commit OID", i)
		}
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
	Candidate string `json:"candidate"`
	Base      string `json:"base"`
	Target    string `json:"target,omitempty"`
	Digest    string `json:"digest"`
	// Sources lists the contributing commits as full OIDs, Candidate's
	// ancestors: at least one, at most ProgressMaxSources.
	Sources []string `json:"sources"`
}

// ProgressCommitMessage renders the internal commit message: one type
// line, then bounded header fields. Sources render one per header so a
// repeated contribution never has to be comma-parsed. A source that is
// not a plain full OID line is dropped instead of rendered, so an invalid
// value can never inject a header; metadata that loses its last source
// that way simply fails to parse back, never misreads.
func ProgressCommitMessage(m ProgressCommitMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n", ProgressMessageType, ProgressMessageVersion)
	fmt.Fprintf(&b, "ClickVibe-Progress-Candidate: %s\n", m.Candidate)
	fmt.Fprintf(&b, "ClickVibe-Progress-Base: %s\n", m.Base)
	if m.Target != "" {
		fmt.Fprintf(&b, "ClickVibe-Progress-Target: %s\n", m.Target)
	}
	// A digest is always a single line: one carrying a newline is dropped
	// like a non-OID source, so it can never inject header lines; the
	// parser then fails closed on the missing digest.
	if !strings.ContainsAny(m.Digest, "\n\r") {
		fmt.Fprintf(&b, "ClickVibe-Progress-Digest: %s\n", m.Digest)
	}
	for _, s := range m.Sources {
		if !GitOID(s) {
			continue // never let a non-OID source inject header or message lines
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
		hasTarget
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
		bit := 0
		switch strings.TrimPrefix(name, "ClickVibe-Progress-") {
		case "Candidate":
			bit = hasCandidate
		case "Base":
			bit = hasBase
		case "Target":
			bit = hasTarget
		case "Digest":
			bit = hasDigest
		case "Source":
			m.Sources = append(m.Sources, value)
			continue
		default:
			return ProgressCommitMeta{}, false
		}
		if seen&bit != 0 {
			return ProgressCommitMeta{}, false // duplicate field
		}
		seen |= bit
		switch bit {
		case hasCandidate:
			m.Candidate = value
		case hasBase:
			m.Base = value
		case hasTarget:
			m.Target = value
		case hasDigest:
			m.Digest = value
		}
	}
	const required = hasCandidate | hasBase | hasDigest
	if seen&required != required {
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
	// A digest is one header value, one line: a newline would inject
	// header lines into the commit message.
	if strings.ContainsAny(m.Digest, "\n\r") {
		return errors.New("progress commit: digest spans multiple lines")
	}
	if err := ProgressSourcesValid(m.Sources); err != nil {
		return fmt.Errorf("progress commit: %v", err)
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
	// is the initial Version the issue was claimed with: "" when the claim
	// carried no development progress (the ref must not exist yet),
	// otherwise that claimed Version OID. The Node side alone maintains the
	// continuous compare-and-swap between saves — it re-reads the current
	// ref value itself and passes the real old value to the Server, so the
	// caller never supplies one. A mismatch is reported as
	// ErrProgressExpectMismatch and leaves any existing saved progress
	// untouched.
	SaveProgress(ctx context.Context, repo string, meta ProgressCommitMeta, expect string) error
	// LoadProgress reads back the latest saved progress for the issue,
	// returning the metadata and the ref's current value. An absent ref
	// returns ErrProgressAbsent — callers treat that as "no development
	// progress" and use the original start path. When the issue is known
	// to carry progress (the Job block is present) but the read fails or
	// the ref cannot be resolved, that is a hard error, never
	// ErrProgressAbsent: a known progress must not be silently treated as
	// absent and overwritten.
	LoadProgress(ctx context.Context, repo string) (ProgressCommitMeta, string, error)
}

// ErrProgressAbsent reports that no development progress exists for the
// issue. It is a normal state, never an error path.
var ErrProgressAbsent = errors.New("development progress: none saved")

// ErrProgressExpectMismatch reports a lost compare-and-swap race. The
// caller re-reads through the Git channel before any bounded retry; it
// never overwrites a version it did not observe.
var ErrProgressExpectMismatch = errors.New("development progress: ref changed since read")

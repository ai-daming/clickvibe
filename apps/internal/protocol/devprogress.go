package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Shared development-progress contract for an integrated candidate (#689)
// and parallel Worker contributions (#801).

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
// Job. It identifies saved code under Ref and Version. Resumption still
// passes through normal integration, checks and review.
type JobProgress struct {
	// Ref is the full progress ref name (see ProgressRef) holding the
	// latest internal progress commit.
	Ref string `json:"ref"`
	// Start is the real code start for a v2 snapshot. If Candidate exists,
	// Start is equal to or an ancestor of it. An empty Start identifies v1.
	Start string `json:"start,omitempty"`
	// Candidate is the actual integrated code candidate, if one exists.
	// V1 requires it. V2 resumes at Start when it is empty.
	Candidate string `json:"candidate"`
	// Base is the saved target baseline.
	Base string `json:"base"`
	// Target is the current target head at integration time, when it
	// differs from Base. Empty means Candidate already sits on Base.
	Target string `json:"target,omitempty"`
	// Digest is the issue version digest the saved work was done against.
	Digest string `json:"digest"`
	// Sources lists v1 contribution commits integrated into Candidate.
	// V2 Worker details are in the exact Git object identified by Version.
	Sources []string `json:"sources,omitempty"`
	// Version is the latest confirmed progress commit SHA — the empty-tree
	// metadata commit that Ref points at. The initial version is that first
	// confirmed internal commit itself; an issue without development
	// progress carries no JobProgress block at all (Job.Progress is nil),
	// so a valid block on the wire always has a Version OID. The Node side
	// advances Version only after the Server confirms the compare-and-swap.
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
	ref, ok := strings.CutPrefix(jp.Ref, ProgressRefNamespace)
	if !ok {
		return errors.New("progress: ref outside the clickvibe progress namespace")
	}
	if jp.Start != "" {
		if !progressHex(ref, 64) {
			return errors.New("progress: invalid issue ref")
		}
		if !progressOID(jp.Version) || jp.Expect != "" && !progressOID(jp.Expect) {
			return errors.New("progress: invalid ref revision")
		}
		return (ProgressCommitMeta{
			Start: jp.Start, Candidate: jp.Candidate, Base: jp.Base,
			Target: jp.Target, Digest: jp.Digest, Sources: jp.Sources,
		}).parallelValid()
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
// its message. Its empty-tree commit uses Parents for its direct Git parents.
// Successive saves never chain internal progress commits.
type ProgressCommitMeta struct {
	// Candidate, Base, Target and Digest mirror the JobProgress fields of
	// the same names.
	Candidate string `json:"candidate"`
	Base      string `json:"base"`
	Target    string `json:"target,omitempty"`
	Digest    string `json:"digest"`
	// Start mirrors JobProgress.Start. Workers records v2 source provenance.
	Start   string           `json:"start,omitempty"`
	Workers []ProgressWorker `json:"workers,omitempty"`
	// Sources lists the v1 contributing commits as full OIDs, Candidate's
	// ancestors: at least one, at most ProgressMaxSources.
	Sources []string `json:"sources"`
}

// ProgressCommitMessage renders the versioned internal commit message.
// Invalid v2 metadata yields an empty message. The v1 renderer retains its
// original behavior of omitting invalid source lines and multiline digests.
func ProgressCommitMessage(m ProgressCommitMeta) string {
	if m.Start != "" || len(m.Workers) != 0 {
		return parallelProgressMessage(m)
	}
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
	// Two opening lines, at most five scalar fields, and the source list.
	const maxLines = 2 + 5 + ProgressMaxSources
	lines := strings.SplitN(strings.TrimRight(msg, "\n"), "\n", maxLines+1)
	if len(lines) < 4 || len(lines) > maxLines {
		return ProgressCommitMeta{}, false
	}
	version, ok := strings.CutPrefix(lines[0], ProgressMessageType+" ")
	if !ok || version != ProgressMessageVersion && version != ProgressFormatV2 || lines[1] != "" {
		return ProgressCommitMeta{}, false
	}
	var m ProgressCommitMeta
	fields := map[string]*string{
		"Candidate": &m.Candidate,
		"Base":      &m.Base,
		"Target":    &m.Target,
		"Digest":    &m.Digest,
	}
	if version == ProgressFormatV2 {
		fields["Start"] = &m.Start
	}
	for _, line := range lines[2:] {
		name, value, ok := strings.Cut(line, ": ")
		if !ok {
			return ProgressCommitMeta{}, false
		}
		name, ok = strings.CutPrefix(name, "ClickVibe-Progress-")
		if !ok {
			return ProgressCommitMeta{}, false
		}
		switch {
		case name == "Source" && version == ProgressMessageVersion:
			if len(m.Sources) == ProgressMaxSources {
				return ProgressCommitMeta{}, false
			}
			m.Sources = append(m.Sources, value)
		case name == "Worker" && version == ProgressFormatV2:
			worker, ok := parseProgressWorker(value)
			if !ok || len(m.Workers) == ProgressMaxSources {
				return ProgressCommitMeta{}, false
			}
			m.Workers = append(m.Workers, worker)
		default:
			field := fields[name]
			if field == nil || version == ProgressFormatV2 && value == "" {
				return ProgressCommitMeta{}, false
			}
			*field = value
			delete(fields, name)
		}
	}
	if version == ProgressFormatV2 && m.Start == "" {
		return ProgressCommitMeta{}, false
	}
	if ProgressCommitMetaValid(m) != nil {
		return ProgressCommitMeta{}, false
	}
	return m, true
}

// ProgressCommitMetaValid is the structural check shared by the message
// builder and the parser.
func ProgressCommitMetaValid(m ProgressCommitMeta) error {
	if m.Start != "" || len(m.Workers) != 0 {
		return m.parallelValid()
	}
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
// supplies the current snapshot. The Node builds the empty-tree commit
// using Parents, sends the increment over the existing Git bundle channel,
// and advances Version after confirming the compare-and-swap against Expect.
// Saving must not block lease renewal or mask the original failure.
type ProgressSaver interface {
	// SaveProgress persists one development snapshot for the issue. expect
	// is the initial Version the issue was claimed with: "" when the claim
	// carried no development progress (the ref must not exist yet),
	// otherwise that claimed Version OID. The Node side alone maintains the
	// continuous compare-and-swap between saves using the last confirmed
	// value. A mismatch is reported as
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

package protocol

// The #820 recovery contract. When a delivery is interrupted or the Runner
// changes, the Server may hand the next Job a Recovery block naming the
// candidate whose formal approval it could verify, so the team reuses that
// approval and only re-produces the delivery evidence Missing names — never
// a second review round over unchanged work. A Job without a Recovery block
// runs ordinary execution: nothing here relaxes the review gates, the
// mandatory evidence rules, or the human approval policy. Complete ready
// receipts keep travelling in ResumeEvidence exactly as before.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// ArchiveEventID is the recovery reference to one archived event: the
// Server's content hash of the claim key and the event ID, as the ready
// receipt already records it. It names the exact archived event a piece of
// delivery evidence came from, so recovery can re-verify the original
// instead of trusting a description.
func ArchiveEventID(key, event string) string {
	return hashParts(key, event)
}

// hashParts is the Server's joined-parts content hash (server.hash).
func hashParts(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// HumanFeedbackDigest is the claim-time digest of an issue thread's human
// feedback: every non-team comment row in thread order, JSON-encoded and
// hashed with the shared feedback digest. An unknown role is kept as human
// feedback and warned about, never silently dropped. A thread with no human
// feedback still digests its empty row list, matching the Server's persisted
// FeedbackHuman; empty string means the digest could not be computed
// (unknown), never "no human feedback". The Team records this digest on a new
// approval's basis, so recovery compares the same fact the Server persists as
// FeedbackHuman.
func HumanFeedbackDigest(issue string, cs []Comment) string {
	rows := make([][5]string, 0, len(cs))
	for _, c := range cs {
		switch c.Role {
		case "lead", "assistant", "system", "server":
			continue
		case "user":
		default:
			slog.Warn("unknown feedback role kept as human feedback", "issue", issue, "role", c.Role)
		}
		rows = append(rows, [5]string{c.ID, c.RequestID, c.Role, c.Author, c.Text})
	}
	b, err := json.Marshal(rows)
	if err != nil {
		// The rows are plain string arrays; marshalling cannot fail.
		slog.Warn("human feedback digest fallback", "issue", issue)
		return ""
	}
	return FeedbackDigest(string(b))
}

// CheckSet fingerprints a configured check list so a reused check result
// always matches the exact check list that produced it. The list is
// JSON-encoded whole, so groupings like [["a","b"]] and [["a"],["b"]] never
// collide; a nil list and an empty one are the same no-checks set.
func CheckSet(checks [][]string) string {
	if checks == nil {
		checks = [][]string{}
	}
	b, err := json.Marshal(checks)
	if err != nil {
		return "" // plain strings; marshalling cannot fail
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// EvidenceItem is one entry of an approval's pending-evidence ledger: a
// piece of mandatory delivery material the delivery still has to archive or
// re-verify. Event locates the archived event by ArchiveEventID; Kind names
// the material family: a streamed original (OriginalKind, produced by the
// Team), an archived artifact (EvidenceKindArtifact, produced by the Team),
// or the recorded review evidence (EvidenceKindReview, named only by the
// Server's recovery list). Digest binds the exact content bytes — an
// original always carries its manifest digest; Note is an optional bounded
// single-line description.
type EvidenceItem struct {
	Event  string `json:"event,omitempty"`  // ArchiveEventID of the archived event
	Kind   string `json:"kind"`             // original, artifact, review
	Digest string `json:"digest,omitempty"` // content digest when the bytes are bound
	Note   string `json:"note,omitempty"`   // bounded single-line description
}

// Evidence kinds reuse the contract's existing event vocabulary.
const (
	EvidenceKindArtifact = "artifact"
	EvidenceKindReview   = "review"
)

// Valid checks one ledger entry: a known material family, an anchor that
// locates it — the archived event reference, or the content digest — and a
// note that stays a bounded single line. An original always carries its
// manifest digest; an entry with neither anchor names only what kind of
// material is missing and is refused, because it cannot be re-checked
// against anything.
func (e EvidenceItem) Valid() error {
	switch e.Kind {
	case OriginalKind, EvidenceKindArtifact, EvidenceKindReview:
	default:
		return fmt.Errorf("evidence kind %q is not %s, %s or %s", e.Kind, OriginalKind, EvidenceKindArtifact, EvidenceKindReview)
	}
	if e.Event != "" && !ArtifactDigest(e.Event) {
		return errors.New("evidence event reference is not an archived-event hash")
	}
	if e.Kind == OriginalKind && !ArtifactDigest(e.Digest) {
		return errors.New("an original item binds the content digest its manifest carries")
	}
	if e.Digest != "" && !ArtifactDigest(e.Digest) {
		return errors.New("evidence digest is not a lowercase 64-hex digest")
	}
	if e.Event == "" && e.Digest == "" {
		return errors.New("an evidence item anchors the archived event or the content digest it can be re-checked against")
	}
	if strings.ContainsAny(e.Note, "\n\r\x00") {
		return errors.New("an evidence note stays a bounded single line")
	}
	return nil
}

// Key is the identity of one material piece: the same piece listed twice —
// by a retry, or in a later recovery — compares equal regardless of note
// wording, which is free description.
func (e EvidenceItem) Key() string {
	return e.Event + "\x00" + e.Kind + "\x00" + e.Digest
}

// EqualEvidenceItems compares two ledgers as sets of their Key entries:
// order and note wording carry no meaning, so a retry that re-reports the
// same facts is equal to the original list, and nothing new appears without
// a new key.
func EqualEvidenceItems(a, b []EvidenceItem) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make([]string, 0, len(a)+len(b))
	for _, e := range a {
		keys = append(keys, e.Key())
	}
	sort.Strings(keys)
	for _, e := range b {
		keys = append(keys, e.Key())
	}
	sort.Strings(keys[len(a):])
	for i := range a {
		if keys[i] != keys[len(a)+i] {
			return false
		}
	}
	return true
}

// ReviewBasis is the optional basis a formal approval records on its own
// Review record: the verifiable facts the judgment rested on, so recovery
// compares them instead of trusting a bare approval. The candidate, baseline
// and issue version stay in the record's own Head, Base and Digest fields.
// Every field is optional; records written before this structure carry no
// Basis at all and verify exactly as before.
type ReviewBasis struct {
	// Spec is the implementation plan the review judged, SpecDigest the
	// issue version it was recorded against.
	Spec       string `json:"spec,omitempty"`
	SpecDigest string `json:"spec_digest,omitempty"`
	// FeedbackHuman is the digest of the human feedback the review was
	// conducted under (HumanFeedbackDigest), matching the Server's persisted
	// FeedbackHuman. Empty string means unknown, never "no human feedback".
	FeedbackHuman string `json:"feedback_human,omitempty"`
	// Checks is the fingerprint (Project.CheckFingerprint) of the complete configured check
	// list the round ran under.
	Checks string `json:"checks,omitempty"`
	// CheckTestScopes reports the evidence scope shown for checks with a
	// configured plan or result. It carries across delivery recovery.
	CheckTestScopes []string `json:"check_test_scopes,omitempty"`
	// WorkerEvidence names the verified Worker contributions the delivery
	// result publishes.
	WorkerEvidence []string `json:"worker_evidence,omitempty"`
	// Pending is the mandatory-evidence checklist at review close: the
	// pieces the delivery still has to archive or re-verify. nil (JSON
	// null) means the checklist was never collected — legacy records and
	// producers that skipped the snapshot; a non-nil list, including an
	// empty one (JSON []), is a collected snapshot saying "nothing left to
	// produce". The plain json tag keeps null and [] apart across
	// round-trips.
	Pending []EvidenceItem `json:"pending"`
}

// Valid checks the structural contract: at least one bound fact, check
// fingerprints and digests of the right shape, and ledger entries that each
// carry their own contract. Whether the digests match the Server's
// persisted copies is the receiver's comparison, never this validation.
func (b ReviewBasis) Valid() error {
	if b.Spec == "" && b.SpecDigest == "" && b.FeedbackHuman == "" && b.Checks == "" &&
		len(b.WorkerEvidence) == 0 && len(b.Pending) == 0 {
		return errors.New("a review basis binds at least one verifiable fact")
	}
	if b.SpecDigest != "" && !ArtifactDigest(b.SpecDigest) {
		return errors.New("basis spec digest is not a lowercase 64-hex digest")
	}
	if b.FeedbackHuman != "" && !ArtifactDigest(b.FeedbackHuman) {
		return errors.New("basis feedback digest is not a lowercase 64-hex digest")
	}
	if b.Checks != "" && !ArtifactDigest(b.Checks) {
		return errors.New("basis check fingerprint is not a lowercase 64-hex digest")
	}
	for i, e := range b.WorkerEvidence {
		if strings.TrimSpace(e) == "" {
			return fmt.Errorf("worker evidence %d is blank", i+1)
		}
	}
	for i := range b.Pending {
		if err := b.Pending[i].Valid(); err != nil {
			return fmt.Errorf("pending %d: %w", i+1, err)
		}
	}
	return nil
}

// DeliveryRecovery is the optional Job block in which the Server names a
// formal approval it could verify against its persisted review record, with
// the mandatory delivery evidence still missing. Head binds the approval's
// candidate — a recovery block for another head is stale and ignored.
// Missing lists what the delivery must still confirm; an entry whose Kind is
// OriginalKind blocks delivery until its original is recovered. The
// confirmed material is the basis's Pending minus Missing, so a resuming
// delivery re-archives nothing already confirmed. FeedbackChanged marks
// human feedback that arrived after the approval: whether it changes the
// review basis is the Lead's judgment. Unverified approvals travel without
// this block and take the ordinary flow.
type DeliveryRecovery struct {
	Head            string         `json:"head"`
	Missing         []EvidenceItem `json:"missing,omitempty"`
	FeedbackChanged bool           `json:"feedback_changed,omitempty"`
}

// Valid checks the structural contract: a named candidate and ledger
// entries that each carry their own contract. Equality with the Job's Head
// and digest matching against persisted facts remain the receiver's checks.
func (r DeliveryRecovery) Valid() error {
	if strings.TrimSpace(r.Head) == "" {
		return errors.New("a recovery block names the candidate its verified approval published")
	}
	for i := range r.Missing {
		if err := r.Missing[i].Valid(); err != nil {
			return fmt.Errorf("missing %d: %w", i+1, err)
		}
	}
	return nil
}

// PendingEvidenceReader optionally supplies the mandatory-evidence snapshot
// a Team records on a new approval's basis. The Team calls it once before
// recording the conclusion and fixes the returned list into
// Review.Basis.Pending, so retries and later recovery reads compare equal
// against one collected snapshot instead of re-deriving a moving list.
type PendingEvidenceReader interface {
	PendingEvidence(ctx context.Context) ([]EvidenceItem, error)
}

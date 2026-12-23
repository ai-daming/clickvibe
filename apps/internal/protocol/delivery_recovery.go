package protocol

// The #820 recovery contract. When a delivery is interrupted or the Runner
// changes, the Server may hand the next Job a Recovery block naming the
// candidate whose formal approval it could verify, so the team reuses that
// approval and only re-produces the delivery evidence Missing names —
// never a second review round over unchanged work. A Job without a
// Recovery block runs ordinary execution: nothing here relaxes the review
// gates, the mandatory evidence rules, or the human approval policy, and
// an unverifiable basis takes the ordinary flow rather than a Recovery
// shortcut. Complete ready receipts keep travelling in ResumeEvidence
// exactly as before; Recovery covers only the no-receipt-but-verifiable
// path.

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
	return HashParts(key, event)
}

// HashParts is the Server's joined-parts content hash, promoted so the
// recovery contract derives the same event references the Server already
// persists.
func HashParts(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// HumanFeedbackDigest is the claim-time digest of an issue thread's human
// feedback: every non-team comment row in thread order, JSON-encoded and
// hashed with the shared feedback digest. An unknown role is kept as human
// feedback and warned about, never silently dropped. The Team records this
// digest on a new approval's basis, so recovery compares the same fact the
// Server already persists as FeedbackHuman.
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
// JSON-encoded whole, so groupings like [["a","b"]] and [["a"],["b"]] can
// never collide into the same byte stream; a nil list and an empty one are
// the same no-checks set.
func CheckSet(checks [][]string) string {
	if checks == nil {
		checks = [][]string{}
	}
	enc, err := json.Marshal(checks)
	if err != nil {
		// Commands are plain strings; marshalling cannot fail. Reach here
		// only for a hostile replace of the slice contents.
		return ""
	}
	h := sha256.Sum256(enc)
	return hex.EncodeToString(h[:])
}

// EvidenceItem is one entry of an approval's pending-evidence ledger: a
// piece of mandatory delivery material the delivery still has to archive
// or re-verify. Event locates the archived event the material lives in,
// by ArchiveEventID; Kind names the material family using the contract's
// existing vocabulary — an original, an artifact, or the review evidence;
// Digest binds the exact content bytes when the material is retrievable
// (an original always carries its manifest digest); Note is an optional
// bounded, single-line description.
type EvidenceItem struct {
	Event  string `json:"event,omitempty"`  // ArchiveEventID of the archived event
	Kind   string `json:"kind"`             // original, artifact, review
	Digest string `json:"digest,omitempty"` // content digest when the bytes are bound
	Note   string `json:"note,omitempty"`   // bounded single-line description
}

// Evidence kinds reuse the contract's existing names: OriginalKind is the
// streamed-original event kind, "artifact" the artifact family, and
// "review" the recorded review evidence the delivery gates check.
const (
	EvidenceKindArtifact = "artifact"
	EvidenceKindReview   = "review"
)

// Valid checks one ledger entry: a known material family, an anchor that
// locates it — the archived event reference, or the content digest when
// the bytes are bound — and a note that stays a bounded single line. An
// original always carries its manifest digest; a family-level gap with
// neither anchor names only what kind of material is missing and is
// refused, because it cannot be re-checked against anything.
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
// same facts — in any order, with reworded notes — is equal to the
// original list, and nothing new appears without a new key.
func EqualEvidenceItems(a, b []EvidenceItem) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make([]string, 0, len(a))
	for _, e := range a {
		keys = append(keys, e.Key())
	}
	sort.Strings(keys)
	other := make([]string, 0, len(b))
	for _, e := range b {
		other = append(other, e.Key())
	}
	sort.Strings(other)
	for i := range keys {
		if keys[i] != other[i] {
			return false
		}
	}
	return true
}

// ReviewBasis is the optional basis a formal approval records on its own
// Review record: the verifiable facts the judgment rested on, so recovery
// compares them instead of trusting a bare approval. The candidate,
// baseline and issue version stay in the record's own Head, Base and
// Digest fields. Every field is optional; records written before this
// structure carry no Basis at all and verify exactly as before — absence
// is the legacy shape, never an assumption of validity or of loss.
type ReviewBasis struct {
	// Spec is the implementation plan the review judged, SpecDigest the
	// issue version it was recorded against. They mirror the Job's Spec
	// and SpecDigest pairing, so a resuming delivery compares the same
	// plan instead of duplicating the decision's authoritative copy by
	// digest alone.
	Spec       string `json:"spec,omitempty"`
	SpecDigest string `json:"spec_digest,omitempty"`
	// FeedbackHuman is the digest of the human feedback the review was
	// conducted under (HumanFeedbackDigest), the same fact the Server
	// persists as FeedbackHuman. Empty when no human feedback existed.
	FeedbackHuman string `json:"feedback_human,omitempty"`
	// Checks is the fingerprint (CheckSet) of the complete configured
	// check list the round ran under, so a reused check result matches the
	// exact check list that produced it.
	Checks string `json:"checks,omitempty"`
	// WorkerEvidence names the verified Worker contributions the delivery
	// result publishes, as the Team's publish step constructs them.
	WorkerEvidence []string `json:"worker_evidence,omitempty"`
	// Pending is the mandatory-evidence checklist at review close: the
	// pieces the delivery still has to archive or re-verify. nil means the
	// checklist was never collected (legacy records, and any producer that
	// did not take a snapshot); a non-nil list — including an empty one —
	// is a collected snapshot that says "nothing left to produce". The
	// distinction survives JSON round-trips through the custom marshalling
	// below: an uncollected checklist serializes as absent, a collected
	// empty one as []. A recovery reader treats the list as fixed across
	// retries: the same basis reports the same list, compared with
	// EqualEvidenceItems.
	Pending []EvidenceItem `json:"pending"`
}

// pendingJSON mirrors ReviewBasis with a plain presence flag, so the
// collected-vs-uncollected distinction of Pending survives encoding: Go's
// omitempty drops a non-nil empty slice just like a nil one, and a plain
// field would turn nil into a null that old readers could misread as a
// collected empty list.
type pendingJSON struct {
	Spec           string          `json:"spec,omitempty"`
	SpecDigest     string          `json:"spec_digest,omitempty"`
	FeedbackHuman  string          `json:"feedback_human,omitempty"`
	Checks         string          `json:"checks,omitempty"`
	WorkerEvidence []string        `json:"worker_evidence,omitempty"`
	Pending        *[]EvidenceItem `json:"pending,omitempty"`
	HasPending     bool            `json:"pending_collected"`
}

// MarshalJSON encodes the basis, keeping a collected empty checklist as []
// and an uncollected one absent (with pending_collected false).
func (b ReviewBasis) MarshalJSON() ([]byte, error) {
	j := pendingJSON{
		Spec: b.Spec, SpecDigest: b.SpecDigest, FeedbackHuman: b.FeedbackHuman,
		Checks: b.Checks, WorkerEvidence: b.WorkerEvidence,
		HasPending: b.Pending != nil,
	}
	if b.Pending != nil {
		p := b.Pending
		j.Pending = &p
	}
	return json.Marshal(j)
}

// UnmarshalJSON reads any basis shape: a null or absent pending is an
// uncollected checklist; a present array — empty or not — is a collected
// snapshot. The pending_collected flag is accepted for symmetry with the
// marshalled form and adds nothing beyond the array's own presence.
func (b *ReviewBasis) UnmarshalJSON(data []byte) error {
	var raw pendingJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*b = ReviewBasis{
		Spec: raw.Spec, SpecDigest: raw.SpecDigest, FeedbackHuman: raw.FeedbackHuman,
		Checks: raw.Checks, WorkerEvidence: raw.WorkerEvidence,
	}
	if raw.Pending != nil {
		b.Pending = *raw.Pending
	}
	return nil
}

// Valid checks the structural contract: at least one bound fact, check
// fingerprints and digests of the right shape, and ledger entries that
// each carry their own contract. Whether the digests match the Server's
// persisted copies is the receiver's comparison, never this validation.
func (b ReviewBasis) Valid() error {
	if b.Spec == "" && b.SpecDigest == "" && b.FeedbackHuman == "" && b.Checks == "" &&
		len(b.WorkerEvidence) == 0 && b.Pending == nil {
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
// formal approval it could verify against its persisted review record,
// with the mandatory delivery evidence still missing. Head binds the
// approval's candidate — a recovery block for another head is stale and
// ignored, like any other mismatched evidence. Missing lists what the
// delivery must still confirm; an entry whose Kind is OriginalKind blocks
// delivery until its original is recovered, because without it the
// approval's basis cannot be re-checked. The confirmed material is the
// basis's Pending minus Missing, so a resuming delivery re-archives
// nothing already confirmed and produces only what remains. FeedbackChanged
// marks human feedback that arrived after the approval: whether it changes
// the review basis is the Lead's judgment, so the team reads it and decides
// before reusing anything. Unverified approvals travel without this block
// and take the ordinary flow.
type DeliveryRecovery struct {
	Head            string         `json:"head"`
	Missing         []EvidenceItem `json:"missing,omitempty"`
	FeedbackChanged bool           `json:"feedback_changed,omitempty"`
}

// Valid checks the structural contract: a named candidate and ledger
// entries that each carry their own contract. Equality with the Job's Head
// and digest, and digest matching against persisted facts, remain the
// receiver's checks — a recovery block never substitutes for the ordinary
// verification.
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

// PendingEvidenceReader optionally supplies the mandatory-evidence
// snapshot a Team records on a new approval's basis. The Team calls it
// once before recording the conclusion and fixes the returned list into
// Review.Basis.Pending, so retries and later recovery reads compare equal
// against one collected snapshot instead of re-deriving a moving list.
type PendingEvidenceReader interface {
	PendingEvidence(ctx context.Context) ([]EvidenceItem, error)
}

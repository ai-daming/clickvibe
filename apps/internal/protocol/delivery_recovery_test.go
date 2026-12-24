package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestReviewBasisValid(t *testing.T) {
	empty := ReviewBasis{}
	if empty.Valid() == nil {
		t.Fatal("an empty basis binds no fact and is refused")
	}
	b := ReviewBasis{Spec: "plan", SpecDigest: digestHex("issue")}
	if b.Valid() != nil {
		t.Fatalf("a plan with its digest is a valid basis: %v", b.Valid())
	}
	if (ReviewBasis{Checks: CheckSet([][]string{{"go", "test"}})}).Valid() != nil {
		t.Fatal("a check fingerprint alone is a valid basis")
	}
	if (ReviewBasis{Checks: "nothex"}).Valid() == nil {
		t.Fatal("a malformed check fingerprint is refused")
	}
	if (ReviewBasis{SpecDigest: "short"}).Valid() == nil {
		t.Fatal("a malformed spec digest is refused")
	}
	if (ReviewBasis{WorkerEvidence: []string{" "}}).Valid() == nil {
		t.Fatal("a blank worker evidence entry is refused")
	}
	// Legacy records carry no basis at all; nil passes nothing here and
	// Review.Validate must keep accepting such records unchanged.
}

func TestReviewBasisPendingShapes(t *testing.T) {
	b := ReviewBasis{SpecDigest: digestHex("issue"), Pending: []EvidenceItem{
		{Kind: OriginalKind, Digest: digestHex("orig"), Event: ArchiveEventID("claim", "evt1")},
	}}
	if b.Valid() != nil {
		t.Fatalf("a pending original with digest and event anchor is valid: %v", b.Valid())
	}
	b.Pending[0].Digest = ""
	if b.Valid() == nil {
		t.Fatal("an original pending item without its content digest is refused")
	}
	b.Pending[0].Digest = digestHex("orig")
	b.Pending[0].Note = "line1\nline2"
	if b.Valid() == nil {
		t.Fatal("a multi-line note is refused")
	}
}

func TestPendingJSONNullVsEmptySurvives(t *testing.T) {
	uncollected, err := json.Marshal(ReviewBasis{Spec: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	collectedEmpty, err := json.Marshal(ReviewBasis{Spec: "plan", Pending: []EvidenceItem{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(uncollected), `"pending":null`) {
		t.Fatalf("an uncollected checklist serializes as null: %s", uncollected)
	}
	if !strings.Contains(string(collectedEmpty), `"pending":[]`) {
		t.Fatalf("a collected empty checklist serializes as []: %s", collectedEmpty)
	}
	var nilBack, emptyBack ReviewBasis
	if err := json.Unmarshal(uncollected, &nilBack); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(collectedEmpty, &emptyBack); err != nil {
		t.Fatal(err)
	}
	if nilBack.Pending != nil || emptyBack.Pending == nil || len(emptyBack.Pending) != 0 {
		t.Fatalf("round-trip lost the null-vs-empty distinction: %#v / %#v", nilBack.Pending, emptyBack.Pending)
	}
	// A basis JSON without the pending field at all (hand-written or older
	// producer) reads as uncollected, never as a collected empty list.
	var absent ReviewBasis
	if err := json.Unmarshal([]byte(`{"spec":"plan"}`), &absent); err != nil {
		t.Fatal(err)
	}
	if absent.Pending != nil {
		t.Fatalf("an absent pending field reads as uncollected: %#v", absent.Pending)
	}
}

func TestEvidenceItemValid(t *testing.T) {
	if (EvidenceItem{Kind: "mystery"}).Valid() == nil {
		t.Fatal("an unknown evidence kind is refused")
	}
	item := EvidenceItem{Kind: OriginalKind, Digest: digestHex("bytes"), Event: ArchiveEventID("key", "evt")}
	if item.Valid() != nil {
		t.Fatalf("a well-anchored original item is valid: %v", item.Valid())
	}
	if (EvidenceItem{Kind: EvidenceKindArtifact, Note: "ok", Event: ArchiveEventID("k", "2")}).Valid() != nil {
		t.Fatal("an artifact item anchored by its archived event is valid")
	}
	if (EvidenceItem{Kind: EvidenceKindReview}).Valid() == nil {
		t.Fatal("a review item without any anchor is refused")
	}
	if (EvidenceItem{Kind: EvidenceKindArtifact, Event: "short"}).Valid() == nil {
		t.Fatal("a malformed event reference is refused")
	}
}

func TestEqualEvidenceItemsRetryStable(t *testing.T) {
	a := []EvidenceItem{
		{Kind: OriginalKind, Digest: digestHex("a"), Event: ArchiveEventID("k", "1"), Note: "first"},
		{Kind: EvidenceKindArtifact, Event: ArchiveEventID("k", "2")},
	}
	retry := []EvidenceItem{
		{Kind: EvidenceKindArtifact, Event: ArchiveEventID("k", "2"), Note: "reworded"},
		{Kind: OriginalKind, Digest: digestHex("a"), Event: ArchiveEventID("k", "1"), Note: "same piece, other words"},
	}
	if !EqualEvidenceItems(a, retry) {
		t.Fatal("a retry re-reporting the same pieces in another order is equal")
	}
	if EqualEvidenceItems(a, append(retry, EvidenceItem{Kind: EvidenceKindReview})) {
		t.Fatal("a new piece is a new key, never equal")
	}
}

func TestCheckSetMatchesTeamAlgorithm(t *testing.T) {
	grouped := CheckSet([][]string{{"a", "b"}})
	split := CheckSet([][]string{{"a"}, {"b"}})
	if grouped == split {
		t.Fatal("different groupings must not collide")
	}
	if CheckSet(nil) != CheckSet([][]string{}) {
		t.Fatal("nil and empty are the same no-checks set")
	}
	if len(grouped) != 64 {
		t.Fatalf("the fingerprint is a sha256 hex digest, got %d chars", len(grouped))
	}
}

func TestHumanFeedbackDigestIgnoresTeamRoles(t *testing.T) {
	cs := []Comment{
		{ID: "1", Role: "user", Text: "please free disk space"},
		{ID: "2", Role: "assistant", Text: "done"},
		{ID: "3", Role: "user", Text: "requirements unchanged"},
	}
	d := HumanFeedbackDigest("i", cs)
	if d == "" || len(d) != 64 {
		t.Fatalf("the digest binds the human feedback, got %q", d)
	}
	team := append(append([]Comment(nil), cs...), Comment{ID: "4", Role: "lead", Text: "noted"})
	if HumanFeedbackDigest("i", team) != d {
		t.Fatal("team-side comments never change the human feedback digest")
	}
	reordered := []Comment{cs[2], cs[1], cs[0]}
	if HumanFeedbackDigest("i", reordered) == d {
		t.Fatal("thread order is part of the digest")
	}
	empty := FeedbackDigest("[]")
	if empty == "" || HumanFeedbackDigest("i", nil) != empty || HumanFeedbackDigest("i", []Comment{{Role: "assistant", Text: "only team"}}) != empty {
		t.Fatal("no human feedback still digests the empty row list like the Server's FeedbackHuman")
	}
}

func TestArchiveEventIDStable(t *testing.T) {
	a := ArchiveEventID("claim1", "evt9")
	if a != ArchiveEventID("claim1", "evt9") || a == ArchiveEventID("claim2", "evt9") || len(a) != 64 {
		t.Fatalf("the reference is the claim-scoped event hash, got %q", a)
	}
}

func TestReviewBasisOnConclusion(t *testing.T) {
	r := Review{Decision: "approve", Message: "ok", Round: 1, Reviewer: "r", Guidance: "g1",
		Head: "h1", Base: "b1", Digest: "d1",
		Basis: &ReviewBasis{Spec: "plan", SpecDigest: digestHex("issue"), Checks: CheckSet([][]string{{"t"}})}}
	if r.Validate() != nil {
		t.Fatalf("a conclusion records its verifiable basis: %v", r.Validate())
	}
	r.Basis = &ReviewBasis{}
	if r.Validate() == nil {
		t.Fatal("an empty basis binds nothing and is refused")
	}
}

func TestReviewBasisRefusedOnInviteAndReset(t *testing.T) {
	inv := Review{Decision: DecisionInvite, Message: "please review", Round: 1,
		Assignments: []ReviewAssignment{{Member: "m1", Reviewer: "builtin", Guidance: "g1"}},
		Basis:       &ReviewBasis{Spec: "plan"}}
	if inv.Validate() == nil {
		t.Fatal("an invitation states no judgment and records no basis")
	}
	reset := Review{Decision: DecisionReset, Message: "systemic failure", Round: 2, Member: "lead",
		Findings: []Finding{{Severity: SeverityReset, Title: "same bug everywhere"}},
		Basis:    &ReviewBasis{Spec: "plan"}}
	if reset.Validate() == nil {
		t.Fatal("a design reset records no review basis")
	}
}

func TestLegacyReviewWithoutBasisUnchanged(t *testing.T) {
	r := Review{Decision: "approve", Message: "ok", Round: 1, Reviewer: "r", Guidance: "g1",
		Head: "h1", Base: "b1", Digest: "d1"}
	if r.Validate() != nil {
		t.Fatalf("a legacy record without a basis keeps validating: %v", r.Validate())
	}
}

func TestRecoveryBasisEqualUnderSameReview(t *testing.T) {
	basis := &ReviewBasis{Spec: "plan", SpecDigest: digestHex("issue"), FeedbackHuman: HumanFeedbackDigest("i", []Comment{{Role: "user", Text: "go on"}})}
	a := Review{Decision: "approve", Message: "ok", Round: 3, Reviewer: "r", Guidance: "g2", Head: "h", Base: "b", Digest: "d", Basis: basis}
	b := a
	b.Basis = &ReviewBasis{Spec: "plan", SpecDigest: basis.SpecDigest, FeedbackHuman: basis.FeedbackHuman}
	// sameReview on both sides is reflect.DeepEqual over the record: the
	// basis rides along, so a retry that re-reports the same basis — the
	// same snapshot, not a re-derivation — stays equal and no separate
	// comparison is needed.
	if !reflect.DeepEqual(a, b) {
		t.Fatal("identical bases keep the records equal under reflect.DeepEqual")
	}
	if a.Basis.Checks == "" {
		t.Log("empty checks compared exactly, as recorded")
	}
	b.Basis.Checks = CheckSet([][]string{{"t"}})
	if reflect.DeepEqual(a, b) {
		t.Fatal("a changed basis must not compare equal")
	}
}

func TestDeliveryRecoveryValid(t *testing.T) {
	if (DeliveryRecovery{}).Valid() == nil {
		t.Fatal("a recovery block names its candidate")
	}
	r := DeliveryRecovery{Head: "head1", Missing: []EvidenceItem{
		{Kind: OriginalKind, Digest: digestHex("orig"), Event: ArchiveEventID("k", "e")},
	}}
	if r.Valid() != nil {
		t.Fatalf("a verifiable approval with a missing original is valid: %v", r.Valid())
	}
	r.Head = " "
	if r.Valid() == nil {
		t.Fatal("a blank candidate is refused")
	}
	r.Head = "head1"
	r.Missing[0].Kind = EvidenceKindReview
	r.Missing[0].Digest = ""
	r.Missing[0].Event = "short"
	if r.Valid() == nil {
		t.Fatal("ledger entries carry their own contract")
	}
}

func TestJobRecoveryOptional(t *testing.T) {
	j := Job{Claim: "c"}
	if j.Recovery != nil {
		t.Fatal("ordinary execution carries no recovery block")
	}
	j.Recovery = &DeliveryRecovery{Head: "h", FeedbackChanged: true}
	b, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"recovery"`) {
		t.Fatalf("the recovery block travels on the job: %s", b)
	}
	var back Job
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Recovery == nil || back.Recovery.Head != "h" || !back.Recovery.FeedbackChanged {
		t.Fatalf("round-trip lost the recovery block: %#v", back.Recovery)
	}
}

// digestHex is a valid lowercase 64-hex digest built from a label.
func digestHex(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

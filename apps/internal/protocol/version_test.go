package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// Digest must reproduce the Server's issue digest byte for byte: claims,
// recorded plans, reviews and proposals are bound to it. The construction is
// the same hash the Server has always applied over ID, title and body.
func TestDigestMatchesServerBinding(t *testing.T) {
	i := Issue{ID: "12", Title: "work", Body: "goal"}
	sum := sha256.Sum256([]byte("12\x00work\x00goal"))
	if got, want := Digest(i), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("Digest: got %s want %s", got, want)
	}
	if Digest(i) == Digest(Issue{ID: "12", Title: "work", Body: "goal "}) {
		t.Fatal("a body byte change must change the digest")
	}
}

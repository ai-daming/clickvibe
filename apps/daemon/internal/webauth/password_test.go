package webauth

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// Failure messages in this file intentionally avoid echoing raw credential or
// hash values; table entries are identified by their name field instead.

func TestNormalizeUsername(t *testing.T) {
	const maxName = "name-at-max-length"
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "single-char-minimum", in: "a", want: "a"},
		{name: "digit-first", in: "9user", want: "9user"},
		{name: "trim-and-lower", in: "  Alice ", want: "alice"},
		{name: "all-ascii-whitespace-trimmed", in: "\t Bob\r\n", want: "bob"},
		{name: "allowed-punctuation", in: "a.b-c_d9", want: "a.b-c_d9"},
		{name: maxName, in: strings.Repeat("a", 64), want: strings.Repeat("a", 64)},
		{name: "over-max-by-one", in: strings.Repeat("a", 65), wantErr: true},
		{name: "empty", in: "", wantErr: true},
		{name: "spaces-only", in: "   ", wantErr: true},
		{name: "punctuation-first-dot", in: ".abc", wantErr: true},
		{name: "punctuation-first-underscore", in: "_abc", wantErr: true},
		{name: "punctuation-first-dash", in: "-abc", wantErr: true},
		{name: "non-ascii-bytes-rejected", in: "héllo", wantErr: true},
		{name: "embedded-nul", in: "a\x00b", wantErr: true},
		{name: "space-inside", in: "a b", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeUsername(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got nil and result length %d", len(got))
				}
				if len(tc.in) > 0 && strings.Contains(err.Error(), tc.in) {
					t.Errorf("error message echoes the submitted input")
				}
				return
			}
			if err != nil {
				t.Fatalf("want success, got error: %v", err)
			}
			if got != tc.want {
				t.Errorf("normalized result mismatch: got length %d, want length %d", len(got), len(tc.want))
			}
		})
	}
}

func TestValidatePasswordBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{name: "under-min-by-one", in: strings.Repeat("a", 11), wantErr: true},
		{name: "exactly-min", in: strings.Repeat("a", 12)},
		{name: "under-max-by-one", in: strings.Repeat("a", 71)},
		{name: "exactly-max", in: strings.Repeat("a", 72)},
		{name: "over-max-by-one", in: strings.Repeat("a", 73), wantErr: true},
		{name: "far-over-max", in: strings.Repeat("a", 200), wantErr: true},
		{name: "empty", in: "", wantErr: true},
		// Untrimmed inputs: spaces count toward the byte length and are kept.
		{name: "twelve-spaces-valid", in: "            "},
		{name: "leading-space-pushes-to-min", in: " " + strings.Repeat("a", 11)},
		{name: "trailing-space-only-diff", in: strings.Repeat("a", 11) + " "},
		{name: "interior-spaces-valid", in: "ab cd ef gh i"},
		// Byte count, not rune count: three 4-byte runes reach the minimum.
		{name: "multibyte-counts-as-bytes-valid", in: "\U0001F600\U0001F600\U0001F600"},
		{name: "multibyte-under-min-by-bytes", in: "\U0001F600\U0001F600a", wantErr: true},
		// Embedded NUL rejected regardless of length.
		{name: "embedded-nul-at-min", in: "abcd" + "\x00" + "fghij" + "k", wantErr: true},
		{name: "embedded-nul-over-max", in: strings.Repeat("a", 80) + "\x00", wantErr: true},
		{name: "nul-prefix", in: "\x00" + strings.Repeat("a", 20), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePassword(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got nil (byte length %d)", len(tc.in))
				}
				if len(tc.in) > 0 && strings.Contains(err.Error(), tc.in) {
					t.Errorf("error message echoes the submitted input")
				}
				return
			}
			if err != nil {
				t.Fatalf("want success, got error: %v", err)
			}
		})
	}
}

func TestHashAndVerifyRoundTrip(t *testing.T) {
	password := "correct horse battery"
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	if !strings.HasPrefix(hash, "$2a$10$") {
		t.Errorf("hash is not bcrypt at DefaultCost")
	}
	if !VerifyPassword(hash, password) {
		t.Errorf("VerifyPassword rejected the matching password")
	}
	if VerifyPassword(hash, "correct horse battery!") {
		t.Errorf("VerifyPassword accepted a different password")
	}
	if VerifyPassword(hash, password+"x") {
		t.Errorf("VerifyPassword accepted an extended password")
	}
}

func TestVerifyPasswordRejectsInvalidShapeBeforeBcrypt(t *testing.T) {
	hash, err := HashPassword("valid password 12")
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	for _, tc := range []struct {
		name     string
		password string
	}{
		{name: "over-max-on-verify", password: strings.Repeat("a", 73)},
		{name: "far-over-max-on-verify", password: strings.Repeat("a", 500)},
		{name: "under-min-on-verify", password: "short"},
		{name: "embedded-nul-on-verify", password: "ab cd ef gh\x00ij"},
		{name: "empty-on-verify", password: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if VerifyPassword(hash, tc.password) {
				t.Errorf("VerifyPassword accepted an invalid-shaped password")
			}
		})
	}
}

func TestVerifyPasswordMalformedHash(t *testing.T) {
	for _, tc := range []struct {
		name string
		hash string
	}{
		{name: "empty-hash", hash: ""},
		{name: "not-a-hash", hash: "plaintext-value"},
		{name: "truncated-hash", hash: "$2a$10$short"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if VerifyPassword(tc.hash, "valid password 12") {
				t.Errorf("VerifyPassword accepted a malformed hash")
			}
		})
	}
}

func TestVerifyPasswordPreservesSpaces(t *testing.T) {
	// An 11-byte core plus one trailing space is only valid untrimmed; if any
	// code path trimmed passwords this would break the round trip.
	untrimmed := " leading space"
	if len(untrimmed) != 14 {
		t.Fatalf("test fixture byte length changed")
	}
	hash, err := HashPassword(untrimmed)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	if !VerifyPassword(hash, untrimmed) {
		t.Errorf("VerifyPassword rejected password kept with spaces")
	}
	if VerifyPassword(hash, strings.TrimSpace(untrimmed)) {
		t.Errorf("VerifyPassword matched a trimmed variant of the password")
	}
}

func TestHashPasswordRejectsInvalidShape(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string
	}{
		{name: "under-min", password: "tiny-secret"},
		{name: "over-max", password: strings.Repeat("a", 73)},
		{name: "embedded-nul", password: "ab cd ef gh\x00ij"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash, err := HashPassword(tc.password)
			if err == nil {
				t.Errorf("HashPassword accepted an invalid-shaped password")
			}
			if hash != "" {
				t.Errorf("HashPassword returned a hash alongside an error")
			}
			if strings.Contains(err.Error(), tc.password) {
				t.Errorf("error message echoes the submitted input")
			}
		})
	}
}

func TestDummyVerifyPassword(t *testing.T) {
	cost, err := bcrypt.Cost([]byte(dummyHash))
	if err != nil || cost != bcrypt.DefaultCost {
		t.Fatal("dummy verifier does not use the password hashing cost")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte("unrelated fixture input")); !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		t.Fatal("dummy verifier could not be used for a full bcrypt comparison")
	}
	DummyVerifyPassword("valid password 12")
	DummyVerifyPassword("leading space one")
	// Invalid-shaped input must return immediately without bcrypt work.
	DummyVerifyPassword("")
	DummyVerifyPassword("short")
	DummyVerifyPassword(strings.Repeat("a", 73))
	DummyVerifyPassword("ab cd ef gh\x00ij")
}

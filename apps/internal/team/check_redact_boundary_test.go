package team

import (
	"strings"
	"testing"
)

// The archive boundary replaces a configured credential value everywhere it
// appears, as a raw substring: a real credential embedded inside a longer
// word is still the credential leaking, so the exact-value rule must not
// depend on token boundaries. Prose protection is achieved at the source
// instead — the e2e strong-kill chain's child control variable uses the
// dedicated non-credential name E2E_CHILD, so its control value "recover"
// never enters the credential table and the recovery prose "recovered ..."
// is not a credential-adjacent scenario at all.
func TestScrubReplacesRealCredentialAnywhere(t *testing.T) {
	t.Setenv("CV_E2E_TOKEN", "recover")
	scrub := scrubTextWith(archiveSecretsFor("", ""))
	if got := scrub("2 native session file(s) were recovered from the private CLI state directory"); got != "2 native session file(s) were [redacted]ed from the private CLI state directory" {
		t.Fatalf("a real credential value embedded in a longer word must still be replaced: %q", got)
	}
	if got := scrub("value recover end"); got != "value [redacted] end" {
		t.Fatalf("a standalone real credential value must be replaced: %q", got)
	}
}

// With the control value renamed out of the credential namespace, the same
// recovery prose travels unchanged: the E2E_CHILD value is not a credential
// and must not be added to the exact-secret table.
func TestScrubKeepsProseForNonCredentialControlValue(t *testing.T) {
	t.Setenv("E2E_CHILD", "recover")
	scrub := scrubTextWith(archiveSecretsFor("", ""))
	const gap = "2 native session file(s) were recovered from the private CLI state directory"
	if got := scrub(gap); got != gap {
		t.Fatalf("a non-credential control value must not be scrubbed: %q", got)
	}
	// A claim-shaped key embedded mid-word is still replaced like any exact
	// credential value.
	scrub2 := scrubTextWith(archiveSecretsFor("", "abab0123"))
	if got := scrub2("the recovered abab0123xyz fragment"); got != "the recovered [claim]xyz fragment" {
		t.Fatalf("a claim key embedded in a longer word must still be replaced: %q", got)
	}
	if got := scrub2("claim abab0123 kept"); got != "claim [claim] kept" {
		t.Fatalf("the standalone key must be replaced: %q", got)
	}
}

// The streaming exact redactor follows the same exact-substring rule as the
// in-memory scrubber: a real credential value is replaced wherever it
// appears, whole or split across any Write boundary.
func TestExactStreamReplacesCredentialAnywhere(t *testing.T) {
	run := func(chunks ...string) string {
		var out strings.Builder
		r := newCheckExactRedactor([]checkSecret{{old: []byte("recover"), repl: []byte("[redacted]")}}, func(b []byte) { out.Write(b) })
		for _, c := range chunks {
			r.Write([]byte(c))
		}
		r.Flush()
		return out.String()
	}
	if got := run("were recovered"); got != "were [redacted]ed" {
		t.Fatalf("a credential embedded in a longer word must be replaced in one chunk: %q", got)
	}
	if got := run("were recov", "ered"); got != "were [redacted]ed" {
		t.Fatalf("a credential split at its own start must be replaced: %q", got)
	}
	if got := run("were recover", "ed"); got != "were [redacted]ed" {
		t.Fatalf("a credential split at its own end must be replaced: %q", got)
	}
	if got := run("key recover", " end"); got != "key [redacted] end" {
		t.Fatalf("a standalone value split mid-value must be replaced: %q", got)
	}
	if got := run("key rec", "over end"); got != "key [redacted] end" {
		t.Fatalf("a standalone value split at its end must be replaced: %q", got)
	}
}

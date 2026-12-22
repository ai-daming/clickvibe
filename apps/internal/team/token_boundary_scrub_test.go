package team

import (
	"strings"
	"testing"
)

// The archive boundary replaces a configured credential value only as its
// own token. A bare substring replace corrupts ordinary facts: a runner
// environment value that is a plain word ("recover" in CV_E2E_CHILD) is a
// substring of ordinary recovery prose ("recovered"), and the #642 strong
// kill chain regression showed the honest recovery gap coming out as
// "[redacted]ed". The value as a standalone token is still replaced, in
// text and in the streaming fragments, across any split.
func TestScrubKeepsProseContainingCredentialShapedValue(t *testing.T) {
	t.Setenv("CV_E2E_CHILD", "recover")
	scrub := scrubTextWith(archiveSecretsFor("", ""))
	const gap = "2 native session file(s) were recovered from the private CLI state directory"
	if got := scrub(gap); got != gap {
		t.Fatalf("ordinary recovery prose must survive the boundary: %q", got)
	}
	if got := scrub("env CV_E2E_CHILD=recover end"); got != "env CV_E2E_CHILD=[redacted] end" {
		t.Fatalf("the standalone value must still be replaced: %q", got)
	}
	// A claim-shaped key embedded mid-word is not replaced; standalone it is.
	scrub2 := scrubTextWith(archiveSecretsFor("", "abab0123"))
	const prose = "the recovered abab0123xyz fragment"
	if got := scrub2(prose); got != prose {
		t.Fatalf("a key embedded in a longer word must not mangle prose: %q", got)
	}
	if got := scrub2("claim abab0123 kept"); got != "claim [claim] kept" {
		t.Fatalf("the standalone key must still be replaced: %q", got)
	}
}

// The streaming exact redactor follows the same token-boundary rule as the
// in-memory scrubber: prose survives whether the value arrives whole or
// split, and a standalone value is replaced across any split.
func TestExactStreamTokenBoundary(t *testing.T) {
	run := func(chunks ...string) string {
		var out strings.Builder
		r := newCheckExactRedactor([]checkSecret{{old: []byte("recover"), repl: []byte("[redacted]")}}, func(b []byte) { out.Write(b) })
		for _, c := range chunks {
			r.Write([]byte(c))
		}
		r.Flush()
		return out.String()
	}
	if got := run("were recovered"); got != "were recovered" {
		t.Fatalf("prose through one chunk must survive: %q", got)
	}
	if got := run("were recov", "ered"); got != "were recovered" {
		t.Fatalf("prose split at the value's own start must survive: %q", got)
	}
	if got := run("were recover", "ed"); got != "were recovered" {
		t.Fatalf("a boundary-undecided match must wait for the next byte: %q", got)
	}
	if got := run("key recover", " end"); got != "key [redacted] end" {
		t.Fatalf("a standalone value split mid-value must be replaced: %q", got)
	}
	if got := run("key rec", "over end"); got != "key [redacted] end" {
		t.Fatalf("a standalone value split at the value's end must be replaced: %q", got)
	}
}

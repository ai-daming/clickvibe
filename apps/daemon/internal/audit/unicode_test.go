package audit

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// unicodeReply is the private transcript shape reproduced by the issue-224
// review: strings.Fields normalizes its NBSP gap to one plain space while
// building the pattern, but the rendered text keeps the NBSP, so an ASCII
// \s matcher let the verbatim reply reach the public POST body.
const unicodeReply = "rotate the\u00a0deploy key tonight"

// TestRedactionSeparatorMatchesStringsFieldsWhitespace pins redactionSep to
// exactly the separator set the pattern normalization relies on: the runes
// unicode.IsSpace reports — the same set strings.Fields folds into single
// spaces. Anything less reopens the NBSP leak; anything more over-matches.
func TestRedactionSeparatorMatchesStringsFieldsWhitespace(t *testing.T) {
	sep := regexp.MustCompile(`\A` + redactionSep + `\z`)
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue // surrogate halves cannot appear in Go strings
		}
		s := string(r)
		if got, want := sep.MatchString(s), unicode.IsSpace(r); got != want {
			t.Fatalf("redactionSep match for U+%04X = %v, want unicode.IsSpace = %v", r, got, want)
		}
		if unicode.IsSpace(r) && len(strings.Fields("a"+s+"b")) != 2 {
			t.Fatalf("U+%04X is unicode.IsSpace but strings.Fields does not split on it", r)
		}
	}
}

// TestQuoteRedactsUnicodeWhitespaceVariants renders the private reply back
// through the full quote pipeline in every formatting a quoting reviewer or
// the control stripper can produce: exact NBSP formatting, other Unicode
// whitespace, and gaps erased entirely by stripControls.
func TestQuoteRedactsUnicodeWhitespaceVariants(t *testing.T) {
	r := newRedactor(unicodeReply, nil)
	variants := []string{
		unicodeReply, // exact literal formatting
		"rotate the\u00a0deploy\u00a0key tonight", // NBSP at the other gaps
		"rotate\u3000the deploy key tonight",      // ideographic space
		"rotate\u2009the\u202fdeploy key tonight", // thin / narrow no-break spaces
		"rotate\u2028the deploy key tonight",      // line separator
		"rotate\u2029the\u1680deploy key tonight", // paragraph separator, ogham space
		"rotate\tthe  deploy\t\tkey tonight",      // tabs and repeated spaces
		"rotate\r\nthe deploy key tonight",        // CRLF folded before matching
		"rotate the\vdeploy key tonight",          // \v erased by stripControls: gap vanishes
		"rotate the\u0085deploy key tonight",      // NEL erased too (raw invalid bytes surface as U+FFFD, kept by stripControls)
		"rotatethedeploykeytonight",               // every gap erased at once
	}
	for _, in := range variants {
		got := quote(r, "quoted: "+in+" end", 200)
		for _, banned := range []string{"rotate", "deploy", "tonight"} {
			if strings.Contains(got, banned) {
				t.Fatalf("quote(%q) = %q, leaked %q", in, got, banned)
			}
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("quote(%q) = %q, want redaction placeholder", in, got)
		}
	}
	// Short values stay token-anchored: the NBSP form redacts, an embedded
	// word-internal run still does not.
	short := newRedactor("ok\u00a0go", nil)
	if got := quote(short, "x ok\u00a0go y", 100); got != "x [REDACTED] y" {
		t.Fatalf("short NBSP reply not redacted at token boundary: %q", got)
	}
	if got := quote(short, "look\u00a0goes on", 100); got != "look\u00a0goes on" {
		t.Fatalf("short pattern matched inside a word: %q", got)
	}
}

// TestQuoteRedactsErasedControls covers the control half of normalization:
// non-whitespace controls are dropped from the pattern because stripControls
// erases them from the text it must match, so the glued canonical form still
// redacts.
func TestQuoteRedactsErasedControls(t *testing.T) {
	r := newRedactor("val\x07ue remains hidden now", nil)
	for _, in := range []string{
		"value remains hidden now",       // canonical form after control stripping
		"val\x07ue remains hidden now",   // raw form: controls erased before matching
		"value\x1bremains\x7fhidden now", // every internal control erased
	} {
		got := quote(r, in, 100)
		if strings.Contains(got, "hidden") {
			t.Fatalf("quote(%q) = %q, leaked private text", in, got)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("quote(%q) = %q, want redaction placeholder", in, got)
		}
	}
}

// TestReviewPostBodyRedactsUnicodeReplyHeadlineAndDetails exercises the
// public surface: the actual Publisher POST body must not carry the private
// reply in the headline, the details fold, or any re-formatted variant —
// while public text, including Unicode spacing and repo-relative paths, is
// rendered without unnecessary normalization.
func TestReviewPostBodyRedactsUnicodeReplyHeadlineAndDetails(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = unicodeReply
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	p.Review(ctx, testRepoConfig(false), task, 1, 900,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{
			Decision:      review.Approve,
			DecisionBrief: "Reviewer quoted: " + unicodeReply, // headline path
			Summary:       "Full transcript: " + unicodeReply, // details fold path
			Findings: []string{
				"retold with tabs: rotate the\tdeploy\tkey\ttonight",
				"retold with wide gaps: rotate\u3000the\u2003deploy key tonight",
				"public note: see docs/design/daemon.md",
				"public spacing survives: wide\u3000gap stays",
			},
		})
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	for _, banned := range []string{unicodeReply, "rotate", "deploy", "tonight"} {
		if strings.Contains(body, banned) {
			t.Fatalf("public POST body leaked private reply fragment %q:\n%s", banned, body)
		}
	}
	if strings.ContainsRune(body, '\u00a0') {
		t.Fatalf("public POST body carries the NBSP-separated reply:\n%s", body)
	}
	for _, want := range []string{
		"Decision: APPROVE (round 1)",
		"PR: https://github.com/example/project/pull/7",
		"Reviewer quoted: [REDACTED]",  // headline redacted
		"Full transcript: [REDACTED]",  // details redacted
		"retold with tabs: [REDACTED]", // tab re-formatted variant redacted
		"retold with wide gaps: [REDACTED]",
		"public note: see docs/design/daemon.md",
		"public spacing survives: wide\u3000gap stays",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(lastLine(body), MarkerPrefix) || !strings.Contains(lastLine(body), "kind=review") {
		t.Fatalf("marker must stay the last line: %q", lastLine(body))
	}
}

// TestPublishFailureLogRedactsUnicodeReply checks the failure path: the
// GitHub error text echoes the private reply with NBSP formatting, and the
// one warning line must redact it while keeping the actionable cause — and
// the failed write must never be retried.
func TestPublishFailureLogRedactsUnicodeReply(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = unicodeReply
		return nil
	})
	gh := &recordingGitHub{err: errors.New("post rejected: " + unicodeReply + " (status 502)")}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	p.Review(ctx, testRepoConfig(false), task, 1, 901,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{Decision: review.Wait})
	if gh.tries() != 1 || gh.posts() != 0 {
		t.Fatalf("tries = %d, posts = %d, want exactly one attempt and no post", gh.tries(), gh.posts())
	}
	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want one line", lines)
	}
	line := lines[0]
	for _, banned := range []string{"rotate", "deploy", "tonight", "\u00a0"} {
		if strings.Contains(line, banned) {
			t.Fatalf("failure log leaked private reply %q: %q", banned, line)
		}
	}
	if !strings.Contains(line, "[REDACTED]") || !strings.Contains(line, "status 502") {
		t.Fatalf("warning must keep the redacted underlying cause: %q", line)
	}
}

// TestOversizedUnicodeReplyFailsClosed keeps the bounded-behavior contract
// for Unicode transcripts: once an NBSP-separated reply exceeds the pattern
// length cap it cannot be covered, and dynamic text must fail closed to the
// withheld constant instead of risking a leaked excerpt.
func TestOversizedUnicodeReplyFailsClosed(t *testing.T) {
	big := "hush " + strings.Repeat("word\u00a0", 600) // exceeds maxVerbatimChars
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = big
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	p.Review(ctx, testRepoConfig(false), task, 1, 902,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{Decision: review.Wait, Summary: "echoed: hush word\u00a0word end"})
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	if strings.Contains(body, "hush") {
		t.Fatalf("oversized unicode transcript leaked:\n%s", body)
	}
	if !strings.Contains(body, withheldText) {
		t.Fatalf("oversized transcript must fail closed:\n%s", body)
	}
}

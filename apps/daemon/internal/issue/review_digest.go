package issue

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// issueReviewDigestSalt versions the fingerprint so a canonicalization
// change can never collide with a digest frozen under an older scheme.
const issueReviewDigestSalt = "clickvibe/issue-review-digest/v1\x00"

// issueACHeadingRe recognizes a valid atx heading (one to six "#" markers
// followed by whitespace) whose text mentions Acceptance Criteria in either
// language, at any Markdown heading level.
var issueACHeadingRe = regexp.MustCompile(`(?im)^#{1,6}[ \t][^\n]*(?:acceptance\s+criteria|验收标准)`)

// issueAtxHeadingRe recognizes any valid atx heading line that can close an
// Acceptance Criteria section.
var issueAtxHeadingRe = regexp.MustCompile(`^#{1,6}[ \t]`)

// issueCheckboxRe matches a task-list checkbox marker, keeping the list
// punctuation and brackets so only the status character is rewritten.
var issueCheckboxRe = regexp.MustCompile(`(?im)^(\s*(?:[-*+]|\d+[.)])\s+\[)[xX ](\])`)

// ReviewDigest binds a reviewer verdict to the exact Issue contract
// snapshot. Line endings are canonicalized to LF and the edges are trimmed;
// when a recognizable Acceptance Criteria heading exists, checkbox statuses
// inside that section are normalized ([x]/[X]/[ ] all collapse to [ ]) so a
// pure status tick does not invalidate an otherwise unchanged contract.
// Bodies without a recognizable heading are hashed exactly (post
// canonicalization) — the conservative default. A version salt prefixes the
// hashed input so the fingerprint is deterministic and scheme-versioned.
func ReviewDigest(body string) string {
	canonical := strings.ReplaceAll(body, "\r\n", "\n")
	canonical = strings.ReplaceAll(canonical, "\r", "\n")
	canonical = strings.TrimSpace(canonical)
	sum := sha256.Sum256([]byte(issueReviewDigestSalt + normalizeACCheckboxes(canonical)))
	return hex.EncodeToString(sum[:])
}

// normalizeACCheckboxes collapses checkbox statuses to "[ ]" inside the
// section introduced by a recognizable Acceptance Criteria heading, bounded
// by the next valid atx heading of the same or higher level. Only the status
// character inside a matched checkbox is rewritten; substantive text is
// preserved. Without such a heading the body is returned unchanged.
func normalizeACCheckboxes(body string) string {
	loc := issueACHeadingRe.FindStringIndex(body)
	if loc == nil {
		return body
	}
	level := headingLevel(body[loc[0]:loc[1]])
	lines := strings.SplitAfter(body, "\n")
	start := strings.Count(body[:loc[1]], "\n") + 1
	for i := start; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\n")
		trimmed := strings.TrimLeft(line, " \t")
		if issueAtxHeadingRe.MatchString(trimmed) && headingLevel(trimmed) <= level {
			break
		}
		lines[i] = issueCheckboxRe.ReplaceAllString(lines[i], "${1} ${2}")
	}
	return strings.Join(lines, "")
}

// headingLevel counts the leading Markdown heading markers.
func headingLevel(line string) int {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	return i
}

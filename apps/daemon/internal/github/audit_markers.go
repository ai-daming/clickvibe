package github

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// Audit read-back is the prerequisite for the durable audit retry (issue
// #454): the publisher can only replay a lost milestone write after a
// read-only lookup proves the marker absent over a complete read. The
// lookups live in comments.go (milestone comment) and pr_reviews.go (native
// PR review); this file holds the marker evidence they share.
//
// Marker grammar ownership: the canonical audit marker line is produced by
// the audit package's MarkerLine renderer, which imports this package, so
// the grammar cannot move here without an import cycle, and a neutral
// shared package (codehost, merge) would expand another component's scope
// under this prerequisite. The pattern below therefore pins parity with
// audit.MarkerLine — task ids `^[a-zA-Z0-9_.-]{1,64}$`, and the kind//key
// pairs review/review/run=N, reconcile/reconcile/rev=N and
// merged/merge/pr=N:head=(40-hex|unknown) with canonical positive decimals,
// correlated exactly the way MarkerLine validates each kind's key — and
// every rendering shape is exercised against it in audit_markers_test.go.
var auditMarkerRe = regexp.MustCompile(`^` +
	`<!-- clickvibe:audit ` +
	`task=[a-zA-Z0-9_.-]{1,64} ` +
	`kind=(?:review key=review/run=[1-9][0-9]*|reconcile key=reconcile/rev=[1-9][0-9]*|merged key=merge/pr=[1-9][0-9]*:head=(?:[0-9a-f]{40}|unknown)) ` +
	`-->$`)

// canonicalAuditMarker accepts only a canonical audit marker line as
// rendered by audit.MarkerLine, with surrounding whitespace tolerated the
// way the publisher's trailing newline is. The pattern is ASCII-literal and
// character-class bounded, so only a single-line, control-free marker can
// match: a non-canonical marker never reaches a lookup read.
func canonicalAuditMarker(marker string) (canonical string, ok bool) {
	canonical = strings.TrimSpace(marker)
	return canonical, auditMarkerRe.MatchString(canonical)
}

// bodyHasAuditMarkerLine reports whether body carries the marker as one
// exact standalone line, wherever it sits. Matching is the whole trimmed
// line against the whole marker — no substring, prefix or tokenized search
// can ground a hit, and a marker embedded inside a longer line never
// matches. Scanning every line keeps proven absence strict: a marker kept
// anywhere in a comment still counts as present, so absence can never be
// claimed for a milestone comment that still carries the marker.
func bodyHasAuditMarkerLine(body, marker string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// verifyAuditMarkerOwnership resolves the repository publishing identity
// through the existing phase-local actor mechanism (Client.Actor over the
// same gh identity the publisher writes with) and fails closed unless the
// marker match was authored by that identity. The audit marker grammar is
// derivable by any reader of the issue, so a copied marker must never ground
// audit evidence: only a match published under the daemon's own credentials
// is owned evidence. A foreign or missing author is definitive conflicting
// evidence, while an identity-resolution failure stays a typed waitable read
// failure and never becomes absence.
func (c *Client) verifyAuditMarkerOwnership(ctx context.Context, repo config.Repo, phase, author string) error {
	actor, err := c.Actor(ctx, repo)
	if err != nil {
		return fmt.Errorf("%s: could not resolve the publishing identity: %w", phase, err)
	}
	if author == "" || !strings.EqualFold(author, actor) {
		return definitiveAuditEvidence(fmt.Errorf("%s: audit marker match was not authored by the publishing identity", phase))
	}
	return nil
}

// definitiveAuditEvidence marks an error as definitive conflicting or
// malformed read-back evidence. The common handoff for every audit lookup
// failure is gitexec.FailureClassOf: network read failures carry the CLI
// evidence class through the typed *commandError (waitable, or needs_human
// when only a repair resumes them), a deadline abort reports waitable, and
// definitive evidence carries FailureDeterministic explicitly — so the
// durable publisher retains its claim and reschedules the read-back for the
// waitable and needs_human classes, and pauses with the phase and the
// bounded redacted cause otherwise, never replaying.
func definitiveAuditEvidence(err error) error {
	return gitexec.WithFailureClass(err, gitexec.FailureDeterministic)
}

package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// The metadata delivery text contract (issue #420): the Lead interprets a
// human authorization against the exact snapshot its context delivered, but
// the model may redact credential-like userinfo (production evidence:
// http://user:secret@… becomes http://[REDACTED]@…) in its proposed
// expected/desired strings. Delivery must never compare those lossy strings
// against the raw authoritative text, must never write a redacted placeholder
// back, and must never mistake a credential-only concurrent edit for "no
// change". The primitives here give delivery one exact interpretation:
//
//   - leadBaselineProof: an opaque exact baseline proof derived from the same
//     identity-checked snapshot shown to the Lead in an existing eligible
//     context read (initial Issue snapshot, human reply refresh, PR title
//     read). It is a salted SHA-256 over the source identity and the
//     delivery-normalized text, so it carries no content and cannot be
//     replayed across fields or sources.
//   - resolveLeadDeliveryText: the single authoritative interpretation of a
//     journaled row against the delivery read. Exact matches stay exact; a
//     proof-verified baseline allows anchored restoration of the redacted
//     spans from the authoritative text alone; everything else fails closed.
//
// No remote I/O happens here: the proof is captured only where the daemon
// already read the field for the Lead context, and delivery only re-derives
// proofs from its own identity-checked read.

// leadRedactionPlaceholder mirrors the fixed substitution github's
// credential sweep applies (see ApplyCredentialSpans). A test pins the
// literal so a marker change cannot silently break the restoration anchor.
const leadRedactionPlaceholder = "[REDACTED]"

// leadBaselineProofSalt versions the proof so a canonicalization change
// invalidates older proofs instead of silently reinterpreting them.
const leadBaselineProofSalt = "clickvibe/lead-edit-baseline/v1\x00"

// leadAnchorWindowBytes bounds how much literal context on each side of a
// placeholder anchors it to a source span. Larger windows tolerate fewer
// adjacent edits; smaller windows collide more easily. The value only has to
// exceed realistic localized edit spans while staying far below body size.
const leadAnchorWindowBytes = 64

// errLeadMetadataAmbiguous marks a journaled plan that can only be matched
// against the remote text after a lossy credential redaction, so its exact
// content cannot be proven. Such a plan is safely rejected for a fresh
// proposal against the current remote text; nothing is written.
var errLeadMetadataAmbiguous = errors.New("journaled plan cannot be verified exactly against the authoritative text")

// leadDeliveryNormalize mirrors deliveredBodyMatches: CRLF folding and
// edge-space trimming define the space in which delivery compares text.
func leadDeliveryNormalize(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}

// leadBaselineProof derives the opaque exact baseline proof for one metadata
// field from the identity-checked snapshot text: a salted SHA-256 over the
// source identity and the delivery-normalized text, so the proof binds the
// exact field content the Lead context delivered and cannot be replayed
// across fields or sources.
func leadBaselineProof(repoName string, number int, field, text string) string {
	sum := sha256.New()
	sum.Write([]byte(leadBaselineProofSalt))
	sum.Write([]byte(field + "\x00" + repoName + "\x00" + strconv.Itoa(number) + "\x00"))
	sum.Write([]byte(leadDeliveryNormalize(text)))
	return hex.EncodeToString(sum.Sum(nil))
}

// leadRowBaselineProofMatches reports whether the authoritative read equals
// the exact snapshot the row's recorded proof was derived from. A
// credential-only concurrent edit produces a different proof and therefore
// stays a genuine conflict.
func leadRowBaselineProofMatches(actualN string, row store.LeadGitHubEditRow, repoName string, task *store.Task) bool {
	if row.BaselineProof == "" {
		return false
	}
	switch row.Field {
	case store.LeadEditIssueBody:
		return leadBaselineProof(repoName, task.IssueNumber, row.Field, actualN) == row.BaselineProof
	case store.LeadEditPRTitle:
		return leadBaselineProof(repoName, task.PRNumber, row.Field, actualN) == row.BaselineProof
	default:
		return false
	}
}

// leadSnapshotProofs remembers, per task, the latest opaque baseline proofs
// published by eligible Lead context reads in this process. Acceptance
// corroborates a cited proof against the latest delivered one; a daemon
// restart clears the memory, and a proof cited from an earlier process is
// carried as-is into the durable decision record, where delivery re-derives
// it from the identity-checked authoritative read and fails closed on any
// mismatch. Entries hold only the latest proof per field, so growth is
// bounded by the tasks living in the process.
var leadSnapshotProofs = struct {
	sync.Mutex
	byTask map[string]map[string]string
}{byTask: map[string]map[string]string{}}

func publishLeadSnapshotProof(taskID, field, proof string) {
	if taskID == "" || field == "" || proof == "" {
		return
	}
	leadSnapshotProofs.Lock()
	defer leadSnapshotProofs.Unlock()
	byField := leadSnapshotProofs.byTask[taskID]
	if byField == nil {
		byField = map[string]string{}
		leadSnapshotProofs.byTask[taskID] = byField
	}
	byField[field] = proof
}

func latestLeadSnapshotProof(taskID, field string) string {
	leadSnapshotProofs.Lock()
	defer leadSnapshotProofs.Unlock()
	return leadSnapshotProofs.byTask[taskID][field]
}

func clearLeadSnapshotProofs(taskID string) {
	leadSnapshotProofs.Lock()
	defer leadSnapshotProofs.Unlock()
	delete(leadSnapshotProofs.byTask, taskID)
}

// leadSnapshotProofContext renders the private prompt line that publishes
// opaque snapshot proofs next to the read-back text, and records them for
// acceptance-time corroboration.
func leadSnapshotProofContext(taskID, field, repoName string, number int, text string) string {
	proof := leadBaselineProof(repoName, number, field, text)
	publishLeadSnapshotProof(taskID, field, proof)
	return fmt.Sprintf("GitHub snapshot proof for this %s text (opaque baseline id, cite as \"baseline\" in github_edits when your expected quotes this snapshot): %s.",
		field, proof)
}

// leadMergedCredentialSpans returns the union of credential-shaped value
// spans on the exact text, merged exactly like github.ApplyCredentialSpans
// consumes them, so spans and redacted text always correspond one to one.
func leadMergedCredentialSpans(text string) []github.CredentialSpan {
	raw := github.CredentialSpans(text, false)
	if len(raw) == 0 {
		return nil
	}
	sortSpans := make([]github.CredentialSpan, len(raw))
	copy(sortSpans, raw)
	for i := 1; i < len(sortSpans); i++ {
		for j := i; j > 0 && (sortSpans[j].Start < sortSpans[j-1].Start ||
			(sortSpans[j].Start == sortSpans[j-1].Start && sortSpans[j].End > sortSpans[j-1].End)); j-- {
			sortSpans[j], sortSpans[j-1] = sortSpans[j-1], sortSpans[j]
		}
	}
	merged := make([]github.CredentialSpan, 0, len(sortSpans))
	cur := sortSpans[0]
	for _, next := range sortSpans[1:] {
		if next.Start < cur.End {
			if next.End > cur.End {
				cur.End = next.End
			}
			continue
		}
		merged = append(merged, cur)
		cur = next
	}
	return append(merged, cur)
}

// leadRedactedText applies the canonical daemon credential redaction to the
// delivery-normalized text: every merged span becomes one placeholder, so
// the placeholder occurrences of the result map positionally onto spans.
func leadRedactedText(actualN string) string {
	return github.ApplyCredentialSpans(actualN, leadMergedCredentialSpans(actualN))
}

// leadPayloadIntroducesCredentials reports whether the exact payload carries
// recognized credential material that the authoritative field text does not
// already contain. Restored spans come from that text alone; a span outside
// it is newly introduced material (echoed private replies, model-generated
// secrets) and must never reach a remote write.
func leadPayloadIntroducesCredentials(actualN, payloadN string) bool {
	for _, span := range leadMergedCredentialSpans(payloadN) {
		if !strings.Contains(actualN, payloadN[span.Start:span.End]) {
			return true
		}
	}
	return false
}

// resolveLeadDeliveryText maps one journaled field onto the identity-checked
// authoritative remote read and returns the exact write payload. Exact
// matches stay exact; a proof-verified baseline allows anchored restoration
// of redacted spans from the authoritative text alone; lossy-only matches
// without a proof, relocated or unanchorable markers, and newly introduced
// credential material all fail closed with an error that wraps both
// errLeadMetadataConflict (for the existing routing) and
// errLeadMetadataAmbiguous (for the specific re-propose diagnosis).
func resolveLeadDeliveryText(actual string, row store.LeadGitHubEditRow, repoName string, task *store.Task) (string, error) {
	actualN := leadDeliveryNormalize(actual)
	payload, err := resolveLeadDeliveryPayload(actualN, row, repoName, task)
	if err != nil {
		return "", err
	}
	payloadN := leadDeliveryNormalize(payload)
	if payloadN == actualN {
		// The remote field already holds the exact intended content.
		return payload, nil
	}
	if leadPayloadIntroducesCredentials(actualN, payloadN) {
		return "", leadMetadataAmbiguousError("the plan introduces credential material that the authoritative field text does not contain")
	}
	return payload, nil
}

func resolveLeadDeliveryPayload(actualN string, row store.LeadGitHubEditRow, repoName string, task *store.Task) (string, error) {
	expectedN := leadDeliveryNormalize(row.Expected)
	desiredN := leadDeliveryNormalize(row.Desired)

	// A durably resolved payload is the exact content bound immediately
	// before the original write. Recovery proves the read-back against that
	// exact content first, so a successful write that already replaced the
	// baseline reconciles as done instead of reporting a conflict.
	if row.ResolvedDesired != "" {
		if leadDeliveryNormalize(row.ResolvedDesired) == actualN {
			return row.ResolvedDesired, nil
		}
		if expectedN == actualN || leadRowBaselineProofMatches(actualN, row, repoName, task) {
			// The recorded baseline still holds, so the resolved payload
			// remains the authorized write for the unchanged field.
			return row.ResolvedDesired, nil
		}
		return "", leadMetadataConflictError("the " + row.Field + " field changed on GitHub after its resolved write was recorded")
	}

	if desiredN == actualN {
		// The exact intended content is already present: nothing to restore.
		return row.Desired, nil
	}
	if expectedN == actualN {
		// Exact comparison against the authoritative text. Without a
		// redaction mapping there is nothing to restore: the payload may
		// only reuse placeholders the authoritative text itself carries.
		if strings.Count(desiredN, leadRedactionPlaceholder) > strings.Count(actualN, leadRedactionPlaceholder) {
			return "", leadMetadataAmbiguousError(
				"the desired text carries placeholder markers that the exact baseline does not explain")
		}
		return row.Desired, nil
	}
	if row.BaselineProof == "" {
		// Legacy row journaled before exact proofs existed. A plan that
		// matches only after redaction cannot distinguish a credential-only
		// concurrent edit from the model's own redaction: safely reject it
		// for a fresh proposal instead of authorizing a lossy comparison.
		if leadRedactedText(actualN) == expectedN {
			return "", leadMetadataAmbiguousError(
				"the plan was journaled without an exact baseline proof and only matches the remote text after credential redaction; propose it again from the current remote text")
		}
		return "", leadMetadataConflictError(row.Field + " changed on GitHub since the recorded Lead authorization")
	}
	if !leadRowBaselineProofMatches(actualN, row, repoName, task) {
		// The proof re-derived from the authoritative read differs from the
		// recorded one: the field moved since the authorization was
		// interpreted, including a credential-value-only edit.
		return "", leadMetadataConflictError(row.Field + " changed on GitHub since the recorded Lead authorization")
	}
	if leadRedactedText(actualN) != expectedN {
		// The proof proves the baseline text, but the plan's expected is
		// neither that text nor its canonical redaction: the plan was
		// interpreted against different content.
		return "", leadMetadataConflictError(row.Field + " changed on GitHub since the recorded Lead authorization")
	}
	return restoreLeadDesiredText(actualN, desiredN, row.Field)
}

// restoreLeadDesiredText rebuilds the exact desired payload against the
// authoritative baseline: the caller has already proven expectedN to be the
// canonical redaction of actualN, so every placeholder there corresponds to
// one merged credential span of the authoritative text. Each placeholder in
// the desired text must anchor unambiguously — through its surrounding
// literal context — to exactly one such span; relocated markers, literal
// collisions and ambiguous anchors refuse the plan. A candidate anchor
// agrees when the shorter of the two adjacent literal windows (desired vs
// baseline, each clipped to leadAnchorWindowBytes) is a suffix of the
// preceding and a prefix of the following literal run, so edits that append
// or prepend inside a run still anchor while edits that rewrite the window
// do not.
func restoreLeadDesiredText(actualN, desiredN, field string) (string, error) {
	spans := leadMergedCredentialSpans(actualN)
	redactedN := github.ApplyCredentialSpans(actualN, spans)
	markerLen := len(leadRedactionPlaceholder)
	type anchor struct {
		pos   int // placeholder start inside redactedN
		value string
	}
	anchors := make([]anchor, len(spans))
	delta := 0
	for i, span := range spans {
		// Each earlier span became one marker, shifting every later span's
		// placeholder position by markerLen minus the span's own length.
		anchors[i] = anchor{pos: span.Start + delta, value: actualN[span.Start:span.End]}
		delta += markerLen - (span.End - span.Start)
	}
	literalBefore := func(ai int) string {
		prevEnd := 0
		if ai > 0 {
			prevEnd = anchors[ai-1].pos + markerLen
		}
		return redactedN[prevEnd:anchors[ai].pos]
	}
	literalAfter := func(ai int) string {
		run := redactedN[anchors[ai].pos+markerLen:]
		if len(run) > leadAnchorWindowBytes {
			run = run[:leadAnchorWindowBytes]
		}
		return run
	}
	agrees := func(ai int, before, after string) bool {
		base := literalBefore(ai)
		if len(before) <= len(base) {
			if !strings.HasSuffix(base, before) {
				return false
			}
		} else if !strings.HasSuffix(before, base) {
			return false
		}
		base = literalAfter(ai)
		if len(after) <= len(base) {
			return strings.HasPrefix(base, after)
		}
		return strings.HasPrefix(after, base)
	}

	markers := leadMarkerOccurrences(desiredN, leadRedactionPlaceholder)
	if len(markers) == 0 {
		return "", leadMetadataAmbiguousError(
			"the desired text drops every redacted example marker, so the unchanged source examples cannot be preserved")
	}
	values := make([]string, len(markers))
	lastAnchor := -1
	for mi := range markers {
		before := leadLiteralWindowBefore(desiredN, markers, mi)
		after := leadLiteralWindowAfter(desiredN, markers, mi)
		value := ""
		matched := false
		for ai := lastAnchor + 1; ai < len(anchors); ai++ {
			if !agrees(ai, before, after) {
				continue
			}
			if matched && value != anchors[ai].value {
				return "", leadMetadataAmbiguousError(
					"the placeholder anchors ambiguously to different credential values in the authoritative text")
			}
			if !matched {
				value, matched = anchors[ai].value, true
				lastAnchor = ai
			}
		}
		if !matched {
			return "", leadMetadataAmbiguousError(
				"a placeholder marker could not be anchored to an unchanged redacted span of the authoritative text")
		}
		values[mi] = value
	}

	var b strings.Builder
	cursor := 0
	for mi, q := range markers {
		b.WriteString(desiredN[cursor:q])
		b.WriteString(values[mi])
		cursor = q + markerLen
	}
	b.WriteString(desiredN[cursor:])
	return b.String(), nil
}

// leadMarkerOccurrences returns the start offsets of every non-overlapping
// occurrence of marker in text, in order.
func leadMarkerOccurrences(text, marker string) []int {
	var at []int
	for from := 0; ; {
		i := strings.Index(text[from:], marker)
		if i < 0 {
			return at
		}
		q := from + i
		at = append(at, q)
		from = q + len(marker)
	}
}

// leadLiteralWindowBefore returns up to leadAnchorWindowBytes of desired
// text immediately before markers[mi], clipped so it never crosses the
// previous marker.
func leadLiteralWindowBefore(text string, markers []int, mi int) string {
	start := markers[mi]
	if mi > 0 {
		if prev := markers[mi-1] + len(leadRedactionPlaceholder); prev > start-leadAnchorWindowBytes {
			start = prev
		} else {
			start = start - leadAnchorWindowBytes
		}
	} else {
		start -= leadAnchorWindowBytes
		if start < 0 {
			start = 0
		}
	}
	return text[start:markers[mi]]
}

// leadLiteralWindowAfter returns up to leadAnchorWindowBytes of desired text
// immediately after markers[mi], clipped so it never crosses the next
// marker.
func leadLiteralWindowAfter(text string, markers []int, mi int) string {
	from := markers[mi] + len(leadRedactionPlaceholder)
	end := from + leadAnchorWindowBytes
	if mi+1 < len(markers) && markers[mi+1] < end {
		end = markers[mi+1]
	}
	if end > len(text) {
		end = len(text)
	}
	return text[from:end]
}

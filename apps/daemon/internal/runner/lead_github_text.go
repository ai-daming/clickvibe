package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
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
//     replayed across fields or sources. The authoritative context for a
//     citation is the proof set published by THIS process's eligible reads;
//     nothing on record from an earlier process can corroborate a citation.
//   - resolveLeadDeliveryText: the single authoritative interpretation of a
//     journaled row against the delivery read. Every write path — fresh,
//     replayed or recovery — re-derives the proof from the identity-checked
//     read first; a proof-backed plan whose field moved since the
//     authorization conflicts with zero writes even when the moved text
//     happens to equal the submitted expected or desired. A proof-verified
//     baseline allows anchored restoration of the redacted spans from the
//     authoritative text alone; everything else fails closed.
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
// title credential occurrence anchors it to a source occurrence. The value
// only has to exceed realistic localized edit spans while staying far below
// the field size.
const leadAnchorWindowBytes = 64

// errLeadMetadataAmbiguous marks a journaled plan that can only be matched
// against the remote text after a lossy credential redaction, or whose text
// cannot be proven to preserve the authoritative source: relocated or
// unanchorable placeholders, dropped examples, copied or duplicated
// credential occurrences, and unprovable payloads are all rejected for a
// fresh proposal; nothing is written.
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

// leadResolvedTargetDigest digests the delivery-normalized resolved write
// target: the durable journal holds this digest instead of a cleartext copy
// of restored credential-like spans, and the read-back proves the landed
// write by digest comparison alone.
func leadResolvedTargetDigest(resolvedN string) string {
	sum := sha256.Sum256([]byte(leadBaselineProofSalt + "resolved-target\x00" + resolvedN))
	return hex.EncodeToString(sum[:])
}

// leadSnapshotProofs remembers, per task, the latest opaque baseline proofs
// published by THIS process's eligible Lead context reads. That in-process
// set is the authoritative context for a citation: acceptance corroborates
// every cited proof against it, and nothing delivered by an earlier process
// can vouch for a citation. A restart therefore fails a stale citation
// closed; the Lead re-proposes on a turn whose context read re-publishes a
// fresh proof. Entries hold only the latest proof per field, so growth is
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
// delivery-normalized text: every merged span becomes one placeholder.
func leadRedactedText(actualN string) string {
	return github.ApplyCredentialSpans(actualN, leadMergedCredentialSpans(actualN))
}

// leadCredentialValueCounts counts recognized credential value occurrences
// on the exact text.
func leadCredentialValueCounts(text string) map[string]int {
	counts := map[string]int{}
	for _, span := range leadMergedCredentialSpans(text) {
		counts[text[span.Start:span.End]]++
	}
	return counts
}

// leadLineCounts counts complete lines of the exact text.
func leadLineCounts(text string) map[string]int {
	counts := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		counts[line]++
	}
	return counts
}

// leadContainingLine returns the complete line of text that covers byte q.
func leadContainingLine(text string, q int) string {
	start := strings.LastIndexByte(text[:q], '\n') + 1
	end := strings.IndexByte(text[q:], '\n')
	if end < 0 {
		end = len(text)
	} else {
		end += q
	}
	return text[start:end]
}

// leadCredentialURLPattern matches a complete credential-bearing URL up to
// the first whitespace, so a placeholder or credential occurrence can be
// anchored to its full URL instead of a clipped window (PR titles carry the
// field's whole text in one line, where a line rule would be the field
// itself).
// The class keeps square brackets because a redacted placeholder carries
// them, and stops at whitespace, quotes and common delimiters.
var leadCredentialURLPattern = regexp.MustCompile(`(?:https?|socks5h?)://[^\s"'` + "`" + `<>(){}]+`)

// leadContainingURL returns the complete URL covering byte q, if any.
func leadContainingURL(text string, q int) (string, bool) {
	for _, loc := range leadCredentialURLPattern.FindAllStringIndex(text, -1) {
		if loc[0] <= q && q < loc[1] {
			return text[loc[0]:loc[1]], true
		}
	}
	return "", false
}

// leadPayloadCredentialsProvenanced reports whether every credential
// occurrence in the payload is proven part of unchanged source context.
// On the Issue body each credential-bearing line must appear in the
// authoritative source with at least the same multiplicity — moving an
// occurrence to another line, changing the host or path around a retained
// userinfo, or swapping occurrences all change the line. On a PR title the
// occurrence must sit in a complete URL that the source also carries and
// its surrounding windows must anchor to that source occurrence (append or
// prepend elsewhere tolerated). Beyond that, no known source credential
// value may occur more often than in the source — in a recognized span or
// as plain text.
func leadPayloadCredentialsProvenanced(actualN, payloadN, field string) bool {
	payloadSpans := leadMergedCredentialSpans(payloadN)
	sourceValues := leadCredentialValueCounts(actualN)
	// Value multiplicity covers newly minted values, plain-text propagation
	// of a known source credential outside recognized spans, and duplicates.
	for value, count := range leadCredentialValueCounts(payloadN) {
		if count > sourceValues[value] {
			return false
		}
	}
	for value := range sourceValues {
		if strings.Count(payloadN, value) > strings.Count(actualN, value) {
			return false
		}
	}
	if len(payloadSpans) == 0 {
		return true
	}
	if field == store.LeadEditPRTitle {
		return leadTitleOccurrencesProvenanced(actualN, payloadN, payloadSpans)
	}
	sourceLines := leadLineCounts(actualN)
	payloadLines := leadLineCounts(payloadN)
	for _, span := range payloadSpans {
		line := leadContainingLine(payloadN, span.Start)
		if payloadLines[line] > sourceLines[line] {
			return false
		}
	}
	return true
}

// leadTitleOccurrencesProvenanced anchors every PR title credential
// occurrence to a source occurrence of the same value: the containing URL
// (when the value sits inside one) must exist verbatim in the source and
// the adjacent windows must anchor to that occurrence, tolerating append or
// prepend elsewhere but not a destination change.
func leadTitleOccurrencesProvenanced(actualN, payloadN string, payloadSpans []github.CredentialSpan) bool {
	for _, span := range payloadSpans {
		value := payloadN[span.Start:span.End]
		if unit, ok := leadContainingURL(payloadN, span.Start); ok && !strings.Contains(actualN, unit) {
			return false
		}
		before := leadLiteralWindowBefore(payloadN, []int{span.Start}, 0)
		after := leadLiteralWindowAfter(payloadN, []int{span.Start}, 0)
		// The occurrence must anchor to some source occurrence of the same
		// value: adjacent windows agree (append or prepend tolerated, a
		// destination change is not).
		anchored := false
		for from := 0; !anchored; {
			at := strings.Index(actualN[from:], value)
			if at < 0 {
				return false
			}
			pos := from + at
			from = pos + len(value)
			if suffixPrefixAgrees(before, leadLiteralWindowBefore(actualN, []int{pos}, 0)) &&
				prefixSuffixAgrees(after, leadLiteralWindowAfter(actualN, []int{pos}, 0)) {
				anchored = true
			}
		}
	}
	return true
}

// resolveLeadDeliveryText maps one journaled field onto the identity-checked
// authoritative remote read and returns the exact write payload. Exact
// matches stay exact; a proof-verified baseline allows anchored restoration
// of redacted spans from the authoritative text alone; lossy-only matches
// without a proof, moved fields under a proof-backed plan, relocated or
// unanchorable markers, and reused credential material all fail closed with
// an error that wraps both errLeadMetadataConflict (for the existing
// routing) and errLeadMetadataAmbiguous (for the re-propose diagnosis).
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
	if !leadPayloadCredentialsProvenanced(actualN, payloadN, row.Field) {
		return "", leadMetadataAmbiguousError(
			"the plan moves, copies or reuses credential material outside its unchanged source context")
	}
	return payload, nil
}

func resolveLeadDeliveryPayload(actualN string, row store.LeadGitHubEditRow, repoName string, task *store.Task) (string, error) {
	expectedN := leadDeliveryNormalize(row.Expected)
	desiredN := leadDeliveryNormalize(row.Desired)

	// A bound uncertain write reconciles against its own recorded target:
	// the digest proves the read-back is this row's landed write, and an
	// explicit recovery replays only a payload reconstructed from a proven
	// baseline whose digest still matches the record — through the same
	// baseline-to-target resolver the fresh path uses. A moved field never
	// reconciles, even during recovery.
	if row.ResolvedTargetDigest != "" {
		if row.Candidate != "" && leadResolvedTargetDigest(actualN) == row.ResolvedTargetDigest {
			return actualN, nil
		}
		if !leadRowBaselineProofMatches(actualN, row, repoName, task) &&
			!(row.BaselineProof == "" && expectedN == actualN) {
			return "", leadMetadataConflictError(
				row.Field + " changed on GitHub since its recorded metadata write")
		}
		var payload string
		if row.BaselineProof != "" {
			restored, err := leadResolveTargetFromBaseline(actualN, expectedN, desiredN, row.Field)
			if err != nil {
				return "", err
			}
			payload = restored
		} else {
			payload = desiredN
		}
		if leadResolvedTargetDigest(leadDeliveryNormalize(payload)) != row.ResolvedTargetDigest {
			return "", leadMetadataConflictError(
				"the recorded " + row.Field + " write target no longer matches the proven baseline")
		}
		return payload, nil
	}

	// A proof-backed plan must re-derive its snapshot proof from the
	// authoritative read before any path — delivered-check, replay or
	// write. An external edit that rebases the field onto the submitted
	// expected or desired text changes the proof and conflicts here.
	if row.BaselineProof != "" && !leadRowBaselineProofMatches(actualN, row, repoName, task) {
		return "", leadMetadataConflictError(
			row.Field + " changed on GitHub since the recorded Lead authorization")
	}
	if desiredN == actualN {
		// The field already holds the exact proposed content: nothing to
		// write (proof-backed plans only reach this point with a matching
		// proof; legacy rows keep their exact behavior).
		return row.Desired, nil
	}
	if expectedN == actualN {
		if row.BaselineProof != "" {
			// The baseline is proven by exact comparison; resolve the target
			// through the shared baseline-to-target contract.
			return leadResolveTargetFromBaseline(actualN, expectedN, desiredN, row.Field)
		}
		// Legacy exact: the proposed text is delivered as authored; markers
		// beyond the ones the source itself carries are refused.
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
		return "", leadMetadataConflictError(
			row.Field + " changed on GitHub since the recorded Lead authorization")
	}
	// The proof matches, so the baseline text is proven; resolve through the
	// shared baseline-to-target contract.
	return leadResolveTargetFromBaseline(actualN, expectedN, desiredN, row.Field)
}

// leadResolveTargetFromBaseline is the single baseline-to-target resolver
// shared by the fresh and the explicit-recovery paths after proof
// verification: an exact echo resolves through the restoration contract
// when the proposal carries placeholders, and otherwise delivers the
// proposed text as authored; a redacted proposal must be the canonical
// redaction of the proven baseline and is restored from it.
func leadResolveTargetFromBaseline(actualN, expectedN, desiredN, field string) (string, error) {
	if expectedN == actualN {
		if len(leadMarkerOccurrences(desiredN, leadRedactionPlaceholder)) > 0 {
			return restoreLeadDesiredText(actualN, desiredN, field)
		}
		return desiredN, nil
	}
	if leadRedactedText(actualN) != expectedN {
		return "", leadMetadataConflictError(
			field + " changed on GitHub since the recorded Lead authorization")
	}
	return restoreLeadDesiredText(actualN, desiredN, field)
}

// leadRedactedMarker is one placeholder occurrence in the redacted baseline
// text: injected placeholders map to a source span value, literal ones are
// the source's own marker text and stay verbatim.
type leadRedactedMarker struct {
	pos      int    // placeholder start inside the redacted baseline
	value    string // replacement for injected placeholders
	injected bool
}

// restoreLeadDesiredText rebuilds the exact desired payload against the
// authoritative baseline: the caller has already proven expectedN to be the
// canonical redaction of actualN. The desired text must quote every redacted
// placeholder exactly once, in order, inside its complete unchanged
// containing unit — the full credential-bearing URL when the placeholder
// sits inside one, otherwise the complete containing line — so no
// destination change outside a clipped window can bypass the anchor;
// relocated, dropped, duplicated or context-rewritten markers refuse the
// plan. Substitution then
// round-trips: the reconstructed payload's credential occurrences must be
// precisely the injected spans.
func restoreLeadDesiredText(actualN, desiredN, field string) (string, error) {
	spans := leadMergedCredentialSpans(actualN)
	markerLen := len(leadRedactionPlaceholder)

	// Build the redacted baseline and its marker sequence in one walk, so
	// injected and literal markers are classified exactly.
	var redacted strings.Builder
	var markers []leadRedactedMarker
	cursor := 0
	for _, span := range spans {
		literal := actualN[cursor:span.Start]
		literalStart := redacted.Len()
		redacted.WriteString(literal)
		for _, at := range leadMarkerOccurrences(literal, leadRedactionPlaceholder) {
			markers = append(markers, leadRedactedMarker{
				pos: literalStart + at, value: leadRedactionPlaceholder, injected: false,
			})
		}
		redacted.WriteString(leadRedactionPlaceholder)
		markers = append(markers, leadRedactedMarker{
			pos: redacted.Len() - markerLen, value: actualN[span.Start:span.End], injected: true,
		})
		cursor = span.End
	}
	tail := actualN[cursor:]
	redacted.WriteString(tail)
	for _, at := range leadMarkerOccurrences(tail, leadRedactionPlaceholder) {
		markers = append(markers, leadRedactedMarker{
			pos: redacted.Len() - len(tail) + at, value: leadRedactionPlaceholder, injected: false,
		})
	}
	redactedN := redacted.String()

	desiredMarkers := leadMarkerOccurrences(desiredN, leadRedactionPlaceholder)
	if len(desiredMarkers) != len(markers) {
		return "", leadMetadataAmbiguousError(
			"the desired text must quote every redacted example marker exactly once, in order")
	}

	// The complete containing unit of each placeholder must remain
	// unchanged between the redacted baseline and the desired text — the
	// complete containing line on an Issue body, the full
	// credential-bearing URL on a PR title (where the containing line is
	// the whole field) — so no destination change outside a clipped window
	// can bypass the anchor. Unit equality pins each desired placeholder to
	// its positional source occurrence, including identical neighborhoods:
	// reordering would change the unit and refuse the plan.
	unitOf := func(text string, q int) string {
		if field == store.LeadEditPRTitle {
			if unit, ok := leadContainingURL(text, q); ok {
				return unit
			}
		}
		return leadContainingLine(text, q)
	}
	for k, q := range desiredMarkers {
		if unitOf(desiredN, q) != unitOf(redactedN, markers[k].pos) {
			return "", leadMetadataAmbiguousError(
				"a placeholder marker no longer sits in its unchanged source URL or line")
		}
	}

	// Substitute positionally: injected markers receive their source span
	// value, literal markers stay verbatim.
	var b strings.Builder
	dCursor := 0
	for k, q := range desiredMarkers {
		b.WriteString(desiredN[dCursor:q])
		if markers[k].injected {
			b.WriteString(markers[k].value)
		} else {
			b.WriteString(leadRedactionPlaceholder)
		}
		dCursor = q + markerLen
	}
	b.WriteString(desiredN[dCursor:])
	payload := b.String()

	// Round trip: the reconstructed payload's credential occurrences must
	// still be precisely the injected source spans, so an edit that turned a
	// placeholder into plaintext or minted a new credential-shaped value
	// cannot slip through.
	payloadN := leadDeliveryNormalize(payload)
	payloadSpans := leadMergedCredentialSpans(payloadN)
	if len(payloadSpans) != len(spans) {
		return "", leadMetadataAmbiguousError(
			"the reconstructed text does not preserve the authoritative credential occurrences")
	}
	for i, span := range spans {
		if payloadN[payloadSpans[i].Start:payloadSpans[i].End] != actualN[span.Start:span.End] {
			return "", leadMetadataAmbiguousError(
				"the reconstructed text does not preserve the authoritative credential occurrences")
		}
	}
	return payload, nil
}

// suffixPrefixAgrees reports whether the shorter of window and run is a
// suffix of the longer, so text prepended elsewhere in the run still
// anchors while a rewritten window does not.
func suffixPrefixAgrees(window, run string) bool {
	if len(window) <= len(run) {
		return strings.HasSuffix(run, window)
	}
	return strings.HasSuffix(window, run)
}

// prefixSuffixAgrees is the forward-direction counterpart of
// suffixPrefixAgrees for the literal run following a placeholder.
func prefixSuffixAgrees(window, run string) bool {
	if len(window) <= len(run) {
		return strings.HasPrefix(run, window)
	}
	return strings.HasPrefix(window, run)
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

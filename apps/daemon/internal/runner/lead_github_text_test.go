package runner

// Unit coverage for the exact-text machinery behind Lead GitHub metadata
// delivery (issue #420): opaque baseline proofs bound to the source
// identity, canonical redaction anchors, and the fail-closed refusals that
// keep relocated markers, literal collisions, and newly introduced
// credential material out of remote writes.

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestMarkerPlaceholderMatchesCanonicalRedaction(t *testing.T) {
	// The restoration anchor depends on github's sweep substituting exactly
	// leadRedactionPlaceholder for every credential span.
	raw := "Smoke http://user:secret@127.0.0.1:8080/ and socks5://u:p@gateway:1080."
	if got := github.RedactDiagnostic(raw); !strings.Contains(got, leadRedactionPlaceholder) ||
		strings.Contains(got, "user:secret") || strings.Contains(got, "u:p") {
		t.Fatalf("canonical redaction does not use the expected placeholder: %q", got)
	}
}

func TestLeadBaselineProofBindsIdentityAndExactText(t *testing.T) {
	base := leadBaselineProof("org/repo", 7, store.LeadEditIssueBody, "body text\n")
	if base != leadBaselineProof("org/repo", 7, store.LeadEditIssueBody, "body text\r\n ") {
		t.Fatalf("proof must be stable under the delivery normalization: %s", base)
	}
	if leadBaselineProof("org/repo", 7, store.LeadEditIssueBody, strings.Replace("body text\n", "t", "u", 1)) == base {
		t.Fatal("proof must change with the text")
	}
	if leadBaselineProof("org/other", 7, store.LeadEditIssueBody, "body text\n") == base {
		t.Fatal("proof must bind the repository identity")
	}
	if leadBaselineProof("org/repo", 8, store.LeadEditIssueBody, "body text\n") == base {
		t.Fatal("proof must bind the issue identity")
	}
	if leadBaselineProof("org/repo", 7, store.LeadEditPRTitle, "body text\n") == base {
		t.Fatal("proof must bind the field identity")
	}
}

func TestLeadRowBaselineProofRejectsCredentialValueDrift(t *testing.T) {
	const repoName = "org/repo"
	baseline := "Cover http://user:secret@127.0.0.1:8080/health."
	drifted := "Cover http://user:rotated@127.0.0.1:8080/health."
	task := &store.Task{IssueNumber: 5}
	row := store.LeadGitHubEditRow{LeadGitHubEdit: store.LeadGitHubEdit{
		Field: store.LeadEditIssueBody, BaselineProof: leadBaselineProof(repoName, 5, store.LeadEditIssueBody, baseline),
	}}
	if !leadRowBaselineProofMatches(leadDeliveryNormalize(baseline), row, repoName, task) {
		t.Fatal("the exact snapshot must reproduce the proof")
	}
	if leadRowBaselineProofMatches(leadDeliveryNormalize(drifted), row, repoName, task) {
		t.Fatal("a credential-only edit must produce a different proof")
	}
	row.BaselineProof = ""
	if leadRowBaselineProofMatches(leadDeliveryNormalize(baseline), row, repoName, task) {
		t.Fatal("an empty proof never matches")
	}
}

func errorsIsAmbiguous(err error) bool {
	return errors.Is(err, errLeadMetadataAmbiguous)
}

func metadataResolveFixture() (actualN string, redactedN string) {
	actualN = leadDeliveryNormalize(metadataRawBody)
	redactedN = leadDeliveryNormalize(metadataRedactedBody)
	return actualN, redactedN
}

func metadataBodyRow(expected, desired, proof, resolved string) store.LeadGitHubEditRow {
	row := store.LeadGitHubEditRow{LeadGitHubEdit: store.LeadGitHubEdit{
		Field: store.LeadEditIssueBody, Expected: expected, Desired: desired, BaselineProof: proof,
	}}
	if resolved != "" {
		row.Candidate = "bound-candidate"
		row.ResolvedTargetDigest = leadResolvedTargetDigest(leadDeliveryNormalize(resolved))
	}
	return row
}

func TestResolveLeadDeliveryTextExactAndLegacyContract(t *testing.T) {
	actualN, _ := metadataResolveFixture()
	task := &store.Task{IssueNumber: 5}
	const repoName = "testorg/project"

	// Exact legacy behavior: an exact baseline delivers the proposed text.
	payload, err := resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, actualN+"\nmore.", "", ""), repoName, task)
	if err != nil || leadDeliveryNormalize(payload) != actualN+"\nmore." {
		t.Fatalf("exact plan: payload=%q err=%v", payload, err)
	}
	// The field already holds the exact desired content.
	payload, err = resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, actualN, "", ""), repoName, task)
	if err != nil || leadDeliveryNormalize(payload) != actualN {
		t.Fatalf("already-delivered plan: payload=%q err=%v", payload, err)
	}
	// A legacy row that only matches after redaction fails closed.
	_, redactedN := metadataResolveFixture()
	_, err = resolveLeadDeliveryText(actualN, metadataBodyRow(redactedN, redactedN+"\nmore.", "", ""), repoName, task)
	if !errorsIsAmbiguous(err) {
		t.Fatalf("legacy redacted plan: err=%v", err)
	}
	// A legacy row against a genuinely different text stays a plain conflict.
	_, err = resolveLeadDeliveryText("changed", metadataBodyRow(redactedN, redactedN, "", ""), repoName, task)
	if err == nil || !strings.Contains(err.Error(), "changed on GitHub") || errorsIsAmbiguous(err) {
		t.Fatalf("legacy genuine drift: err=%v", err)
	}
}

func TestResolveLeadDeliveryTextProofedRestorationAndDrift(t *testing.T) {
	actualN, redactedN := metadataResolveFixture()
	task := &store.Task{IssueNumber: 5}
	const repoName = "testorg/project"
	proof := leadBaselineProof(repoName, 5, store.LeadEditIssueBody, actualN)
	desired := redactedN + "\n\nRecorded by the authorized update."

	payload, err := resolveLeadDeliveryText(actualN, metadataBodyRow(redactedN, desired, proof, ""), repoName, task)
	if err != nil || leadDeliveryNormalize(payload) != actualN+"\n\nRecorded by the authorized update." {
		t.Fatalf("proofed restoration: payload=%q err=%v", payload, err)
	}

	// Credential-only drift: the proof differs, the plan stays a conflict.
	driftedN := strings.Replace(actualN, "user:secret", "user:rotated", 1)
	_, err = resolveLeadDeliveryText(driftedN, metadataBodyRow(redactedN, desired, proof, ""), repoName, task)
	if err == nil || !strings.Contains(err.Error(), "changed on GitHub") || errorsIsAmbiguous(err) {
		t.Fatalf("credential-only drift: err=%v", err)
	}

	// A proofed baseline whose plan no longer describes it stays a conflict.
	_, err = resolveLeadDeliveryText(actualN, metadataBodyRow("something else", desired, proof, ""), repoName, task)
	if err == nil || errorsIsAmbiguous(err) {
		t.Fatalf("mismatched plan against a proven baseline: err=%v", err)
	}
}

func TestRestoreLeadDesiredTextRefusesUnanchorableMarkers(t *testing.T) {
	actualN, redactedN := metadataResolveFixture()
	const field = store.LeadEditIssueBody

	// A relocated marker: the changed destination does not match any
	// unchanged redacted context.
	relocated := "Moved marker http://[REDACTED]@127.0.0.1:8080/health. into a rewritten sentence."
	if _, err := restoreLeadDesiredText(actualN, relocated, field); !errorsIsAmbiguous(err) {
		t.Fatalf("relocated marker: err=%v", err)
	}
	// A literal collision: an extra marker with no corresponding span.
	extra := redactedN + " literal [REDACTED] tail"
	if _, err := restoreLeadDesiredText(actualN, extra, field); !errorsIsAmbiguous(err) {
		t.Fatalf("manipulated extra marker: err=%v", err)
	}
	// Dropping every marker cannot preserve the unseen example values.
	if _, err := restoreLeadDesiredText(actualN, "All examples removed.", field); !errorsIsAmbiguous(err) {
		t.Fatalf("dropped markers: err=%v", err)
	}
	// An edit rewriting the literal window immediately around the marker.
	adjacent := strings.Replace(redactedN, "Cover the smoke check", "Rewrote the smoke check", 1)
	if _, err := restoreLeadDesiredText(actualN, adjacent, field); !errorsIsAmbiguous(err) {
		t.Fatalf("adjacent rewrite inside the anchor window: err=%v", err)
	}
	// A duplicated example line quotes the marker twice for one source span.
	duplicated := redactedN + "\n" + redactedN
	if _, err := restoreLeadDesiredText(actualN, duplicated, field); !errorsIsAmbiguous(err) {
		t.Fatalf("duplicated example marker: err=%v", err)
	}
}

func TestRestoreLeadDesiredTextRejectsPartialExampleDrop(t *testing.T) {
	actualN := "First http://one:s1@h1 and then http://two:s2@h2 end."
	spans := leadMergedCredentialSpans(actualN)
	if len(spans) != 2 {
		t.Fatalf("fixture spans: %v", spans)
	}
	const field = store.LeadEditIssueBody
	// Keeping only the second example (dropping one of two) loses the
	// one-to-one preservation the unseen values require.
	partial := "First dropped and then http://[REDACTED]@h2 end."
	if _, err := restoreLeadDesiredText(actualN, partial, field); !errorsIsAmbiguous(err) {
		t.Fatalf("partial example drop: err=%v", err)
	}
	// Quoting both in order restores both.
	full := "First http://[REDACTED]@h1 and then http://[REDACTED]@h2 end."
	payload, err := restoreLeadDesiredText(actualN, full, field)
	if err != nil || payload != actualN {
		t.Fatalf("both examples: payload=%q err=%v", payload, err)
	}
}

func TestRestoreLeadDesiredTextKeepsLiteralMarkers(t *testing.T) {
	actualN := "Note [REDACTED] is a literal placeholder.\nSee http://user:s1@h1 end."
	spans := leadMergedCredentialSpans(actualN)
	if len(spans) != 1 {
		t.Fatalf("fixture spans: %v", spans)
	}
	redactedN := leadRedactedText(actualN)
	desired := redactedN + "\nUpdated."
	payload, err := restoreLeadDesiredText(actualN, desired, store.LeadEditIssueBody)
	if err != nil {
		t.Fatalf("literal marker restoration: %v", err)
	}
	want := actualN + "\nUpdated."
	if payload != want {
		t.Fatalf("literal marker payload = %q, want %q", payload, want)
	}
}

func TestRestoreLeadDesiredTextAnchorsAdjacentMarkers(t *testing.T) {
	actualN := "a http://one:s1@h1 http://two:s2@h2 b"
	desired := "a http://[REDACTED]@h1 http://[REDACTED]@h2 b"
	payload, err := restoreLeadDesiredText(actualN, desired, store.LeadEditIssueBody)
	if err != nil || payload != actualN {
		t.Fatalf("adjacent markers: payload=%q err=%v", payload, err)
	}
	// Identical neighborhoods with different values restore positionally:
	// the intact line pins every placeholder to its source occurrence.
	sameNeighborhood := "x http://one:s1@h1 x http://two:s2@h1 x"
	sameDesired := "x http://[REDACTED]@h1 x http://[REDACTED]@h1 x"
	if spans := leadMergedCredentialSpans(sameNeighborhood); len(spans) != 2 {
		t.Fatalf("fixture spans: %v", spans)
	}
	payload, err = restoreLeadDesiredText(sameNeighborhood, sameDesired, store.LeadEditIssueBody)
	if err != nil || payload != sameNeighborhood {
		t.Fatalf("identical neighborhoods: payload=%q err=%v", payload, err)
	}
	// Reordering or dropping markers changes the containing unit and
	// refuses the plan.
	swapped := "x http://[REDACTED]@h1 x [REDACTED] x"
	if _, err := restoreLeadDesiredText(sameNeighborhood, swapped, store.LeadEditIssueBody); !errorsIsAmbiguous(err) {
		t.Fatalf("reordered markers: %v", err)
	}
}

func TestResolveLeadDeliveryTextResolvedPayloadRecovery(t *testing.T) {
	actualN, redactedN := metadataResolveFixture()
	task := &store.Task{IssueNumber: 5}
	const repoName = "testorg/project"
	proof := leadBaselineProof(repoName, 5, store.LeadEditIssueBody, actualN)
	resolved := actualN + "\n\nRecorded."

	// A landed uncertain write: the remote text IS the resolved payload of
	// a bound row, proven by digest comparison alone.
	payload, err := resolveLeadDeliveryText(resolved, metadataBodyRow(redactedN, redactedN, proof, resolved), repoName, task)
	if err != nil || leadDeliveryNormalize(payload) != leadDeliveryNormalize(resolved) {
		t.Fatalf("landed recovery: payload=%q err=%v", payload, err)
	}
	// An unlanded uncertain write under an intact baseline replays the
	// payload reconstructed from the proven baseline, digest-verified
	// against the record.
	payload, err = resolveLeadDeliveryText(actualN, metadataBodyRow(redactedN, redactedN+"\n\nRecorded.", proof, resolved), repoName, task)
	if err != nil || payload != resolved {
		t.Fatalf("unlanded recovery: payload=%q err=%v", payload, err)
	}
	// A baseline that moved after the resolution stays a conflict.
	_, err = resolveLeadDeliveryText("moved on", metadataBodyRow(redactedN, redactedN+"\n\nRecorded.", proof, resolved), repoName, task)
	if err == nil || !strings.Contains(err.Error(), "changed on GitHub") || errorsIsAmbiguous(err) {
		t.Fatalf("resolved payload against a moved baseline: err=%v", err)
	}
}

func TestLeadPayloadCredentialsProvenanced(t *testing.T) {
	actualN, _ := metadataResolveFixture()
	if !leadPayloadCredentialsProvenanced(actualN, actualN+"\nmore prose", store.LeadEditIssueBody) {
		t.Fatal("unchanged source credentials are provenanced")
	}
	// A newly minted credential value is flagged even though its password
	// word appears in the source prose.
	if leadPayloadCredentialsProvenanced(actualN, actualN+"\nproxy = http://alice:fresh-pass@127.0.0.1:8080", store.LeadEditIssueBody) {
		t.Fatal("a newly introduced credential value was not flagged")
	}
	// Copying an existing credential occurrence to a new destination.
	if leadPayloadCredentialsProvenanced(actualN, actualN+"\nsame userinfo at a new host http://user:secret@10.0.0.1:9", store.LeadEditIssueBody) {
		t.Fatal("a copied occurrence was not flagged")
	}
	// Removal and relocation keep the per-value occurrence counts.
	removed := strings.Replace(actualN, "\n", "\n\n", 1)
	if !leadPayloadCredentialsProvenanced(actualN, removed, store.LeadEditIssueBody) {
		t.Fatal("removal is not reuse")
	}
	if !leadPayloadCredentialsProvenanced(actualN, "no credentials here at all", store.LeadEditIssueBody) {
		t.Fatal("plain prose was flagged")
	}
	// A plain-text repetition of a known source credential value outside a
	// recognized span must not propagate either.
	if leadPayloadCredentialsProvenanced(actualN, actualN+"\nthe credential user:secret stays required.", store.LeadEditIssueBody) {
		t.Fatal("plain-text propagation of a known credential value was not flagged")
	}
}

func TestExactPathCredentialDestinationChangesAreRefused(t *testing.T) {
	actualN := leadDeliveryNormalize("alpha http://user:secret@127.0.0.1:8080/health.\nbeta gamma")
	task := &store.Task{IssueNumber: 5}
	const repoName = "org/repo"
	// The same credential value moved to a different destination line.
	moved := leadDeliveryNormalize("alpha beta gamma\nhttp://user:secret@127.0.0.1:8080/health.")
	if _, err := resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, moved, "", ""), repoName, task); !errorsIsAmbiguous(err) {
		t.Fatalf("moved credential on the exact path: %v", err)
	}
	// The host and port changed around the retained raw userinfo.
	rehosted := leadDeliveryNormalize("alpha http://user:secret@10.0.0.9:9999/health.\nbeta gamma")
	if _, err := resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, rehosted, "", ""), repoName, task); !errorsIsAmbiguous(err) {
		t.Fatalf("rehosted credential on the exact path: %v", err)
	}
	// One occurrence removed, another introduced elsewhere: the counts
	// match, the provenance does not.
	swapped := leadDeliveryNormalize("alpha beta gamma\nsee http://user:secret@127.0.0.1:8080/health. notes")
	if _, err := resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, swapped, "", ""), repoName, task); !errorsIsAmbiguous(err) {
		t.Fatalf("swapped credential occurrence on the exact path: %v", err)
	}
	// An in-place edit that keeps the credential-bearing line intact stays
	// legal.
	inplace := leadDeliveryNormalize("alpha http://user:secret@127.0.0.1:8080/health.\nbeta gamma\ndelta")
	payload, err := resolveLeadDeliveryText(actualN, metadataBodyRow(actualN, inplace, "", ""), repoName, task)
	if err != nil || payload != "alpha http://user:secret@127.0.0.1:8080/health.\nbeta gamma\ndelta" {
		t.Fatalf("in-place edit: payload=%q err=%v", payload, err)
	}
}

func TestExactPathTitleCredentialDestinationChangesAreRefused(t *testing.T) {
	actualN := "Smoke check notes for http://user:secret@127.0.0.1:8080"
	// The URL moved to the front of the title.
	if leadPayloadCredentialsProvenanced(actualN, "Smoke http://user:secret@127.0.0.1:8080 check notes", store.LeadEditPRTitle) {
		t.Fatal("a moved title credential must be flagged")
	}
	// An in-place append tolerates the destination.
	if !leadPayloadCredentialsProvenanced(actualN, actualN+" (local runs only)", store.LeadEditPRTitle) {
		t.Fatal("an in-place title append must stay legal")
	}
}

func TestExactPathTitleRewrittenContextBeyondTheWindowIsRefused(t *testing.T) {
	// A PR title long enough that the credential occurrence's clipped anchor
	// windows stay intact while the context beyond them is rewritten: a
	// provenance heuristic that anchors only a localized window accepts a
	// title-context rewrite it cannot see. Provenance must refuse it.
	filler := strings.Repeat("context:", 10) // 80 bytes, wider than any clipped window
	actualN := "Head " + filler + " http://user:secret@host/path " + filler + " tail"
	rewritten := "Head " + filler + " http://user:secret@host/path " + filler + " REPLACED TAIL CONTEXT beyond the reach of any window anchor"
	if leadPayloadCredentialsProvenanced(actualN, rewritten, store.LeadEditPRTitle) {
		t.Fatal("a title credential whose surrounding context was rewritten beyond a clipped window was accepted")
	}
	// The same refusal on the shared delivery path: a proof-backed plan
	// whose restored payload rewrites context inside the title (so the
	// intact source title no longer appears) must never be written.
	task := &store.Task{PRNumber: 5}
	const repoName = "org/repo"
	proof := leadBaselineProof(repoName, 5, store.LeadEditPRTitle, actualN)
	redactedN := leadRedactedText(actualN)
	row := store.LeadGitHubEditRow{LeadGitHubEdit: store.LeadGitHubEdit{
		Field: store.LeadEditPRTitle, Expected: redactedN,
		Desired: strings.Replace(redactedN, " tail", " REPLACED TAIL CONTEXT beyond the reach of any window anchor", 1), BaselineProof: proof,
	}}
	if _, err := resolveLeadDeliveryText(actualN, row, repoName, task); !errorsIsAmbiguous(err) {
		t.Fatalf("rewritten title context on the delivery path: err=%v", err)
	}
}

func TestExactPathTitleIntactSourceAnchorPrefixSuffixAndRemoval(t *testing.T) {
	actualN := "Smoke check notes for http://user:secret@127.0.0.1:8080"
	// Appending after the intact source title stays legal.
	if !leadPayloadCredentialsProvenanced(actualN, actualN+" (local runs only)", store.LeadEditPRTitle) {
		t.Fatal("an intact title append must stay legal")
	}
	// Prepending before the intact source title stays legal.
	if !leadPayloadCredentialsProvenanced(actualN, "draft: "+actualN, store.LeadEditPRTitle) {
		t.Fatal("an intact title prepend must stay legal")
	}
	// Duplicating the intact title is not a tolerated edit.
	if leadPayloadCredentialsProvenanced(actualN, actualN+" "+actualN, store.LeadEditPRTitle) {
		t.Fatal("a duplicated intact title must be refused")
	}
	// Rewriting the host around the retained credential changes the intact
	// containing URL and refuses the plan.
	if leadPayloadCredentialsProvenanced(actualN, "Smoke check notes for http://user:secret@10.0.0.9:8080", store.LeadEditPRTitle) {
		t.Fatal("a rehosted title credential must be refused")
	}
	// Partially keeping the credentials of a two-credential title refuses
	// the plan: the intact source title no longer appears.
	twoCred := "a http://one:s1@h1 b http://two:s2@h2 c"
	if leadPayloadCredentialsProvenanced(twoCred, "a http://one:s1@h1 c", store.LeadEditPRTitle) {
		t.Fatal("a partially kept credential title must be refused")
	}
	// A URL that extends past the intact title's edge (an appended path)
	// is a destination change around the retained credential.
	if leadPayloadCredentialsProvenanced(actualN, actualN+"/extra", store.LeadEditPRTitle) {
		t.Fatal("a title credential whose containing URL was extended must be refused")
	}
	// Dropping every credential occurrence keeps the credential-free path
	// legal.
	if !leadPayloadCredentialsProvenanced(actualN, "Smoke check notes for the local host", store.LeadEditPRTitle) {
		t.Fatal("a credential-free title rewrite must stay legal")
	}
}

func TestExactPathTitleContainingURLIdentityIsOccurrenceLocal(t *testing.T) {
	// The source carries the rewritten URL complete, and the intact title
	// ends inside the original URL: appending the rewrite's tail extends
	// the last occurrence's containing URL into that other URL, which
	// substring containment in the source accepts even though the
	// occurrence's own URL changed. Provenance must compare the containing
	// URLs at the matched offsets and require identity of value and
	// presence.
	actualN := "keep http://user:secret@host:9999/extra then http://user:secret@host"
	if spans := leadMergedCredentialSpans(actualN); len(spans) != 2 {
		t.Fatalf("fixture spans: %v", spans)
	}
	if leadPayloadCredentialsProvenanced(actualN, actualN+":9999/extra", store.LeadEditPRTitle) {
		t.Fatal("a title occurrence whose containing URL was rewritten into another source URL was accepted by containment")
	}
}

func TestRestoreLeadDesiredTextRejectsSameLineEditsBeyondTheWindow(t *testing.T) {
	actualN, redactedN := metadataResolveFixture()
	// A rewrite on the marker's line beyond any clipped window still
	// changes the containing line, so the anchor cannot be bypassed.
	beyond := strings.Replace(redactedN,
		"Cover the smoke check at http://[REDACTED]@127.0.0.1:8080/health.",
		"Completely rewritten sentence http://[REDACTED]@127.0.0.1:8080/health. with more prose to push past any window that could ever be clipped for anchoring purposes.", 1)
	if _, err := restoreLeadDesiredText(actualN, beyond, store.LeadEditIssueBody); !errorsIsAmbiguous(err) {
		t.Fatalf("same-line rewrite beyond the window: %v", err)
	}
}

func TestCorroborateLeadSnapshotBaselines(t *testing.T) {
	taskID := "t-proof-corroboration"
	proof := strings.Repeat("ab", 32)
	publishLeadSnapshotProof(taskID, store.LeadEditIssueBody, proof)
	defer clearLeadSnapshotProofs(taskID)

	// A matching citation is accepted.
	baselines, err := corroborateLeadSnapshotBaselines(taskID, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Baseline: proof},
	})
	if err != nil || baselines[store.LeadEditIssueBody] != proof {
		t.Fatalf("matching citation: %v %v", baselines, err)
	}
	// A stale citation is rejected outright.
	_, err = corroborateLeadSnapshotBaselines(taskID, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Baseline: strings.Repeat("cd", 32)},
	})
	if err == nil || !strings.Contains(err.Error(), "stale snapshot proof") {
		t.Fatalf("stale citation: %v", err)
	}
	// A malformed citation is rejected outright.
	_, err = corroborateLeadSnapshotBaselines(taskID, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Baseline: "nothex"},
	})
	if err == nil || !strings.Contains(err.Error(), "malformed snapshot proof") {
		t.Fatalf("malformed citation: %v", err)
	}
	// Uncited plans keep the exact-match contract.
	baselines, err = corroborateLeadSnapshotBaselines(taskID, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Expected: "e", Desired: "d"},
	})
	if err != nil || baselines != nil {
		t.Fatalf("uncited plan: %v %v", baselines, err)
	}
	// After a restart the registry is empty: nothing on record can
	// corroborate a citation from an earlier process, so the plan fails
	// closed with a usable re-propose path.
	clearLeadSnapshotProofs(taskID)
	_, err = corroborateLeadSnapshotBaselines(taskID, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Baseline: proof},
	})
	if err == nil || !strings.Contains(err.Error(), "no issue_body snapshot proof was delivered in this session") {
		t.Fatalf("uncorroborated citation after restart: %v", err)
	}
}

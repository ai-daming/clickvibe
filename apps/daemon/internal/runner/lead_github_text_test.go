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
	actualN := "Note [REDACTED] is a literal placeholder, see http://user:s1@h1 end."
	spans := leadMergedCredentialSpans(actualN)
	if len(spans) != 1 {
		t.Fatalf("fixture spans: %v", spans)
	}
	redactedN := leadRedactedText(actualN)
	desired := redactedN + " Updated."
	payload, err := restoreLeadDesiredText(actualN, desired, store.LeadEditIssueBody)
	if err != nil {
		t.Fatalf("literal marker restoration: %v", err)
	}
	want := actualN + " Updated."
	if payload != want {
		t.Fatalf("literal marker payload = %q, want %q", payload, want)
	}
}

func TestRestoreLeadDesiredTextRejectsAmbiguousCollisions(t *testing.T) {
	// Identical neighborhoods but different values: the same desired
	// windows also agree with the other occurrence, so the assignment is
	// ambiguous and the plan is refused.
	ambiguousActual := "x http://one:s1@h1 x http://two:s2@h1 x"
	ambiguousDesired := "x http://[REDACTED]@h1 x http://[REDACTED]@h1 x"
	// The first marker anchors uniquely (its preceding run "x " also starts
	// the text, but the second has " x " before and " x" after): this
	// fixture intentionally makes both contexts identical.
	if spans := leadMergedCredentialSpans(ambiguousActual); len(spans) != 2 {
		t.Fatalf("fixture spans: %v", spans)
	}
	if _, err := restoreLeadDesiredText(ambiguousActual, ambiguousDesired, store.LeadEditIssueBody); !errorsIsAmbiguous(err) {
		t.Fatalf("identical neighborhoods with different values must refuse: %v", err)
	}
}

func TestRestoreLeadDesiredTextAnchorsAdjacentMarkers(t *testing.T) {
	actualN := "a http://one:s1@h1 http://two:s2@h2 b"
	desired := "a http://[REDACTED]@h1 http://[REDACTED]@h2 b"
	payload, err := restoreLeadDesiredText(actualN, desired, store.LeadEditIssueBody)
	if err != nil || payload != actualN {
		t.Fatalf("adjacent markers: payload=%q err=%v", payload, err)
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

func TestLeadPayloadReusesCredentials(t *testing.T) {
	actualN, _ := metadataResolveFixture()
	if leadPayloadReusesCredentials(actualN, actualN+"\nmore prose") {
		t.Fatal("unchanged source credentials are not reuse")
	}
	// A newly minted credential value is flagged even though its password
	// word appears in the source prose.
	if !leadPayloadReusesCredentials(actualN, actualN+"\nproxy = http://alice:fresh-pass@127.0.0.1:8080") {
		t.Fatal("a newly introduced credential value must be flagged")
	}
	if !leadPayloadReusesCredentials(actualN, actualN+"\nsame userinfo at a new host http://user:secret@10.0.0.1:9") {
		t.Fatal("copying an existing credential occurrence to a new destination must be flagged")
	}
	// Removal and relocation keep the per-value occurrence counts.
	removed := strings.Replace(actualN, "\n", "\n\n", 1)
	if leadPayloadReusesCredentials(actualN, removed) {
		t.Fatal("removal or relocation is not reuse")
	}
	if leadPayloadReusesCredentials(actualN, "no credentials here at all") {
		t.Fatal("plain prose must not be flagged")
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

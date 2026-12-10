package runner

// Regression coverage for malformed managed artifact references; the
// recording-entry rejection itself lives in
// verification_integration_test.go against the real recording harness. A
// persisted value carrying the current cv-artifact:v1: prefix that does not
// parse as a well-formed managed reference (for example one whose final
// filename was omitted) is malformed input, never opaque legacy metadata:
// it degrades to invalid evidence in the Lead wake and the candidate
// observation, its worker-supplied text is redacted on both display
// surfaces, and legacy opaque and empty indexes keep their historical
// semantics.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

// malformedCredentialRef is a malformed current-prefix reference whose
// worker-supplied text is credential-shaped: display fields must redact it.
const malformedCredentialRef = runlog.ArtifactRefPrefix + "ghp_012345678901234567890123456789012345:x:y"
const malformedCredentialRedacted = runlog.ArtifactRefPrefix + "[REDACTED]:x:y"

// malformedReferenceFixture prepares one reviewing task with a committed
// scope "one", a log root and a digest the seeded bindings match.
func malformedReferenceFixture(t *testing.T) (*Engine, store.Task, string, string) {
	t.Helper()
	engine, task, _, _, dir := newReviewerFixture(t)
	gitT(t, dir, "init", "-b", "dev")
	if err := os.WriteFile(filepath.Join(dir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "--all")
	gitT(t, dir, "commit", "-qm", "fixture")
	engine.LogRoot = filepath.Join(t.TempDir(), "logs")
	return engine, task, dir, engine.LogRoot
}

// seedMalformedRow persists one pre-fix ledger row with an arbitrary
// artifact_index, result and optional Issue snapshot, like a historical
// record.
func seedMalformedRow(t *testing.T, ctx context.Context, engine *Engine, task store.Task,
	dir, digest, request, identifier string, result verification.Result, artifact string,
) int64 {
	t.Helper()
	scopes := []string{"one"}
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: identifier,
		Command: "make " + identifier, Result: result, Scopes: scopes, ArtifactIndex: artifact}
	var err error
	if ev.Binding, err = verification.Capture(ctx, dir, digest, scopes); err != nil {
		t.Fatal(err)
	}
	added, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:"+request, ev)
	if err != nil {
		t.Fatal(err)
	}
	return added.ID
}

// TestMalformedArtifactReferenceDegradesAndSanitizes drives the candidate
// observation: bound malformed rows degrade to MISSING, a recorded failure
// with a malformed reference keeps superseding the older intact pass with
// its recorded-failure semantics, a stale unbound malformed row is reported
// without leaking its text, legacy rows stay opaque proof, and the actual
// serialized report never carries the credential-shaped value.
func TestMalformedArtifactReferenceDegradesAndSanitizes(t *testing.T) {
	engine, task, dir, logRoot := malformedReferenceFixture(t)
	ctx := t.Context()
	head := gitT(t, dir, "rev-parse", "HEAD")
	digest := strings.Repeat("a", 64)
	otherDigest := strings.Repeat("b", 64)
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	truncated := runlog.ArtifactRefPrefix + "t-fixture:w-unit:31:8:0123456789abcdef0123456789abcdef:"

	// Ledger order: an older intact pass then a newer bound failure whose
	// persisted reference lost its filename (supersession pair), followed
	// by bound malformed rows, one stale unbound malformed row and a
	// legacy opaque row.
	passRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 30, "pass.log", "pass\n")
	passID := seedMalformedRow(t, ctx, engine, task, dir, digest, "req-fail-pass", "unit-fail", verification.ResultPass, passRef)
	failID := seedMalformedRow(t, ctx, engine, task, dir, digest, "req-fail-truncated", "unit-fail", verification.ResultFail, truncated)
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-truncated", "unit-truncated", verification.ResultPass, truncated)
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-credential", "unit-credential", verification.ResultPass, malformedCredentialRef)
	seedMalformedRow(t, ctx, engine, task, dir, otherDigest, "req-stale", "unit-stale", verification.ResultPass, malformedCredentialRef)
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-legacy", "unit-legacy", verification.ResultPass, "build-log.txt")
	validRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 32, "unit.log", "unit output\n")
	validID := seedMalformedRow(t, ctx, engine, task, dir, digest, "req-valid", "unit-valid", verification.ResultPass, validRef)

	requirements := []review.Requirement{
		{Kind: review.Manual, Name: "unit-fail", Command: "make unit-fail"},
		{Kind: review.Manual, Name: "unit-truncated", Command: "make unit-truncated"},
		{Kind: review.Manual, Name: "unit-credential", Command: "make unit-credential"},
		{Kind: review.Manual, Name: "unit-stale", Command: "make unit-stale"},
		{Kind: review.Manual, Name: "unit-legacy", Command: "make unit-legacy"},
		{Kind: review.Manual, Name: "unit-valid", Command: "make unit-valid"},
	}
	report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil)
	if len(report.Items) != len(requirements) {
		t.Fatalf("report items=%d want %d: %+v", len(report.Items), len(requirements), report.Items)
	}
	item := func(identifier string) candidateVerificationItem {
		t.Helper()
		for _, observed := range report.Items {
			if observed.Identifier == identifier {
				return observed
			}
		}
		t.Fatalf("execution %s missing from the report: %+v", identifier, report.Items)
		return candidateVerificationItem{}
	}

	// The newest bound failure with a malformed reference keeps superseding
	// the older intact pass: recorded-failure semantics stay, the malformed
	// entry is invalid evidence alongside, and the pass is not resurrected.
	if got := item("unit-fail"); got.Status != verification.Stale ||
		!strings.Contains(got.Cause, "recorded execution failed") ||
		got.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.ArtifactCause, "malformed") || !strings.Contains(got.ArtifactCause, truncated) ||
		got.RecordID != failID || got.RecordID == passID || got.Status == verification.ValidLocal {
		t.Fatalf("malformed newest failure must keep superseding the older pass: %+v", got)
	}
	// Bound malformed evidence degrades to MISSING with a bounded
	// single-line redacted cause that still locates the clean reference.
	if got := item("unit-truncated"); got.Status != verification.Missing ||
		got.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.Cause, "malformed") || !strings.Contains(got.Cause, truncated) ||
		strings.ContainsAny(got.Cause, "\n") || got.TestedHEAD != head {
		t.Fatalf("seeded truncated row degradation: %+v", got)
	}
	// The stale unbound malformed row still reports: its status semantics
	// are unchanged (stale is never proof), and its display field is
	// sanitized instead of leaking the worker-supplied text.
	if got := item("unit-stale"); got.Status != verification.Stale ||
		got.Artifact != malformedCredentialRedacted || got.ArtifactStatus != "" {
		t.Fatalf("stale unbound malformed row: %+v", got)
	}
	// Legacy opaque and intact references keep their semantics beside the
	// malformed rows: the check stays scoped to the consumed record.
	if got := item("unit-legacy"); got.Status != verification.ValidLocal ||
		got.ArtifactStatus != "" || got.Artifact != "build-log.txt" {
		t.Fatalf("legacy row compatibility: %+v", got)
	}
	if got := item("unit-valid"); got.Status != verification.ValidLocal ||
		got.ArtifactStatus != runlog.ArtifactStatusOK || got.Artifact != validRef || got.RecordID != validID {
		t.Fatalf("intact reference semantics beside malformed rows: %+v", got)
	}

	// The actual serialized output must not carry the credential-shaped
	// value on any row — bound, stale or failure — while the redacted form
	// stays locatable.
	serialized, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "ghp_") ||
		!strings.Contains(string(serialized), malformedCredentialRedacted) ||
		strings.Contains(string(serialized), malformedCredentialRef) {
		t.Fatalf("serialized report leaked the credential-shaped reference: %s", serialized)
	}

	// The classification itself: legacy opaque, empty and foreign-prefix
	// values are never malformed; broken current-prefix shapes are.
	for _, value := range []string{"", "build-log.txt", "cv-artifact:v2:t:w-1:1:1:0123456789abcdef0123456789abcdef:x.log"} {
		if malformedArtifactReference(value) || displayArtifactReference(value) != value {
			t.Fatalf("legacy or foreign value %q must stay untouched", value)
		}
	}
	for _, value := range []string{runlog.ArtifactRefPrefix, runlog.ArtifactRefPrefix + "t:w-1", truncated, malformedCredentialRef} {
		if !malformedArtifactReference(value) {
			t.Fatalf("malformed current-prefix value %q not classified", value)
		}
	}
	if got := displayArtifactReference(malformedCredentialRef); strings.Contains(got, "ghp_") || got != malformedCredentialRedacted {
		t.Fatalf("credential-shaped reference not redacted for display: %q", got)
	}
	if got := displayArtifactReference(truncated); got != truncated {
		t.Fatalf("clean malformed reference must keep its exact location: %q", got)
	}
}

// TestMalformedArtifactReferenceLeadWakeSanitizes drives the Lead wake
// directly: persisted malformed rows resolve as invalid unattributed
// evidence with redacted display text, intact references stay ok and
// labeled, legacy rows stay opaque, and the serialized advisory never
// carries the credential-shaped value.
func TestMalformedArtifactReferenceLeadWakeSanitizes(t *testing.T) {
	engine, task, dir, logRoot := malformedReferenceFixture(t)
	ctx := t.Context()
	digest := strings.Repeat("a", 64)
	truncated := runlog.ArtifactRefPrefix + "t-fixture:w-unit:31:8:0123456789abcdef0123456789abcdef:"

	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-truncated", "unit-truncated", verification.ResultPass, truncated)
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-credential", "unit-credential", verification.ResultPass, malformedCredentialRef)
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-legacy", "unit-legacy", verification.ResultPass, "build-log.txt")
	validRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 40, "unit.log", "unit output\n")
	seedMalformedRow(t, ctx, engine, task, dir, digest, "req-valid", "unit-valid", verification.ResultPass, validRef)

	controller := &TaskController{
		config: ControllerConfig{Store: engine.Store, LogRoot: logRoot, Workspace: Workspace{Dir: dir}},
		ctx:    ctx, task: task,
	}
	wake := controller.workerVerificationWake([]store.ActorMessage{
		{Kind: "worker_finished", FromActorID: "w-unit"},
	}, digest)
	if !strings.Contains(wake, "malformed managed entry stays unproven") {
		t.Fatalf("wake guidance lost the malformed sentence: %s", wake)
	}
	// The serialized advisory never carries the credential-shaped value;
	// the redacted form stays locatable.
	if strings.Contains(wake, "ghp_") || strings.Contains(wake, malformedCredentialRef) ||
		!strings.Contains(wake, malformedCredentialRedacted) {
		t.Fatalf("serialized wake leaked the credential-shaped reference: %s", wake)
	}
	_, raw, found := strings.Cut(wake, "Lead Worker verification advisory (JSON data):\n")
	if !found {
		t.Fatal("missing verification advisory payload")
	}
	line, _, _ := strings.Cut(raw, "\n")
	var advisory struct {
		Records []workerVerificationObservation `json:"records"`
	}
	if err := json.Unmarshal([]byte(line), &advisory); err != nil {
		t.Fatal(err)
	}
	byArtifact := make(map[string]workerVerificationObservation, len(advisory.Records))
	for _, record := range advisory.Records {
		if strings.Contains(record.ArtifactCause, "\n") {
			t.Fatalf("artifact cause is not a single line: %q", record.ArtifactCause)
		}
		byArtifact[record.Artifact] = record
	}
	if got := byArtifact[validRef]; got.ArtifactStatus != runlog.ArtifactStatusOK || got.RunID != 40 {
		t.Fatalf("intact reference must stay ok and run-labeled: %+v", got)
	}
	if got := byArtifact[truncated]; got.RecordID == 0 || got.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.ArtifactCause, "malformed") || got.RunID != 0 {
		t.Fatalf("seeded truncated row must resolve as invalid unattributed evidence: %+v", got)
	}
	if got := byArtifact[malformedCredentialRedacted]; got.ArtifactStatus != runlog.ArtifactStatusInvalid {
		t.Fatalf("credential-shaped row must display redacted: %+v", got)
	}
	if got := byArtifact["build-log.txt"]; got.ArtifactStatus != "" || got.ArtifactCause != "" || got.RunID != 0 {
		t.Fatalf("legacy opaque row must keep no-status semantics: %+v", got)
	}
}

package runner

// Regression coverage for malformed managed artifact references: a value
// carrying the current cv-artifact:v1: prefix that does not parse as a
// well-formed managed reference (for example one whose final filename was
// omitted) is malformed input, never opaque legacy metadata. The recording
// entry rejects it before persisting or replaying, and an already-persisted
// malformed entry degrades to invalid missing evidence in the Lead wake and
// the candidate observation while legacy opaque and empty indexes keep
// their historical semantics.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

// TestRecordVerificationRejectsMalformedArtifactReference drives the
// production recording entry: a truncated managed reference is rejected
// with a bounded, single-line redacted cause and a concrete recovery, no
// ledger row is persisted or replayed for it, the same request ID cannot
// slip through on replay, the exact printed reference still records, and
// every other retained record keeps resolving untouched.
func TestRecordVerificationRejectsMalformedArtifactReference(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(root, "logs")

	// Lead workspace: a real Git repository.
	lead := filepath.Join(root, "lead")
	if err := os.MkdirAll(lead, 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "init", "-b", "dev")
	if err := os.WriteFile(filepath.Join(lead, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "add", "-A")
	gitT(t, lead, "commit", "-q", "-m", "base")
	base := gitT(t, lead, "rev-parse", "HEAD")
	gitT(t, lead, "switch", "-c", "clickvibe/1")

	// Worker: a real detached linked worktree, like the daemon-owned factory.
	workerDir := filepath.Join(root, "worker")
	gitT(t, lead, "worktree", "add", "--detach", workerDir, "HEAD")
	if err := os.WriteFile(filepath.Join(workerDir, "check.sh"), []byte("#!/bin/sh\ngrep -qx hello src/hello.txt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workerDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "src", "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sparseSource := filepath.Join(workerDir, "trace.bin")
	if err := os.WriteFile(sparseSource, []byte("trace-head\ntrace-tail\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitT(t, workerDir, "add", "-A")
	gitT(t, workerDir, "commit", "-q", "-m", "worker change")
	tested := gitT(t, workerDir, "rev-parse", "HEAD")

	check := exec.CommandContext(ctx, "sh", "check.sh")
	check.Dir = workerDir
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("executed check failed: %v: %s", err, out)
	}

	issueBody := "Fix it.\n\n## Verification\n\n- Manual: unit | sh check.sh\n"
	digest := issueReviewDigest(issueBody)
	h := newControllerHarnessWithReview(t, time.Minute, "", 0, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: lead, BaseSHA: base}
		h.c.config.LeadBefore = base
		h.c.config.LogRoot = logRoot
		h.c.config.VerificationIssueDigest = digest
		h.c.config.CreateWorker = func(context.Context, string) (Workspace, error) {
			return Workspace{Dir: workerDir, BaseSHA: base}, nil
		}
	})
	leadSession := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, leadSession.initial)
	worker, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "unit", Prompt: "implement unit", TargetFiles: []string{"check.sh"}})
	if err != nil || worker.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", worker, err)
	}
	workerSession := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, workerSession.initial)

	// Retain through the production store path and bind the reference to
	// the exact producing turn.
	turn, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	sourceFile, err := os.Open(sparseSource)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := runlog.RetainArtifact(logRoot, h.task, worker.WorkerID, turn.ID, "trace.bin", sourceFile)
	sourceFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The record capture requires a clean worktree: fold the retained
	// artifact into the single worker commit and report from the exact
	// amended HEAD so the candidate carries every declared scope.
	gitT(t, workerDir, "add", "-A")
	gitT(t, workerDir, "commit", "-q", "--amend", "-m", "worker change")
	tested = gitT(t, workerDir, "rev-parse", "HEAD")

	recordID, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-artifact-1", WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: ref.String(),
	})
	if err != nil || recordID == 0 {
		t.Fatalf("RecordVerification: id=%d err=%v", recordID, err)
	}
	ledgerCount := func() int {
		t.Helper()
		records, err := h.db.ListVerification(h.ctx, h.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(records)
	}
	if before := ledgerCount(); before != 1 {
		t.Fatalf("ledger holds %d records, want the single valid one", before)
	}

	// A truncated managed reference — final filename omitted — is rejected
	// input at the recording entry, before persisting or replaying.
	truncated := strings.TrimSuffix(ref.String(), ref.Name)
	reject := func(requestID, artifact string) {
		t.Helper()
		_, err := h.c.RecordVerification(h.ctx, worker.WorkerID, requestID, WorkerVerification{
			Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
			Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: artifact,
		})
		if err == nil {
			t.Fatalf("malformed reference %q accepted", artifact)
		}
		cause := github.SummarizeDiagnostic(err.Error())
		if !strings.Contains(cause, "malformed") || !strings.Contains(cause, "cv-worker artifact-put") {
			t.Fatalf("rejection lacks the malformed cause or the recovery: %v", err)
		}
		if strings.ContainsAny(cause, "\n") || len(cause) > 512 {
			t.Fatalf("rejection is not a bounded single line: %q", cause)
		}
	}
	reject("req-truncated", truncated)
	reject("req-truncated-replay", truncated) // same shape, distinct ID
	reject("req-bare-prefix", runlog.ArtifactRefPrefix+"segments")
	if got := ledgerCount(); got != 1 {
		t.Fatalf("malformed submissions persisted %d extra records", got-1)
	}

	// The recovery works: the exact printed reference records normally.
	retryID, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-exact-retry", WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: ref.String(),
	})
	if err != nil || retryID == 0 {
		t.Fatalf("exact reference retry after rejection: id=%d err=%v", retryID, err)
	}

	// A pre-fix ledger row with a malformed persisted reference and a
	// credential-shaped one both degrade; they never block the intact
	// records alongside them.
	binding, err := verification.Capture(ctx, workerDir, digest, []string{"check.sh", "src"})
	if err != nil {
		t.Fatal(err)
	}
	seeded := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit-truncated",
		Command: "sh check.sh", Result: verification.ResultPass, Scopes: []string{"check.sh", "src"},
		Binding: binding, ArtifactIndex: truncated}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, worker.WorkerID+":req-seeded-truncated", seeded); err != nil {
		t.Fatal(err)
	}
	cred := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit-credential",
		Command: "sh check.sh", Result: verification.ResultPass, Scopes: []string{"check.sh", "src"},
		Binding: binding, ArtifactIndex: runlog.ArtifactRefPrefix + "ghp_012345678901234567890123456789012345:x:y"}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, worker.WorkerID+":req-seeded-credential", cred); err != nil {
		t.Fatal(err)
	}
	legacy := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit-legacy",
		Command: "sh check.sh", Result: verification.ResultPass, Scopes: []string{"check.sh", "src"},
		Binding: binding, ArtifactIndex: "build-log.txt"}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, worker.WorkerID+":req-seeded-legacy", legacy); err != nil {
		t.Fatal(err)
	}

	// Lead wake: the malformed persisted rows resolve as invalid evidence
	// with no run attribution, while the intact references stay ok.
	leadSession.finish(t, "The Worker turn is in flight.")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	workerSession.finish(t, "Worker finished.")
	wake := nextValue(t, h.ctx, leadSession.initial)
	for _, value := range []string{"worker_finished", "malformed managed entry stays unproven"} {
		if !strings.Contains(wake, value) {
			t.Fatalf("wake missing %q: %s", value, wake)
		}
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
	if got := byArtifact[ref.String()]; got.ArtifactStatus != runlog.ArtifactStatusOK || got.RecordID != retryID {
		t.Fatalf("intact reference degraded in the wake: %+v", got)
	}
	if got := byArtifact[truncated]; got.RecordID == 0 || got.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.ArtifactCause, "malformed") || got.RunID != 0 || got.Applicability == "" {
		t.Fatalf("seeded truncated row must resolve as invalid unattributed evidence: %+v", got)
	}
	if got := byArtifact[runlog.ArtifactRefPrefix+"ghp_012345678901234567890123456789012345:x:y"]; got.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		strings.Contains(got.ArtifactCause, "ghp_") {
		t.Fatalf("credential-shaped malformed row leaked or passed as opaque: %+v", got)
	}
	if got := byArtifact["build-log.txt"]; got.ArtifactStatus != "" || got.ArtifactCause != "" || got.RunID != 0 {
		t.Fatalf("legacy opaque row must keep no-status semantics: %+v", got)
	}

	// Candidate observation over the same ledger: only the newest bound
	// record of each execution is selected, so each class carries its own
	// identifier. Malformed evidence degrades to missing and never acts as
	// proof; the intact reference and the legacy row keep their semantics.
	engine := &Engine{Store: h.db, Worktrees: &Worktrees{}, LogRoot: logRoot}
	requirements := []review.Requirement{
		{Kind: review.Manual, Name: "unit", Command: "sh check.sh"},
		{Kind: review.Manual, Name: "unit-truncated", Command: "sh check.sh"},
		{Kind: review.Manual, Name: "unit-credential", Command: "sh check.sh"},
		{Kind: review.Manual, Name: "unit-legacy", Command: "sh check.sh"},
	}
	report := engine.observeCandidateVerification(ctx, h.task.ID, workerDir,
		verification.Candidate{Commit: tested, IssueDigest: digest}, requirements, nil)
	if len(report.Items) != len(requirements) {
		t.Fatalf("candidate report items=%d want %d: %+v", len(report.Items), len(requirements), report.Items)
	}
	item := func(identifier string) verification.Status {
		t.Helper()
		for _, observed := range report.Items {
			if observed.Identifier != identifier {
				continue
			}
			return observed.Status
		}
		t.Fatalf("execution %s missing from the report: %+v", identifier, report.Items)
		return ""
	}
	if got := item("unit"); got != verification.ValidLocal {
		t.Fatalf("intact reference degraded beside malformed rows: %+v", report.Items)
	}
	for _, identifier := range []string{"unit-truncated", "unit-credential"} {
		if got := item(identifier); got == verification.ValidLocal {
			t.Fatalf("malformed row %s selected as proof: %+v", identifier, report.Items)
		}
	}
	for _, observed := range report.Items {
		switch observed.Identifier {
		case "unit-truncated":
			if observed.Status != verification.Missing || observed.ArtifactStatus != runlog.ArtifactStatusInvalid ||
				!strings.Contains(observed.Cause, "malformed") || !strings.Contains(observed.Cause, truncated) ||
				observed.TestedHEAD != tested || strings.ContainsAny(observed.Cause, "\n") {
				t.Fatalf("seeded truncated row degradation: %+v", observed)
			}
		case "unit-credential":
			if observed.ArtifactStatus != runlog.ArtifactStatusInvalid || strings.Contains(observed.ArtifactCause, "ghp_") {
				t.Fatalf("credential-shaped row must degrade redacted: %+v", observed)
			}
		case "unit-legacy":
			if observed.Status != verification.ValidLocal || observed.ArtifactStatus != "" ||
				observed.Artifact != "build-log.txt" {
				t.Fatalf("legacy row compatibility: %+v", observed)
			}
		case "unit":
			if observed.Status != verification.ValidLocal || observed.ArtifactStatus != runlog.ArtifactStatusOK ||
				observed.Artifact != ref.String() || observed.RecordID != retryID {
				t.Fatalf("intact reference semantics beside malformed rows: %+v", observed)
			}
		}
	}
}

// TestPersistedMalformedArtifactReferenceKeepsFailureSemantics pins the
// supersession and recorded-failure invariants against malformed persisted
// references: a newest bound failure whose reference is malformed still
// supersedes the older intact pass with the recorded-failure semantics,
// and the malformed entry is surfaced as invalid alongside it.
func TestPersistedMalformedArtifactReferenceKeepsFailureSemantics(t *testing.T) {
	engine, task, _, _, dir := newReviewerFixture(t)
	ctx := t.Context()
	gitT(t, dir, "init", "-b", "dev")
	if err := os.WriteFile(filepath.Join(dir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "--all")
	gitT(t, dir, "commit", "-qm", "fixture")
	head := gitT(t, dir, "rev-parse", "HEAD")
	digest := strings.Repeat("a", 64)
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	logRoot := filepath.Join(t.TempDir(), "logs")
	engine.LogRoot = logRoot
	scopes := []string{"one"}
	requirements := []review.Requirement{{Kind: review.Manual, Name: "unit", Command: "make unit"}}
	record := func(request string, result verification.Result, artifact string) int64 {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
			Result: result, Scopes: scopes, ArtifactIndex: artifact}
		var err error
		if ev.Binding, err = verification.Capture(ctx, dir, digest, scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := engine.Store.AddVerification(ctx, task.ID, request, ev)
		if err != nil {
			t.Fatal(err)
		}
		return added.ID
	}
	// Ledger recency: an older bound pass with an intact reference, then a
	// newer bound failure whose persisted reference lost its filename.
	passRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 30, "pass.log", "pass\n")
	passID := record("w-unit:req-pass", verification.ResultPass, passRef)
	failRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 31, "fail.log", "failure\n")
	failID := record("w-unit:req-fail", verification.ResultFail, strings.TrimSuffix(failRef, "fail.log"))

	report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil)
	if len(report.Items) != 1 {
		t.Fatalf("report: %+v", report)
	}
	item := report.Items[0]
	if item.Status != verification.Stale || !strings.Contains(item.Cause, "recorded execution failed") ||
		item.ArtifactStatus != runlog.ArtifactStatusInvalid || !strings.Contains(item.ArtifactCause, "malformed") ||
		item.RecordID != failID || item.RecordID == passID || item.Status == verification.ValidLocal {
		t.Fatalf("malformed newest failure must keep superseding the older pass: %+v", item)
	}
	// The intact pass alongside a differently keyed execution keeps
	// resolving its own reference: the check stays scoped to the consumed
	// record.
	passEv := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit-other",
		Command: "make unit-other", Result: verification.ResultPass, Scopes: scopes, ArtifactIndex: passRef}
	var err error
	if passEv.Binding, err = verification.Capture(ctx, dir, digest, scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-pass-other", passEv); err != nil {
		t.Fatal(err)
	}
	report = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, append(requirements,
		review.Requirement{Kind: review.Manual, Name: "unit-other", Command: "make unit-other"}), nil)
	if len(report.Items) != 2 {
		t.Fatalf("report: %+v", report)
	}
	for _, observed := range report.Items {
		if observed.Identifier == "unit-other" && (observed.Status != verification.ValidLocal ||
			observed.ArtifactStatus != runlog.ArtifactStatusOK) {
			t.Fatalf("unrelated record disturbed by the malformed row: %+v", observed)
		}
	}
	// The malformed-reference classification itself: legacy opaque and
	// empty values are never malformed.
	for _, value := range []string{"", "build-log.txt", "cv-artifact:v2:t:w-1:1:1:0123456789abcdef0123456789abcdef:x.log"} {
		if malformedArtifactReference(value) {
			t.Fatalf("legacy or foreign value %q classified as malformed", value)
		}
	}
	for _, value := range []string{runlog.ArtifactRefPrefix, runlog.ArtifactRefPrefix + "t:w-1", passRef + ":extra"} {
		if !malformedArtifactReference(value) {
			t.Fatalf("malformed current-prefix value %q not classified", value)
		}
	}
}

package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

// retainFixtureArtifact retains one managed artifact for a worker turn and
// returns its reference.
func retainFixtureArtifact(t *testing.T, ctx context.Context, logRoot string, task store.Task, workerID string, turnID int64, name, content string) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	ref, err := runlog.RetainArtifact(logRoot, task, workerID, turnID, name, file)
	if err != nil {
		t.Fatal(err)
	}
	return ref.String()
}

func TestManagedArtifactResolutionBinding(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	logRoot := filepath.Join(root, "logs")
	task := store.Task{ID: "t-fix", Repo: "testorg/project", IssueNumber: 7}
	ref := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 5, "report.log", "evidence\n")

	if got := resolveManagedArtifact(ctx, logRoot, task, ref, "w-unit"); got.Status != runlog.ArtifactStatusOK {
		t.Fatalf("intact entry: %+v", got)
	}
	// Legacy artifact_index values stay opaque: no status, no effect.
	if got := resolveManagedArtifact(ctx, logRoot, task, "build-log.txt", "w-unit"); got.Status != "" {
		t.Fatalf("legacy reference: %+v", got)
	}
	// Cross-task references are refused, not resolved.
	other := task
	other.ID = "t-other"
	if got := resolveManagedArtifact(ctx, logRoot, other, ref, "w-unit"); got.Status != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.Cause, "another task") {
		t.Fatalf("cross-task reference: %+v", got)
	}
	// A reference bound to another worker is not reusable as this
	// record's proof.
	if got := resolveManagedArtifact(ctx, logRoot, task, ref, "w-peer"); got.Status != runlog.ArtifactStatusInvalid ||
		!strings.Contains(got.Cause, "another worker") {
		t.Fatalf("worker mismatch: %+v", got)
	}
	// A replaced or removed entry resolves as missing/invalid evidence.
	managed := filepath.Join(logRoot, "testorg__project", "issue-7", "artifacts", "w-unit", "5", "report.log")
	if err := os.WriteFile(managed, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveManagedArtifact(ctx, logRoot, task, ref, "w-unit"); got.Status != runlog.ArtifactStatusInvalid {
		t.Fatalf("replaced entry: %+v", got)
	}
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if got := resolveManagedArtifact(ctx, logRoot, task, ref, "w-unit"); got.Status != runlog.ArtifactStatusMissing {
		t.Fatalf("removed entry: %+v", got)
	}
	if got := resolveManagedArtifact(ctx, "", task, ref, "w-unit"); got.Status != runlog.ArtifactStatusMissing {
		t.Fatalf("unavailable log scope: %+v", got)
	}
}

func TestCandidateVerificationManagedArtifactDegradation(t *testing.T) {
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
	ref := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 5, "unit.log", "unit output\n")
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: scopes, ArtifactIndex: ref}
	var err error
	if ev.Binding, err = verification.Capture(ctx, dir, digest, scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-ok", ev); err != nil {
		t.Fatal(err)
	}
	requirements := []review.Requirement{{Kind: review.Manual, Name: "unit", Command: "make unit"}}

	report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil)
	if len(report.Items) != 1 {
		t.Fatalf("report: %+v", report)
	}
	item := report.Items[0]
	if item.Status != verification.ValidLocal || item.ArtifactStatus != runlog.ArtifactStatusOK ||
		item.TestedHEAD != head || item.RecordID == 0 {
		t.Fatalf("intact managed artifact: %+v", item)
	}

	// A replaced managed entry is missing evidence, never eligible proof;
	// the concrete entry and the candidate binding stay visible.
	managed := filepath.Join(logRoot, "testorg__project", "issue-7", "artifacts", "w-unit", "5", "unit.log")
	if err := os.WriteFile(managed, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items[0]
	if item.Status != verification.Missing || item.ArtifactStatus != runlog.ArtifactStatusInvalid ||
		!strings.Contains(item.Cause, "size") || !strings.Contains(item.Cause, ref) ||
		item.TestedHEAD != head {
		t.Fatalf("replaced artifact: %+v", item)
	}

	// Legacy artifact_index values keep the historical semantics: opaque
	// metadata with no effect on validity.
	legacy := ev
	legacy.ArtifactIndex = "build-log.txt"
	legacy.Binding, err = verification.Capture(ctx, dir, digest, scopes)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-legacy", legacy); err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items[0]
	if item.Status != verification.ValidLocal || item.ArtifactStatus != "" || item.Artifact != "build-log.txt" {
		t.Fatalf("legacy artifact semantics: %+v", item)
	}

	// A failed recorded run still supersedes older runs (existing
	// semantics), and its managed artifact resolution is surfaced.
	failRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 6, "fail.log", "failure output\n")
	fail := ev
	fail.Result = verification.ResultFail
	fail.ArtifactIndex = failRef
	fail.Binding, err = verification.Capture(ctx, dir, digest, scopes)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-fail", fail); err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items[0]
	if item.Status != verification.Stale || !strings.Contains(item.Cause, "recorded execution failed") ||
		item.ArtifactStatus != runlog.ArtifactStatusOK {
		t.Fatalf("failed execution semantics: %+v", item)
	}
}

func TestWorkerVerificationWakeArtifactAndRunID(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.\n\n## Verification\n\n- Manual: unit | make unit\n")
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = filepath.Join(root, "logs")
		h.c.config.VerificationIssueDigest = digest
	})
	logRoot := h.c.config.LogRoot

	ref := retainFixtureArtifact(t, t.Context(), logRoot, h.task, "w-unit", 77, "unit.log", "unit output\n")
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: ref}
	var err error
	if ev.Binding, err = verification.Capture(t.Context(), wsDir, digest, ev.Scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-unit:req-ok", ev); err != nil {
		t.Fatal(err)
	}
	// A failed worker with a managed artifact whose entry went missing.
	missing := retainFixtureArtifact(t, t.Context(), logRoot, h.task, "w-miss", 78, "diag.log", "diagnostics\n")
	missingEv := ev
	missingEv.Identifier, missingEv.ArtifactIndex = "diag", missing
	missingEv.Scopes = []string{"one"}
	missingEv.Binding, err = verification.Capture(t.Context(), wsDir, digest, missingEv.Scopes)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-miss:req-diag", missingEv); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", "w-miss", "78", "diag.log")
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	// A failed worker citing a legacy artifact index keeps the historical
	// opaque behavior.
	legacyEv := ev
	legacyEv.Identifier, legacyEv.ArtifactIndex = "legacy", "build-log.txt"
	legacyEv.Binding, err = verification.Capture(t.Context(), wsDir, digest, legacyEv.Scopes)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-legacy:req-old", legacyEv); err != nil {
		t.Fatal(err)
	}

	wake := h.c.workerVerificationWake([]store.ActorMessage{
		{ID: 11, Kind: "worker_finished", FromActorID: "w-unit", Payload: json.RawMessage(`{"run_id":77,"worker_id":"w-unit"}`)},
		{ID: 12, Kind: "worker_failed", FromActorID: "w-miss", Payload: json.RawMessage(`{"run_id":78}`)},
		{ID: 13, Kind: "worker_stalled", FromActorID: "w-legacy", Payload: json.RawMessage(`{"worker_id":"w-legacy"}`)},
	}, digest)
	if wake == "" {
		t.Fatal("empty wake")
	}
	for _, want := range []string{
		`"run_id":77`, ref, `"artifact_status":"ok"`, `"artifact_status":"missing"`,
		"managed artifact entry is missing", `"worker_id":"w-miss"`, `"worker_id":"w-legacy"`,
	} {
		if !strings.Contains(wake, want) {
			t.Fatalf("wake missing %q: %s", want, wake)
		}
	}
	// The stalled worker's legacy reference carries no status; its record
	// keeps the historical opaque semantics, and every finished, failed
	// and stalled worker with records stays visible.
	_, raw, _ := strings.Cut(wake, "Lead Worker verification advisory (JSON data):\n")
	line, _, _ := strings.Cut(raw, "\n")
	var advisory struct {
		Records []struct {
			WorkerID       string `json:"worker_id"`
			RunID          int64  `json:"run_id"`
			Artifact       string `json:"artifact_index"`
			ArtifactStatus string `json:"artifact_status"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(line), &advisory); err != nil {
		t.Fatalf("wake decode: %v (%s)", err, wake)
	}
	byWorker := map[string]struct {
		runID  int64
		ref    string
		status string
	}{}
	for _, record := range advisory.Records {
		byWorker[record.WorkerID] = struct {
			runID  int64
			ref    string
			status string
		}{record.RunID, record.Artifact, record.ArtifactStatus}
	}
	if unit := byWorker["w-unit"]; unit.runID != 77 || unit.ref != ref || unit.status != runlog.ArtifactStatusOK {
		t.Fatalf("w-unit observation: %+v", unit)
	}
	if miss := byWorker["w-miss"]; miss.runID != 78 || miss.status != runlog.ArtifactStatusMissing {
		t.Fatalf("w-miss observation: %+v", miss)
	}
	if legacy := byWorker["w-legacy"]; legacy.runID != 0 || legacy.ref != "build-log.txt" || legacy.status != "" {
		t.Fatalf("w-legacy observation: %+v", legacy)
	}
}

func TestWorkerVerificationWakeStaysBoundedForGBArtifacts(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.")
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = filepath.Join(root, "logs")
		h.c.config.VerificationIssueDigest = digest
	})
	logRoot := h.c.config.LogRoot

	// One gigabyte of logical evidence must not grow the injected advisory:
	// resolution checks the entry, never the content.
	const size = 1 << 30
	source := filepath.Join(t.TempDir(), "trace.bin")
	file, err := os.OpenFile(source, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("head\n"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("tail\n"), size-5); err != nil {
		t.Fatal(err)
	}
	file.Close()
	var refText string
	{
		opened, openErr := os.Open(source)
		if openErr != nil {
			t.Fatal(openErr)
		}
		ref, retainErr := runlog.RetainArtifact(logRoot, h.task, "w-unit", 90, "trace.bin", opened)
		opened.Close()
		if retainErr != nil {
			t.Fatal(retainErr)
		}
		refText = ref.String()
	}
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: refText}
	if ev.Binding, err = verification.Capture(t.Context(), wsDir, digest, ev.Scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-unit:req-huge", ev); err != nil {
		t.Fatal(err)
	}
	wake := h.c.workerVerificationWake([]store.ActorMessage{
		{ID: 20, Kind: "worker_finished", FromActorID: "w-unit", Payload: json.RawMessage(`{"run_id":90}`)},
	}, digest)
	if !strings.Contains(wake, refText) || !strings.Contains(wake, `"artifact_status":"ok"`) {
		t.Fatalf("wake lost the managed reference: %s", wake)
	}
	if len(wake) > 8192 {
		t.Fatalf("advisory grew with the artifact size: %d bytes for a 1 GiB artifact", len(wake))
	}
	t.Logf("wake advisory length for a 1 GiB artifact: %d bytes", len(wake))
}

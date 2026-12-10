package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// awaitControllerReady blocks until the harness Run loop installed its
// context, so a direct wake call never races the goroutine startup.
func awaitControllerReady(t *testing.T, h *controllerHarness) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for h.c.ctx == nil {
		if time.Now().After(deadline) {
			t.Fatal("controller Run never started")
		}
		time.Sleep(time.Millisecond)
	}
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
	failRecord, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-fail", fail)
	if err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items[0]
	if item.Status != verification.Stale || !strings.Contains(item.Cause, "recorded execution failed") ||
		item.ArtifactStatus != runlog.ArtifactStatusOK {
		t.Fatalf("failed execution semantics: %+v", item)
	}

	// A lost artifact never demotes the newest bound failure: the failed
	// result semantics stay, the concrete missing entry is reported, and
	// the older passes are not resurrected as proof.
	failEntry := filepath.Join(logRoot, "testorg__project", "issue-7", "artifacts", "w-unit", "6", "fail.log")
	if err := os.Remove(failEntry); err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items[0]
	if item.Status != verification.Stale || !strings.Contains(item.Cause, "recorded execution failed") ||
		item.Status == verification.ValidLocal || item.ArtifactStatus != runlog.ArtifactStatusMissing ||
		!strings.Contains(item.ArtifactCause, failRef) || item.RecordID != failRecord.ID {
		t.Fatalf("lost-artifact failure must keep superseding the older passes: %+v", item)
	}
}

// TestCandidateVerificationSupersessionIndependentOfArtifactAvailability
// pins the recency fix: which recorded run supersedes another for one
// execution follows the matching command, scopes and candidate binding and
// never the availability of the managed artifact. A lost artifact is
// reported as missing evidence on the newest bound record; it can neither
// demote a known newer failure nor resurrect an older proof.
func TestCandidateVerificationSupersessionIndependentOfArtifactAvailability(t *testing.T) {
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
	otherDigest := strings.Repeat("b", 64)
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	logRoot := filepath.Join(t.TempDir(), "logs")
	engine.LogRoot = logRoot
	scopes := []string{"one"}

	// Three executions with the same candidate, command shape and scopes
	// but distinct identifiers, so each exercises its own selection.
	identifiers := []string{"unit-a", "unit-b", "unit-c"}
	var requirements []review.Requirement
	for _, name := range identifiers {
		requirements = append(requirements, review.Requirement{Kind: review.Manual, Name: name, Command: "make " + name})
	}
	record := func(request, name string, result verification.Result, artifact, issueDigest string) int64 {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: name, Command: "make " + name,
			Result: result, Scopes: scopes, ArtifactIndex: artifact}
		var err error
		if ev.Binding, err = verification.Capture(ctx, dir, issueDigest, scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := engine.Store.AddVerification(ctx, task.ID, request, ev)
		if err != nil {
			t.Fatal(err)
		}
		return added.ID
	}
	item := func(name string) candidateVerificationItem {
		t.Helper()
		items := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items
		for _, observed := range items {
			if observed.Identifier == name {
				return observed
			}
		}
		t.Fatalf("execution %s missing from the report: %+v", name, items)
		return candidateVerificationItem{}
	}
	entry := func(worker string, turn int64, name string) string {
		return filepath.Join(logRoot, "testorg__project", "issue-7", "artifacts", worker, strconv.FormatInt(turn, 10), name)
	}

	// unit-a: same candidate, same command and same scopes; an old bound
	// pass, then the newest bound failure whose artifact later vanishes.
	record("w-unit:req-a-pass", identifiers[0], verification.ResultPass,
		retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 10, "old-a.log", "old pass\n"), digest)
	failRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 11, "fail-a.log", "failure\n")
	failID := record("w-unit:req-a-fail", identifiers[0], verification.ResultFail, failRef, digest)
	if got := item(identifiers[0]); got.Status != verification.Stale ||
		!strings.Contains(got.Cause, "recorded execution failed") ||
		got.ArtifactStatus != runlog.ArtifactStatusOK || got.RecordID != failID {
		t.Fatalf("intact newest failure: %+v", got)
	}
	if err := os.Remove(entry("w-unit", 11, "fail-a.log")); err != nil {
		t.Fatal(err)
	}
	got := item(identifiers[0])
	if got.Status != verification.Stale || !strings.Contains(got.Cause, "recorded execution failed") ||
		got.Status == verification.ValidLocal || got.ArtifactStatus != runlog.ArtifactStatusMissing ||
		!strings.Contains(got.ArtifactCause, failRef) || got.RecordID != failID {
		t.Fatalf("lost-artifact failure must keep superseding the older pass: %+v", got)
	}

	// unit-b: a lost artifact on the newest bound pass is missing
	// necessary evidence: it stays the selected run and degrades to
	// MISSING instead of resurrecting the older intact pass. The intact
	// pass is recorded first, so the deleted-artifact pass holds the
	// newest ledger position.
	record("w-unit:req-b-old", identifiers[1], verification.ResultPass,
		retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 12, "old-b.log", "old pass\n"), digest)
	newID := record("w-unit:req-b-new", identifiers[1], verification.ResultPass,
		retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 13, "new-b.log", "new pass\n"), digest)
	if err := os.Remove(entry("w-unit", 13, "new-b.log")); err != nil {
		t.Fatal(err)
	}
	if got := item(identifiers[1]); got.Status != verification.Missing ||
		got.ArtifactStatus != runlog.ArtifactStatusMissing || got.RecordID != newID ||
		got.Status == verification.ValidLocal {
		t.Fatalf("lost-artifact newest pass must keep superseding the older proof: %+v", got)
	}

	// unit-c: a newest run bound to a different Issue snapshot stays
	// unbound for this candidate and never suppresses the older bound
	// pass; the historical differently-bound rule is preserved.
	boundID := record("w-unit:req-c-pass", identifiers[2], verification.ResultPass, "", digest)
	staleID := record("w-unit:req-c-fail", identifiers[2], verification.ResultFail, "", otherDigest)
	got = item(identifiers[2])
	if got.Status != verification.ValidLocal || got.RecordID != boundID || got.RecordID == staleID {
		t.Fatalf("differently-bound newest failure must not suppress the older bound pass: %+v", got)
	}

	// Every execution reports exactly once, and no execution resolves to
	// an obsolete VALID_LOCAL proof in the lost-artifact scenarios.
	items := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil).Items
	if len(items) != len(identifiers) {
		t.Fatalf("report carries %d items, want one per execution: %+v", len(items), items)
	}
	for _, observed := range items {
		if observed.Identifier == identifiers[0] && observed.Status == verification.ValidLocal {
			t.Fatalf("older pass resurrected behind the newest bound failure: %+v", observed)
		}
		if observed.Identifier == identifiers[1] && observed.Status == verification.ValidLocal {
			t.Fatalf("older pass resurrected behind the newest missing pass: %+v", observed)
		}
	}
}

// TestCandidateVerificationBoundReplacesNewerUnboundPlaceholder pins the
// slot-state fix: once a bound record replaces the newer unbound placeholder
// of one execution, the slot is bound and no still-older bound record may
// replace it again. Ordering: oldest matching bound pass, then a matching
// bound failure whose requested artifact went missing, then a newest
// differently-bound record of the same execution — the middle failure must
// win and the oldest pass must stay suppressed.
func TestCandidateVerificationBoundReplacesNewerUnboundPlaceholder(t *testing.T) {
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
	otherDigest := strings.Repeat("b", 64)
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	logRoot := filepath.Join(t.TempDir(), "logs")
	engine.LogRoot = logRoot
	scopes := []string{"one"}
	requirements := []review.Requirement{{Kind: review.Manual, Name: "unit", Command: "make unit"}}
	record := func(request string, result verification.Result, artifact, issueDigest string) int64 {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
			Result: result, Scopes: scopes, ArtifactIndex: artifact}
		var err error
		if ev.Binding, err = verification.Capture(ctx, dir, issueDigest, scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := engine.Store.AddVerification(ctx, task.ID, request, ev)
		if err != nil {
			t.Fatal(err)
		}
		return added.ID
	}
	// Ledger order defines recency: the oldest bound pass, then the bound
	// failure whose managed entry later vanishes, then the newest
	// differently-bound record of the same execution.
	passID := record("w-unit:req-pass", verification.ResultPass,
		retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 20, "pass.log", "pass\n"), digest)
	failRef := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 21, "fail.log", "failure\n")
	failID := record("w-unit:req-fail", verification.ResultFail, failRef, digest)
	record("w-unit:req-other", verification.ResultFail, "", otherDigest)
	if err := os.Remove(filepath.Join(logRoot, "testorg__project", "issue-7", "artifacts", "w-unit", "21", "fail.log")); err != nil {
		t.Fatal(err)
	}
	report := engine.observeCandidateVerification(ctx, task.ID, dir, candidate, requirements, nil)
	if len(report.Items) != 1 {
		t.Fatalf("report: %+v", report)
	}
	item := report.Items[0]
	if item.Status != verification.Stale || !strings.Contains(item.Cause, "recorded execution failed") ||
		item.ArtifactStatus != runlog.ArtifactStatusMissing || !strings.Contains(item.ArtifactCause, failRef) ||
		item.RecordID != failID || item.RecordID == passID || item.Status == verification.ValidLocal {
		t.Fatalf("middle bound failure must win over the placeholder and the older pass: %+v", item)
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
	awaitControllerReady(t, h)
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
		// The advisory tail keeps binding distinct from reusable status and
		// scopes artifact_status to managed references, so legacy and
		// absent indexes keep the recorded binding and pass result.
		"the recorded result is a pass", "additionally needs artifact_status ok",
		"legacy or absent artifact_index keeps its recorded binding and pass result",
		"stays unproven even when bound to the current HEAD",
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
	awaitControllerReady(t, h)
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

// TestWorkerArtifactWakeListsRetainedRefsByExactRun pins the discovery path
// of the completion/failure handoff: one bounded artifact page per delivered
// exact (worker, run) pair — including several runs of the same Worker in one
// delivered batch — with cross-task isolation, a missing entry reported
// unproven with a bounded cause, a truncated page with an exact-run
// continuation, and a size independent of the retained contents.
func TestWorkerArtifactWakeListsRetainedRefsByExactRun(t *testing.T) {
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
	awaitControllerReady(t, h)
	logRoot := h.c.config.LogRoot
	ctx := t.Context()

	// Run 77 of w-a retains six entries: the bounded first page carries
	// four and reports the continuation.
	for i := 1; i <= 6; i++ {
		retainFixtureArtifact(t, ctx, logRoot, h.task, "w-a", 77, fmt.Sprintf("file-%02d.txt", i), "small\n")
	}
	// Run 78 of w-b retains one sparse 1 GiB artifact: the wake size must
	// stay independent of the retained contents.
	const size = 1 << 30
	sparse := filepath.Join(t.TempDir(), "sparse.bin")
	file, err := os.OpenFile(sparse, os.O_WRONLY|os.O_CREATE, 0o600)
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
	sparseRef, err := runlog.RetainArtifact(logRoot, h.task, "w-b", 78, "sparse.bin", func() *os.File {
		opened, err := os.Open(sparse)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { opened.Close() })
		return opened
	}())
	if err != nil || sparseRef.Size != size {
		t.Fatalf("sparse retention: %+v (%v)", sparseRef, err)
	}
	// Run 79 of w-c retained an entry that became unreadable: it lists,
	// but resolves unproven with a bounded cause. Run 80 of w-d retained
	// an entry that later vanished: a vanished entry lists as absent and
	// is never proof.
	brokenRef := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-c", 79, "diag.log", "diagnostics\n")
	managed := filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", "w-c", "79", "diag.log")
	if err := os.Chmod(managed, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(managed, 0o600) })
	retainFixtureArtifact(t, ctx, logRoot, h.task, "w-d", 80, "gone.log", "gone\n")
	gone := filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", "w-d", "80", "gone.log")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// Another task retains an artifact under the same (worker, run) pair;
	// discovery for this task must never surface it.
	otherTask := h.task
	otherTask.ID = "t-cross-task"
	otherTask.IssueNumber = 999
	crossRef := retainFixtureArtifact(t, ctx, logRoot, otherTask, "w-a", 77, "cross.txt", "other task\n")

	wake := h.c.workerArtifactWake([]store.ActorMessage{
		{ID: 11, Kind: "worker_finished", FromActorID: "w-a", Payload: json.RawMessage(`{"run_id":77}`)},
		{ID: 12, Kind: "worker_finished", FromActorID: "w-a", Payload: json.RawMessage(`{"run_id":77}`)},
		{ID: 13, Kind: "worker_finished", FromActorID: "w-b", Payload: json.RawMessage(`{"run_id":78}`)},
		{ID: 14, Kind: "worker_failed", FromActorID: "w-c", Payload: json.RawMessage(`{"run_id":79}`)},
		{ID: 15, Kind: "worker_stalled", FromActorID: "w-d", Payload: json.RawMessage(`{"run_id":80}`)},
	})
	if !strings.HasPrefix(wake, "\n\nLead Worker retained artifacts (JSON data):\n") {
		t.Fatalf("wake shape: %q", wake)
	}
	_, raw, _ := strings.Cut(wake, "Lead Worker retained artifacts (JSON data):\n")
	line, guidance, _ := strings.Cut(raw, "\n")
	var payload struct {
		RunsTruncated bool `json:"runs_truncated"`
		RunArtifacts  []struct {
			WorkerID  string `json:"worker_id"`
			RunID     int64  `json:"run_id"`
			Truncated bool   `json:"truncated"`
			Cause     string `json:"cause"`
			Artifacts []struct {
				Reference string `json:"reference"`
				Name      string `json:"name"`
				Size      int64  `json:"size"`
				Status    string `json:"status"`
				Cause     string `json:"cause"`
			} `json:"artifacts"`
		} `json:"run_artifacts"`
	}
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		t.Fatalf("wake decode: %v (%s)", err, wake)
	}
	if payload.RunsTruncated || len(payload.RunArtifacts) != 4 {
		t.Fatalf("wake payload: %+v", payload)
	}
	for _, run := range payload.RunArtifacts {
		if strings.ContainsAny(run.Cause, "\n\r") || len(run.Cause) > 512 {
			t.Fatalf("run cause is not a bounded single line: %q", run.Cause)
		}
		for _, entry := range run.Artifacts {
			if strings.ContainsAny(entry.Cause, "\n\r") || len(entry.Cause) > 512 {
				t.Fatalf("entry cause is not a bounded single line: %q", entry.Cause)
			}
		}
	}
	page := func(worker string, runID int64) struct {
		Truncated bool
		Names     []string
		Statuses  []string
	} {
		for _, run := range payload.RunArtifacts {
			if run.WorkerID == worker && run.RunID == runID {
				names := make([]string, 0, len(run.Artifacts))
				statuses := make([]string, 0, len(run.Artifacts))
				for _, entry := range run.Artifacts {
					names = append(names, entry.Name)
					statuses = append(statuses, entry.Status)
				}
				return struct {
					Truncated bool
					Names     []string
					Statuses  []string
				}{run.Truncated, names, statuses}
			}
		}
		return struct {
			Truncated bool
			Names     []string
			Statuses  []string
		}{}
	}
	// The duplicated event for run 77 deduplicates into one page, bounded
	// to the first four entries with the continuation reported.
	a := page("w-a", 77)
	if !a.Truncated || len(a.Names) != workerArtifactWakePage {
		t.Fatalf("w-a page: truncated=%t names=%v", a.Truncated, a.Names)
	}
	for i, want := range []string{"file-01.txt", "file-02.txt", "file-03.txt", "file-04.txt"} {
		if a.Names[i] != want || a.Statuses[i] != runlog.ArtifactStatusOK {
			t.Fatalf("w-a entry %d: %v %v", i, a.Names[i], a.Statuses[i])
		}
	}
	if !strings.Contains(guidance, "cv-worker artifacts WORKER_ID --run-id RUN_ID") ||
		!strings.Contains(guidance, "cv-worker artifact-get --ref REF") {
		t.Fatalf("guidance lost the exact-run continuation and reference read: %q", guidance)
	}
	// The sparse 1 GiB entry resolves ok: discovery is metadata only.
	b := page("w-b", 78)
	if b.Truncated || len(b.Names) != 1 || b.Names[0] != "sparse.bin" ||
		b.Statuses[0] != runlog.ArtifactStatusOK {
		t.Fatalf("w-b page: %+v", b)
	}
	if ref, _ := runlog.ParseArtifactRef(payload.RunArtifacts[1].Artifacts[0].Reference); ref != sparseRef {
		t.Fatalf("sparse reference mismatch: %+v vs %+v", payload.RunArtifacts[1].Artifacts[0].Reference, sparseRef)
	}
	// The unreadable entry stays unproven with its bounded cause naming
	// the exact reference.
	c := page("w-c", 79)
	if c.Truncated || len(c.Names) != 1 || c.Statuses[0] != runlog.ArtifactStatusInvalid ||
		!strings.Contains(payload.RunArtifacts[2].Artifacts[0].Cause, brokenRef) {
		t.Fatalf("w-c page: %+v", payload.RunArtifacts[2])
	}
	// The vanished entry is absent from discovery and therefore never
	// proof; its exact reference stays readable from the retention receipt.
	d := page("w-d", 80)
	if d.Truncated || len(d.Names) != 0 {
		t.Fatalf("w-d page: %+v", payload.RunArtifacts[3])
	}
	// Cross-task entries are never discoverable from this task's wake.
	if strings.Contains(wake, crossRef) {
		t.Fatalf("wake leaked another task's artifact: %s", wake)
	}
	// The wake size is independent of the retained contents: a 1 GiB
	// sparse artifact adds only its reference text.
	if len(wake) > 8192 {
		t.Fatalf("artifact wake grew with the retained contents: %d bytes", len(wake))
	}
	t.Logf("artifact wake length with six small entries and a 1 GiB sparse artifact: %d bytes", len(wake))
}

// TestWorkerVerificationWakeBatchedRunsDoNotRelabel pins the exact-run
// labeling fix: a managed artifact reference is the authoritative (worker,
// run) pair of its record; a record without one stays unlabeled when several
// runs of the same Worker were batched, and legacy history is never
// relabeled as belonging to a newer turn.
func TestWorkerVerificationWakeBatchedRunsDoNotRelabel(t *testing.T) {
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
	awaitControllerReady(t, h)
	logRoot := h.c.config.LogRoot
	ctx := t.Context()

	record := func(worker, request, identifier, artifact string) string {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: identifier, Command: "make unit",
			Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: artifact}
		var err error
		if ev.Binding, err = verification.Capture(ctx, wsDir, digest, ev.Scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := h.db.AddVerification(h.ctx, h.task.ID, worker+":"+request, ev)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"record_id":%d,"worker_id":%q}`, added.ID, worker)
	}
	pinnedDelivered := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-1", 5, "unit-5.log", "run five\n")
	pinnedOlder := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-1", 3, "unit-3.log", "run three\n")
	foreignWorker := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-2", 5, "unit-w2.log", "run w2 five\n")
	for _, tc := range []struct{ name, worker, request, artifact string }{
		{"pinned delivered run", "w-1", "req-a", pinnedDelivered},
		{"pinned older undelivered run", "w-1", "req-b", pinnedOlder},
		{"legacy opaque index", "w-1", "req-c", "build-log.txt"},
		{"foreign worker artifact", "w-1", "req-d", foreignWorker},
		{"no artifact", "w-1", "req-e", ""},
		{"w-2 no artifact", "w-2", "req-f", ""},
	} {
		record(tc.worker, tc.request, tc.name, tc.artifact)
	}
	wake := h.c.workerVerificationWake([]store.ActorMessage{
		{ID: 21, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":5}`)},
		{ID: 22, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":7}`)},
		{ID: 23, Kind: "worker_failed", FromActorID: "w-2", Payload: json.RawMessage(`{"run_id":9}`)},
	}, digest)
	_, raw, _ := strings.Cut(wake, "Lead Worker verification advisory (JSON data):\n")
	line, _, _ := strings.Cut(raw, "\n")
	var advisory struct {
		Runs []struct {
			WorkerID string `json:"worker_id"`
			RunID    int64  `json:"run_id"`
		} `json:"runs"`
		Records []struct {
			RecordID int64  `json:"record_id"`
			WorkerID string `json:"worker_id"`
			RunID    int64  `json:"run_id"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(line), &advisory); err != nil {
		t.Fatalf("wake decode: %v (%s)", err, wake)
	}
	if len(advisory.Runs) != 3 {
		t.Fatalf("delivered runs: %+v", advisory.Runs)
	}
	delivered := []struct {
		WorkerID string
		RunID    int64
	}{{"w-1", 5}, {"w-1", 7}, {"w-2", 9}}
	for _, want := range delivered {
		found := false
		for _, run := range advisory.Runs {
			if run.WorkerID == want.WorkerID && run.RunID == want.RunID {
				found = true
			}
		}
		if !found {
			t.Fatalf("delivered runs lost %v: %+v", want, advisory.Runs)
		}
	}
	byRecord := map[string]int64{}
	for _, rec := range advisory.Records {
		byRecord[fmt.Sprintf("%s:%d", rec.WorkerID, rec.RecordID)] = rec.RunID
	}
	if len(byRecord) != 6 {
		t.Fatalf("records: %+v", advisory.Records)
	}
	records, err := h.db.ListVerification(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	type idKey struct {
		worker   string
		identity string
	}
	ids := map[idKey]int64{}
	for _, rec := range records {
		worker, _, _ := strings.Cut(rec.RequestID, ":")
		ids[idKey{worker, rec.Evidence.Identifier}] = rec.ID
	}
	expect := map[idKey]int64{
		{"w-1", "pinned delivered run"}:         5, // artifact pins its exact delivered run
		{"w-1", "pinned older undelivered run"}: 3, // history keeps its own turn
		{"w-1", "legacy opaque index"}:          0, // the ledger cannot attribute it
		{"w-1", "foreign worker artifact"}:      0, // another worker's reference binds elsewhere
		{"w-1", "no artifact"}:                  0, // unbound record stays unlabeled
		{"w-2", "w-2 no artifact"}:              0, // unbound even with a single delivered run
	}
	for key, want := range expect {
		if got := byRecord[fmt.Sprintf("%s:%d", key.worker, ids[key])]; got != want {
			t.Fatalf("%s %v: run label %d, want %d (records %+v)", key.worker, key.identity, got, want, advisory.Records)
		}
	}
}

// TestWorkerVerificationWakeUnboundRecordStaysUnlabeled pins the focused
// regression: an older unbound record and a brand-new single-run completion
// ride one delivery, and neither acquires the delivered run label. Only a
// managed reference bound to this task and Worker names a run; the delivered
// pairs stay advisory context for exact reads.
func TestWorkerVerificationWakeUnboundRecordStaysUnlabeled(t *testing.T) {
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
	awaitControllerReady(t, h)
	logRoot := h.c.config.LogRoot
	ctx := t.Context()
	record := func(worker, request, identifier, artifact string) int64 {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: identifier, Command: "make unit",
			Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: artifact}
		var err error
		if ev.Binding, err = verification.Capture(ctx, wsDir, digest, ev.Scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := h.db.AddVerification(h.ctx, h.task.ID, worker+":"+request, ev)
		if err != nil {
			t.Fatal(err)
		}
		return added.ID
	}
	// An older unbound record from a previous run of the same Worker.
	oldID := record("w-1", "req-old", "older unbound", "")
	// The new completion's record is unbound too; a sibling record cites a
	// managed reference bound to this task, Worker and producing turn.
	newID := record("w-1", "req-new", "newer unbound", "")
	pinned := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-1", 12, "unit-12.log", "run twelve\n")
	pinnedID := record("w-1", "req-pinned", "newer pinned", pinned)

	// A new single-run completion for the same Worker.
	wake := h.c.workerVerificationWake([]store.ActorMessage{
		{ID: 41, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":12}`)},
	}, digest)
	_, raw, _ := strings.Cut(wake, "Lead Worker verification advisory (JSON data):\n")
	line, _, _ := strings.Cut(raw, "\n")
	var advisory struct {
		Runs []struct {
			WorkerID string `json:"worker_id"`
			RunID    int64  `json:"run_id"`
		} `json:"runs"`
		Records []struct {
			RecordID int64  `json:"record_id"`
			WorkerID string `json:"worker_id"`
			RunID    int64  `json:"run_id"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(line), &advisory); err != nil {
		t.Fatalf("wake decode: %v (%s)", err, wake)
	}
	// The delivered pair stays advisory context.
	if len(advisory.Runs) != 1 || advisory.Runs[0].WorkerID != "w-1" || advisory.Runs[0].RunID != 12 {
		t.Fatalf("delivered runs: %+v", advisory.Runs)
	}
	labels := map[int64]int64{}
	for _, rec := range advisory.Records {
		labels[rec.RecordID] = rec.RunID
	}
	for _, tc := range []struct {
		name string
		id   int64
		want int64
	}{{"older unbound", oldID, 0}, {"newer unbound", newID, 0}, {"newer pinned", pinnedID, 12}} {
		if got := labels[tc.id]; got != tc.want {
			t.Fatalf("%s record: run label %d, want %d (records %+v)", tc.name, got, tc.want, advisory.Records)
		}
	}
	// A cross-task managed reference must not lend this Worker its run
	// number either.
	crossTask := h.task
	crossTask.ID = "t-cross"
	crossTask.IssueNumber = 42
	crossRef := retainFixtureArtifact(t, ctx, logRoot, crossTask, "w-1", 12, "cross.log", "other task\n")
	crossID := record("w-1", "req-cross", "cross task pinned", crossRef)
	wake = h.c.workerVerificationWake([]store.ActorMessage{
		{ID: 42, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":12}`)},
	}, digest)
	_, raw, _ = strings.Cut(wake, "Lead Worker verification advisory (JSON data):\n")
	line, _, _ = strings.Cut(raw, "\n")
	advisory.Records = nil
	if err := json.Unmarshal([]byte(line), &advisory); err != nil {
		t.Fatalf("cross-task wake decode: %v (%s)", err, wake)
	}
	for _, rec := range advisory.Records {
		if rec.RecordID == crossID && rec.RunID != 0 {
			t.Fatalf("cross-task reference lent run %d to this task's record", rec.RunID)
		}
	}
}

// TestWorkerArtifactWakeDiscoveryFailureStaysBounded pins the failure paths:
// an unavailable log root degrades discovery to one bounded redacted cause
// with a usable next action instead of failing the wake or inventing refs.
func TestWorkerArtifactWakeDiscoveryFailureStaysBounded(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.")
	unavailable := filepath.Join(root, "log-root-file")
	if err := os.WriteFile(unavailable, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		logRoot   string
		wantCause string
	}{{"log root is a file", unavailable, "managed artifact discovery failed"},
		{"log root is empty", "", "managed artifact discovery is unavailable"}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
				h.c.config.Workspace = Workspace{Dir: wsDir}
				h.c.config.LogRoot = tc.logRoot
				h.c.config.VerificationIssueDigest = digest
			})
			awaitControllerReady(t, h)
			wake := h.c.workerArtifactWake([]store.ActorMessage{
				{ID: 31, Kind: "worker_failed", FromActorID: "w-a", Payload: json.RawMessage(`{"run_id":77}`)},
				{ID: 32, Kind: "worker_failed", FromActorID: "w-b", Payload: json.RawMessage(`{"run_id":78}`)},
			})
			if !strings.Contains(wake, tc.wantCause) {
				t.Fatalf("%s wake lost the bounded cause: %s", tc.name, wake)
			}
			// F6: an unavailable root renders only recovery for the root
			// itself — no read, listing or rerun guidance against the same
			// closed root, no raw log-root path leak.
			if !strings.Contains(wake, "restore the log root") || !strings.Contains(wake, "keep the evidence missing") {
				t.Fatalf("%s wake lost the root recovery: %s", tc.name, wake)
			}
			if strings.Contains(wake, "cv-worker artifact") || strings.Contains(wake, "rerun the execution") {
				t.Fatalf("%s wake directs to reads or reruns against the unavailable root: %s", tc.name, wake)
			}
			if strings.Contains(wake, unavailable) {
				t.Fatalf("%s wake leaked the unavailable log root path: %s", tc.name, wake)
			}
			if tc.logRoot != "" && !strings.Contains(wake, "cannot open the log root") {
				t.Fatalf("%s wake lost the root-open cause: %s", tc.name, wake)
			}
			if strings.Contains(wake, "list exactly with cv-worker artifacts w-a --run-id 77") {
				t.Fatalf("%s wake directs to listing the unavailable root: %s", tc.name, wake)
			}
			if strings.Contains(wake, `"reference"`) {
				t.Fatalf("%s wake invented references: %s", tc.name, wake)
			}
			for _, line := range strings.Split(strings.TrimPrefix(wake, "\n\n"), "\n") {
				if line != "" && len(line) > 2048 {
					t.Fatalf("%s wake line exceeded the bound: %d bytes", tc.name, len(line))
				}
			}
		})
	}
	// A log root path carrying a credential must not leak it through the
	// discovery failure cause: the advisory keeps one redacted line.
	secret := "ghp_fixtureSecretToken123456789"
	leaky := filepath.Join(root, secret)
	if err := os.WriteFile(leaky, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = leaky
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	wake := h.c.workerArtifactWake([]store.ActorMessage{
		{ID: 33, Kind: "worker_failed", FromActorID: "w-a", Payload: json.RawMessage(`{"run_id":77}`)},
	})
	if strings.Contains(wake, secret) {
		t.Fatalf("wake leaked the credential: %s", wake)
	}
	if !strings.Contains(wake, "managed artifact discovery failed") {
		t.Fatalf("redacted wake lost the cause: %s", wake)
	}
	// The classified root failure keeps the concrete errno cause and renders
	// only recovery for the root itself: never reads or listings against the
	// same closed root.
	if !strings.Contains(wake, "cannot open the log root") || !strings.Contains(wake, "restore the log root") {
		t.Fatalf("redacted wake lost the root-open cause and recovery: %s", wake)
	}
	if strings.Contains(wake, "cv-worker artifact") || strings.Contains(wake, "list exactly with cv-worker artifacts w-a --run-id 77") {
		t.Fatalf("redacted wake directs to reads against the unavailable root: %s", wake)
	}
}

// TestWorkerArtifactWakeGuidanceTracksRootAvailability pins the guidance
// selection: a reachable root keeps the normal read, exact-run paging and
// rerun guidance (including on ordinary per-run failures, whose discovery
// flag stays off), while the classified root failure — a log root that is
// not configured, or an on-disk regular file standing in for any persistent
// open failure — turns the one shared decision: the full composed wake renders
// only the recovery for the root itself, and the artifact section stays
// machine-readable observations without a duplicate root tail.
func TestWorkerArtifactWakeGuidanceTracksRootAvailability(t *testing.T) {
	// The reachable-root section tail keeps every read/page/rerun action.
	for _, want := range []string{"cv-worker artifact-get --ref REF", "cv-worker artifacts WORKER_ID --run-id RUN_ID", "rerun the execution"} {
		if !strings.Contains(workerArtifactWakeGuidance, want) {
			t.Fatalf("normal guidance lost %q", want)
		}
	}

	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.")
	messages := []store.ActorMessage{
		{ID: 51, Kind: "worker_failed", FromActorID: "w-a", Payload: json.RawMessage(`{"run_id":77}`)},
		{ID: 52, Kind: "worker_failed", FromActorID: "w-b", Payload: json.RawMessage(`{"run_id":78}`)},
	}

	// Reachable root: the wake keeps the normal guidance, and per-run
	// discovery (intact or ordinarily degraded) never raises the root flag.
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = filepath.Join(root, "logs")
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	ctx := t.Context()
	retainFixtureArtifact(t, ctx, h.c.config.LogRoot, h.task, "w-a", 77, "a.log", "a\n")
	if page := h.c.runArtifactPage(ctx, workerRunRef{WorkerID: "w-a", RunID: 77}); page.rootUnavailable {
		t.Fatalf("reachable root raised the root flag: %+v", page)
	}
	wake := h.c.workerArtifactWake(messages)
	for _, want := range []string{"cv-worker artifact-get --ref REF", "cv-worker artifacts WORKER_ID --run-id RUN_ID", "rerun the execution"} {
		if !strings.Contains(wake, want) {
			t.Fatalf("reachable wake lost %q: %s", want, wake)
		}
	}

	// Unopenable root (an on-disk regular file): every per-run page degrades
	// to the classified root cause, and the composed wake renders only the
	// one shared root recovery — the artifact section adds no duplicate tail.
	blocked := filepath.Join(root, "log-root-file")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	h = newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = blocked
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	if page := h.c.runArtifactPage(ctx, workerRunRef{WorkerID: "w-a", RunID: 77}); !page.rootUnavailable ||
		!strings.Contains(page.Cause, "cannot open the log root: not a directory") ||
		!strings.Contains(page.Cause, "restore the log root with its owner") ||
		strings.Contains(page.Cause, "cv-worker artifacts") {
		t.Fatalf("root-failed page: %+v", page)
	}
	section := h.c.workerArtifactWake(messages)
	if strings.Contains(section, "cv-worker") || strings.Contains(section, "rerun") {
		t.Fatalf("root-failed section reintroduces instructions: %s", section)
	}
	if strings.Count(section, "The task log root is unreachable") != 0 {
		t.Fatalf("root-failed section still carries its own root tail: %s", section)
	}
	wake = h.c.leadWorkerHandoff(messages, digest)
	if !strings.Contains(wake, "Restore the log root along its configuration or access path") ||
		!strings.Contains(wake, "keep the evidence missing until it is available") ||
		strings.Contains(wake, "cv-worker") || strings.Contains(wake, "rerun the execution") {
		t.Fatalf("root-failed wake lost the one shared root recovery: %s", wake)
	}
	for _, line := range strings.Split(strings.TrimPrefix(wake, "\n\n"), "\n") {
		if line != "" && len(line) > 2048 {
			t.Fatalf("wake line exceeded the bound: %d bytes", len(line))
		}
	}
	if strings.Count(wake, "Restore the log root along its configuration or access path") != 1 {
		t.Fatalf("composed wake duplicates the root recovery: %s", wake)
	}

	// Unconfigured root: the wake cause offers only the configuration-path
	// recovery, never a read of the same missing root.
	h = newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = ""
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	wake = h.c.leadWorkerHandoff(messages, digest)
	if !strings.Contains(wake, "managed artifact discovery is unavailable: log root is not configured") ||
		!strings.Contains(wake, "restore the log root configuration with the daemon owner") ||
		!strings.Contains(wake, "keep the evidence missing until it is available") {
		t.Fatalf("unconfigured wake lost the root recovery: %s", wake)
	}
	if strings.Contains(wake, "cv-worker artifact") || strings.Contains(wake, "read evidence by the exact references") ||
		strings.Contains(wake, `"reference"`) {
		t.Fatalf("unconfigured wake directs to reads against the missing root: %s", wake)
	}
}

// TestReviewArtifactLogRootFailureCause remaps the reviewer's F6 regression
// to this checkout: a log root that cannot be opened — an on-disk regular
// file standing in for any persistent open failure — must surface the
// concrete bounded errno cause through both the Lead/Reviewer metadata
// resolution and the direct bounded read, instead of flattening into one
// ordinary missing entry that would send consumers to list the same
// unavailable root.
func TestReviewArtifactLogRootFailureCause(t *testing.T) {
	task := store.Task{ID: "t-fixture", Repo: "test/fixture", IssueNumber: 425}
	root := filepath.Join(t.TempDir(), "logs")
	reference := retainFixtureArtifact(t, t.Context(), root, task, "w-unit", 5, "report.log", "evidence")
	unavailable := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(unavailable, []byte("regular file"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, _ := runlog.ParseArtifactRef(reference)
	resolution := resolveManagedArtifact(t.Context(), unavailable, task, reference, "w-unit")
	_, _, readErr := runlog.ReadArtifactRange(unavailable, task, ref, 0, 1)
	t.Logf("metadata=%+v direct=%v", resolution, readErr)
	if resolution.Status != runlog.ArtifactStatusMissing ||
		!strings.Contains(resolution.Cause, "not a directory") || !strings.Contains(resolution.Cause, reference) ||
		strings.Contains(resolution.Cause, unavailable) || strings.ContainsAny(resolution.Cause, "\n\r") ||
		readErr == nil || !strings.Contains(readErr.Error(), "not a directory") {
		t.Fatal("log root open failure loses the concrete cause")
	}
}

// TestResolveManagedArtifactCarriesRootClassification pins the typed root
// classification plumbing: a resolution that cannot reach the log scope at
// all — a regular file standing in for any persistent open failure, or an
// unconfigured root — keeps the evidence missing, carries the bounded redacted
// root cause with the exact reference, and exposes the classification flag for
// the shared handoff decision, while an ordinary missing entry on a reachable
// root stays flag-free.
func TestResolveManagedArtifactCarriesRootClassification(t *testing.T) {
	task := store.Task{ID: "t-fixture", Repo: "test/fixture", IssueNumber: 425}
	root := filepath.Join(t.TempDir(), "logs")
	reference := retainFixtureArtifact(t, t.Context(), root, task, "w-unit", 5, "report.log", "evidence")
	ctx := t.Context()

	if got := resolveManagedArtifact(ctx, root, task, reference, "w-unit"); got.Status != runlog.ArtifactStatusOK || got.rootUnavailable {
		t.Fatalf("reachable healthy entry: %+v", got)
	}
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("regular file"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := resolveManagedArtifact(ctx, blocked, task, reference, "w-unit")
	if got.Status != runlog.ArtifactStatusMissing || !got.rootUnavailable ||
		!strings.Contains(got.Cause, "cannot open the log root: not a directory") ||
		!strings.Contains(got.Cause, reference) || !strings.Contains(got.Cause, "evidence stays missing until the log root is available") ||
		strings.Contains(got.Cause, blocked) || strings.ContainsAny(got.Cause, "\n\r") {
		t.Fatalf("blocked root resolution: %+v", got)
	}
	if got := resolveManagedArtifact(ctx, "", task, reference, "w-unit"); got.Status != runlog.ArtifactStatusMissing || !got.rootUnavailable ||
		!strings.Contains(got.Cause, "log root is not configured") || !strings.Contains(got.Cause, reference) {
		t.Fatalf("unconfigured root resolution: %+v", got)
	}
	// An ordinary missing entry on the reachable root stays flag-free: the
	// exact-run listing and reference reads remain executable.
	if err := os.Remove(filepath.Join(root, "test__fixture", "issue-425", "artifacts", "w-unit", "5", "report.log")); err != nil {
		t.Fatal(err)
	}
	if got := resolveManagedArtifact(ctx, root, task, reference, "w-unit"); got.Status != runlog.ArtifactStatusMissing || got.rootUnavailable ||
		!strings.Contains(got.Cause, "managed artifact entry is missing") {
		t.Fatalf("ordinary missing entry: %+v", got)
	}
}

// TestLeadHandoffCompositionObservesRootFailureFromLegacyRecordOnly pins the
// discovery-skip property of the shared handoff composition: a legacy Worker
// result event without a run_id contributes no discovery read and no
// retained-artifact section, yet its bound record's resolution still observes
// the classified root failure and turns the one shared decision — so the
// guidance offers only root recovery and no section reintroduces reads,
// listings or reruns. On the reachable root the same legacy wake keeps the
// normal reporting without inventing an exact-run locator.
func TestLeadHandoffCompositionObservesRootFailureFromLegacyRecordOnly(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.")
	logRoot := filepath.Join(root, "logs")
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = logRoot
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	ref := retainFixtureArtifact(t, t.Context(), logRoot, h.task, "w-unit", 5, "unit.log", "unit output\n")
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: ref}
	var err error
	if ev.Binding, err = verification.Capture(t.Context(), wsDir, digest, ev.Scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-unit:req-ok", ev); err != nil {
		t.Fatal(err)
	}
	messages := []store.ActorMessage{
		{ID: 9, Kind: "worker_stalled", FromActorID: "w-unit", Payload: json.RawMessage(`{"worker_id":"w-unit"}`)},
	}

	// The blocked root turns the shared decision from the record resolution
	// alone: root-only recovery, no discovery section, no forbidden actions,
	// and the reuse contract qualified so no managed proof is blessed.
	if err := os.Rename(logRoot, logRoot+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logRoot, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	wake := h.c.leadWorkerHandoff(messages, digest)
	if err := os.Remove(logRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(logRoot+".saved", logRoot); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"the task log root is unreachable",
		"Restore the log root along its configuration or access path",
		ref, `"artifact_status":"missing"`, `"run_id":5`,
		"keep their proof unproven even",
	} {
		if !strings.Contains(wake, want) {
			t.Fatalf("legacy composition lost %q: %s", want, wake)
		}
	}
	for _, banned := range []string{
		"cv-worker", "Rerun anything stale", "rerun the execution", "fresh Worker turn",
		"Lead Worker retained artifacts",
	} {
		if strings.Contains(wake, banned) {
			t.Fatalf("legacy composition reintroduces %q: %s", banned, wake)
		}
	}

	// The reachable root keeps the normal legacy reporting: no exact-run
	// direction (no event carried a locator), the record stays readable by
	// its explicit reference and resolved ok with its authoritative label,
	// and no discovery section for the runless event.
	wake = h.c.leadWorkerHandoff(messages, digest)
	for _, want := range []string{
		"cv-worker artifact-get --ref REF", ref, `"artifact_status":"ok"`, `"run_id":5`,
		"Rerun anything stale", "keep the evidence missing when a rerun is blocked",
	} {
		if !strings.Contains(wake, want) {
			t.Fatalf("healthy legacy composition lost %q: %s", want, wake)
		}
	}
	for _, banned := range []string{
		"cv-worker logs", "--run-id", "--raw --offset", "Use the run_id and log_path",
		"Restore the log root along its configuration or access path",
		"log root is unreachable", "Lead Worker retained artifacts",
		"keep their proof unproven even",
	} {
		if strings.Contains(wake, banned) {
			t.Fatalf("healthy legacy composition claims or directs %q: %s", banned, wake)
		}
	}
}

// TestWorkerArtifactWakeRenderKeepsMixedObservationsDiagnosticOnly pins the
// mixed-observation render with no filesystem race: one available entry, one
// ordinary discovery failure and a root failure observed by another sub-read
// compose one section under the shared decision. Collected causes stay
// diagnostic-only (no embedded commands), the exact available entry keeps its
// metadata, and no root tail duplicates the one shared recovery; on the
// reachable decision the same observations keep the executable exact-run
// recovery, rendered centrally in the guidance.
func TestWorkerArtifactWakeRenderKeepsMixedObservationsDiagnosticOnly(t *testing.T) {
	reference := runlog.ArtifactRefPrefix + "t-fixture:w-ok:7:9:0123456789abcdef0123456789abcdef:ok.log"
	observations := workerArtifactObservations{present: true, rootUnavailable: true}
	observations.RunArtifacts = []workerRunArtifacts{
		{WorkerID: "w-ok", RunID: 7, Artifacts: []workerArtifactEntry{
			{Reference: reference, Name: "ok.log", Size: 9, Status: runlog.ArtifactStatusOK},
		}},
		{WorkerID: "w-broken", RunID: 8, Cause: "managed artifact discovery failed: runlog: invalid artifact owner identity"},
	}
	section := observations.render(true)
	for _, banned := range []string{
		"cv-worker", "rerun", "list exactly with",
		"Restore the log root along its configuration or access path",
	} {
		if strings.Contains(section, banned) {
			t.Fatalf("mixed render reintroduces or duplicates %q: %s", banned, section)
		}
	}
	for _, want := range []string{
		reference, `"status":"ok"`,
		"managed artifact discovery failed: runlog: invalid artifact owner identity",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("mixed render lost %q: %s", want, section)
		}
	}
	section = observations.render(false)
	for _, want := range []string{
		reference, `"status":"ok"`,
		"cv-worker artifact-get --ref REF", "cv-worker artifacts WORKER_ID --run-id RUN_ID",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("reachable mixed render lost %q: %s", want, section)
		}
	}
	if strings.Contains(section, "list exactly with") {
		t.Fatalf("collected cause still embeds a command: %s", section)
	}
}

// TestLeadHandoffMixedObservationsStayDiagnostic pins the end-to-end mixed
// batch through the real collection: one delivered run whose worker identity
// cannot be an artifact owner (an ordinary, deterministic discovery failure
// needing no race) and one Worker whose bound record resolves against the
// blocked root. The whole wake follows the shared decision: no command
// appears anywhere — including inside collected causes — the ordinary
// diagnostic stays bounded, and the reuse contract is qualified.
func TestLeadHandoffMixedObservationsStayDiagnostic(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	gitT(t, root, "init", "-q", "-b", "dev", wsDir)
	if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, wsDir, "add", "-A")
	gitT(t, wsDir, "commit", "-qm", "fixture")
	digest := issueReviewDigest("Fix it.")
	logRoot := filepath.Join(root, "logs")
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: wsDir}
		h.c.config.LogRoot = logRoot
		h.c.config.VerificationIssueDigest = digest
	})
	awaitControllerReady(t, h)
	ctx := t.Context()
	ref := retainFixtureArtifact(t, ctx, logRoot, h.task, "w-valid", 5, "unit.log", "unit output\n")
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: ref}
	var err error
	if ev.Binding, err = verification.Capture(ctx, wsDir, digest, ev.Scopes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-valid:req-ok", ev); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(logRoot, logRoot+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logRoot, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	wake := h.c.leadWorkerHandoff([]store.ActorMessage{
		{ID: 61, Kind: "worker_failed", FromActorID: "w-valid", Payload: json.RawMessage(`{"run_id":9}`)},
		{ID: 62, Kind: "worker_failed", FromActorID: "lead-of-t", Payload: json.RawMessage(`{"run_id":10}`)},
	}, digest)
	if err := os.Remove(logRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(logRoot+".saved", logRoot); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// The classified root failure rides both the page cause and the
		// record cause, with the one shared recovery prose.
		"cannot open the log root: not a directory",
		"Restore the log root along its configuration or access path",
		ref, `"artifact_status":"missing"`,
		// The ordinary discovery failure stays a bounded diagnostic; the
		// invalid identity is named without any command.
		"managed artifact discovery failed: runlog: invalid artifact owner identity",
		"keep their proof unproven even",
	} {
		if !strings.Contains(wake, want) {
			t.Fatalf("mixed wake lost %q: %s", want, wake)
		}
	}
	for _, banned := range []string{
		"cv-worker", "rerun", "list exactly with",
	} {
		if strings.Contains(wake, banned) {
			t.Fatalf("mixed wake reintroduces %q: %s", banned, wake)
		}
	}
	for _, line := range strings.Split(strings.TrimPrefix(wake, "\n\n"), "\n") {
		if line != "" && len(line) > 2048 {
			t.Fatalf("mixed wake line exceeded the bound: %d bytes", len(line))
		}
	}
}

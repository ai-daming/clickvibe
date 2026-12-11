package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

// artifactFixture wires a real task endpoint with a worker actor, an active
// turn and a registered linked worktree, so retention exercises the
// production dispatch path (socket authentication, journal gate, store
// binding and the managed run-log store).
type artifactFixture struct {
	manager    *Manager
	db         *store.Store
	task       store.Task
	actor      store.Actor
	turn       store.ActorTurn
	worktree   string
	lead       string
	socket     string
	leadToken  string
	workerCred string
	logRoot    string
}

func newArtifactFixture(t *testing.T, ctx context.Context) *artifactFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager := newTestManager(t, filepath.Join(root, "state"))
	db := manager.opts.Store
	now := time.Now()
	repo := config.Repo{Repo: "test/artifacts", BaseBranch: "dev"}
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		IssueKey: repo.Repo + "#5", Repo: repo.Repo, IssueNumber: 5, State: store.Running, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Running})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("task fixture: %d rows, %v", len(tasks), err)
	}
	task := tasks[0]
	lead := filepath.Join(root, "issue-5")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "init", "-q", "-b", "dev", lead)
	if err := os.WriteFile(filepath.Join(lead, "base"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(lead, "add", "-A")
	git(lead, "commit", "-qm", "base")
	head := git(lead, "rev-parse", "HEAD")
	worktree := filepath.Join(root, "issue-5-worker")
	git(lead, "worktree", "add", "-q", "--detach", worktree, head)

	actor := store.Actor{ID: "w-" + uuid.NewString(), TaskID: task.ID, Role: "worker", Label: "art",
		Backend: "pi", WorktreePath: worktree, BaseSHA: head}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, nil)
	}); err != nil {
		t.Fatal(err)
	}
	ws := runner.Workspace{Dir: lead, BaseSHA: head}
	env, stopEndpoint, err := manager.taskEnvironment(ctx, task, ws, listControl{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stopEndpoint() })
	tokenFile := filepath.Join(manager.stateDir, "runtime", "tasks", taskHash(task.ID), "record-signing.token")
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	auth := taskAuthorization{signingKey: strings.TrimSpace(string(raw))}
	return &artifactFixture{
		manager: manager, db: db, task: task, actor: actor, turn: turn,
		worktree: worktree, lead: lead, socket: env[envSocket],
		leadToken: env[envToken], workerCred: auth.workerCredential(actor.ID),
		logRoot: manager.opts.LogRoot,
	}
}

func postArtifactSocket(t *testing.T, ctx context.Context, socket, credential string, req Request) Response {
	t.Helper()
	resp, err, _ := postSocket(ctx, socket, credential, req)
	if err != nil {
		t.Fatalf("artifact socket round trip: %v", err)
	}
	return resp
}

func writeWorktreeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkerArtifactPutGetIPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	content := strings.Repeat("artifact evidence line\n", 4000) // ~88 KiB, spans several bounded reads
	writeWorktreeFile(t, f.worktree, "run-1.log", content)

	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "run-1.log", Name: "run-1.log",
	})
	if put.Error != "" || put.Artifact == nil || put.Artifact.Reference == "" {
		t.Fatalf("put: %+v", put)
	}
	ref, ok := runlog.ParseArtifactRef(put.Artifact.Reference)
	if !ok || ref.Size != put.Artifact.Size || ref.Size != int64(len(content)) ||
		ref.WorkerID != f.actor.ID || ref.TurnID != f.turn.ID || ref.TaskID != f.task.ID {
		t.Fatalf("published reference: %+v (%+v)", ref, put.Artifact)
	}
	if resolved := runlog.ResolveArtifact(f.logRoot, f.task, ref); resolved.Status != runlog.ArtifactStatusOK {
		t.Fatalf("managed entry: %+v", resolved)
	}
	// Bounded Lead range reads page through the retained evidence.
	firstRead := min(int64(len(content)), runlog.MaxArtifactReadLength)
	data, more, err := runlog.ReadArtifactRange(f.logRoot, f.task, ref, 0, runlog.MaxArtifactReadLength)
	if err != nil || string(data) != content[:firstRead] || more != (firstRead < int64(len(content))) {
		t.Fatalf("first managed range: %d bytes more=%t (%v)", len(data), more, err)
	}
	get := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference,
		Offset: int64(len(content) - 5), Length: 64,
	})
	if get.Error != "" || string(get.ArtifactData) != content[len(content)-5:] || get.LogNotice != "" {
		t.Fatalf("tail range: %q (%+v)", get.ArtifactData, get)
	}
	get = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference, Offset: 0, Length: 16,
	})
	if get.Error != "" || string(get.ArtifactData) != content[:16] || get.LogNotice == "" {
		t.Fatalf("head range with continuation notice: %q (%+v)", get.ArtifactData, get)
	}

	// A second retention of the same name and content is an idempotent
	// retry; a different content of another size is refused without
	// overwriting the completed reference.
	put2 := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "run-1.log", Name: "run-1.log",
	})
	if put2.Error != "" || put2.Artifact.Reference != put.Artifact.Reference {
		t.Fatalf("idempotent retry: %+v", put2)
	}
	writeWorktreeFile(t, f.worktree, "run-1.log", "divergent")
	conflict := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "run-1.log", Name: "run-1.log",
	})
	if conflict.Error == "" || !strings.Contains(conflict.Error, "already retained") {
		t.Fatalf("conflicting retention: %+v", conflict)
	}

	// Retention outlives the worker worktree (post-close behavior).
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	get = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference,
		Offset: runlog.MaxArtifactReadLength, Length: 32,
	})
	if get.Error != "" || string(get.ArtifactData) != content[runlog.MaxArtifactReadLength:runlog.MaxArtifactReadLength+32] {
		t.Fatalf("post-close range read: %q (%+v)", get.ArtifactData, get)
	}
}

// TestWorkerArtifactPutRejectsChangedSameSizeContent reproduces finding F3
// end to end through the normal Worker IPC: an independently submitted
// request (different request id) publishing a different content of exactly
// the retained length must conflict instead of reporting success with the
// old reference, the completed entry keeps its exact bytes, the durable
// same-request-id journal replay still reconciles, and the Lead keeps
// reading the completed evidence after the worker worktree is closed.
func TestWorkerArtifactPutRejectsChangedSameSizeContent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	put := func(requestID, content string) Response {
		writeWorktreeFile(t, f.worktree, "fixed.log", content)
		return postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
			Op: artifactPutOp, RequestID: requestID, Path: "fixed.log", Name: "fixed.log",
		})
	}
	firstID, conflictingID, retryID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	first := put(firstID, "case PASS")
	if first.Error != "" || first.Artifact == nil {
		t.Fatalf("initial retention failed: %s", first.Error)
	}
	ref, ok := runlog.ParseArtifactRef(first.Artifact.Reference)
	if !ok || ref.Size != int64(len("case PASS")) {
		t.Fatalf("published reference: %+v (%+v)", ref, first.Artifact)
	}

	// F3: same name, same length, changed bytes, independent request id.
	second := put(conflictingID, "case FAIL")
	if second.Error == "" || second.Artifact != nil {
		t.Fatalf("equal-length changed content must conflict: %+v", second)
	}
	if !strings.Contains(second.Error, "fixed.log") || !strings.Contains(second.Error, "different completed entry") ||
		!strings.Contains(second.Error, "Recovery:") || !strings.Contains(second.Error, "choose a new --name") {
		t.Fatalf("conflict must name the collision and a valid recovery: %q", second.Error)
	}
	if strings.ContainsAny(second.Error, "\n\r") || len(second.Error) > 2048 {
		t.Fatalf("conflict diagnostic is not a bounded single line: %q", second.Error)
	}

	// The completed reference keeps its exact bytes and stays Lead-readable.
	get := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: first.Artifact.Reference, Offset: 0, Length: 9,
	})
	if get.Error != "" || string(get.ArtifactData) != "case PASS" {
		t.Fatalf("Lead read of the completed reference: %q (%+v)", get.ArtifactData, get)
	}
	stored, err := os.ReadFile(filepath.Join(f.logRoot, "test__artifacts", "issue-5", "artifacts", f.actor.ID,
		strconv.FormatInt(f.turn.ID, 10), "fixed.log"))
	if err != nil || string(stored) != "case PASS" {
		t.Fatalf("managed entry bytes: %q (%v)", stored, err)
	}

	// The original content under a new request id still reconciles
	// idempotently to the completed reference (an independent retry of the
	// same publication, decided by bytes, not by length).
	again := put(retryID, "case PASS")
	if again.Error != "" || again.Artifact == nil || again.Artifact.Reference != first.Artifact.Reference {
		t.Fatalf("idempotent independent retry: %+v", again)
	}

	// The durable same-request-id journal replay is untouched by the fix:
	// the first request replays its completed response verbatim.
	replay := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: firstID, Path: "fixed.log", Name: "fixed.log",
	})
	if replay.Error != "" || replay.Artifact == nil || replay.Artifact.Reference != first.Artifact.Reference {
		t.Fatalf("same-request-id journal replay: %+v", replay)
	}

	// Retention evidence outlives the worker worktree: after close the
	// Lead still reads the completed reference with its exact bytes.
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	get = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: first.Artifact.Reference, Offset: 5, Length: 4,
	})
	if get.Error != "" || string(get.ArtifactData) != "PASS" {
		t.Fatalf("post-close Lead read: %q (%+v)", get.ArtifactData, get)
	}
}

func TestWorkerArtifactPutRejectsUnsafePathsAndIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	writeWorktreeFile(t, f.worktree, "inside.txt", "ok\n")

	// A Lead token must not retain Worker artifacts, and a Worker token
	// must not read them.
	putReq := Request{Op: artifactPutOp, RequestID: uuid.NewString(), Path: "inside.txt", Name: "inside.txt"}
	if resp := postArtifactSocket(t, ctx, f.socket, f.leadToken, putReq); resp.Error != errUnauthorized.Error() {
		t.Fatalf("Lead token retained a Worker artifact: %+v", resp)
	}
	getReq := Request{Op: artifactGetOp, RequestID: uuid.NewString(), Ref: "cv-artifact:v1:x"}
	if resp := postArtifactSocket(t, ctx, f.socket, f.workerCred, getReq); resp.Error != errUnauthorized.Error() {
		t.Fatalf("Worker token read a managed artifact: %+v", resp)
	}

	for _, tc := range []struct{ name, path, want string }{
		{"traversal", "../outside.txt", "worktree"},
		{"absolute escape", filepath.Join(f.lead, "base"), "worktree"},
		{"runtime root", filepath.Join(filepath.Dir(f.lead), ".cv-worker", filepath.Base(f.lead)), "worktree"},
		{"worktree root", f.lead, "worktree"},
		{"missing file", "nope.txt", "does not exist"},
	} {
		resp := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
			Op: artifactPutOp, RequestID: uuid.NewString(), Path: tc.path, Name: "x.txt",
		})
		if resp.Error == "" || !strings.Contains(resp.Error, tc.want) {
			t.Fatalf("%s put: %+v (want %q)", tc.name, resp, tc.want)
		}
	}
	// The actual open failure names its phase; the confinement refusals of
	// artifactWorktreeRel happen before any open and keep their wording.
	resp := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "nope.txt", Name: "x.txt",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "source open") {
		t.Fatalf("missing-file put lost the phase: %+v", resp)
	}

	// A not-found source is distinguishable from any other open failure:
	// a permission-denied source keeps the concrete errno cause, and every
	// diagnostic stays one bounded single line with a recovery action.
	if err := os.Chmod(filepath.Join(f.worktree, "inside.txt"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(f.worktree, "inside.txt"), 0o600) })
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "inside.txt", Name: "denied.txt",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "permission denied") ||
		strings.Contains(resp.Error, "does not exist") {
		t.Fatalf("denied source put lost the concrete cause: %+v", resp)
	}
	if strings.ContainsAny(resp.Error, "\n\r") || len(resp.Error) > 2048 || !strings.Contains(resp.Error, "Recovery:") {
		t.Fatalf("source-open diagnostic is not a bounded single line with recovery: %q", resp.Error)
	}
	if err := os.Chmod(filepath.Join(f.worktree, "inside.txt"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A symlink inside the worktree pointing at a private runtime file is
	// refused by the confined open, not followed.
	outside := filepath.Join(filepath.Dir(f.lead), ".cv-worker", filepath.Base(f.lead), "worker.token")
	if err := os.Symlink(outside, filepath.Join(f.worktree, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "leak.txt", Name: "leak.txt",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "worktree") {
		t.Fatalf("symlink escape: %+v", resp)
	}
	// A FIFO inside the worktree is not a regular file.
	if err := exec.CommandContext(ctx, "mkfifo", filepath.Join(f.worktree, "pipe")).Run(); err != nil {
		t.Fatal(err)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "pipe", Name: "pipe",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "regular file") {
		t.Fatalf("fifo source: %+v", resp)
	}
	// Unsafe managed names are refused before any store access.
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "inside.txt", Name: "../evil",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "name") {
		t.Fatalf("unsafe name: %+v", resp)
	}

	// After the turn finishes, retention stops: no new turn-scoped evidence.
	if err := f.db.Change(ctx, func(tx *store.Tx) error {
		actor, err := tx.Actor(f.task.ID, f.actor.ID)
		if err != nil {
			return err
		}
		actor.State = store.ActorFailed
		actor.LastAction = "worker_failed"
		turn, err := tx.ActiveActorTurn(f.task.ID, f.actor.ID)
		if err != nil {
			return err
		}
		turn.Status = store.TurnFailed
		return tx.FinishActorTurn(&turn, actor)
	}); err != nil {
		t.Fatal(err)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "inside.txt", Name: "late.txt",
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "no active turn") {
		t.Fatalf("post-turn retention: %+v", resp)
	}
}

func TestWorkerArtifactGetRejectsForeignReferences(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	writeWorktreeFile(t, f.worktree, "evi.txt", "evidence\n")
	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "evi.txt", Name: "evi.txt",
	})
	if put.Error != "" {
		t.Fatalf("put: %+v", put)
	}
	ref, _ := runlog.ParseArtifactRef(put.Artifact.Reference)

	cross := ref
	cross.TaskID = "t-other-task"
	resp := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: cross.String(), Offset: 0, Length: 8,
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "another task") {
		t.Fatalf("cross-task reference: %+v", resp)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: "legacy-build-log.txt", Offset: 0, Length: 8,
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "not a managed artifact reference") {
		t.Fatalf("legacy artifact index read: %+v", resp)
	}
	missing := ref
	missing.TurnID = 999999
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: missing.String(), Offset: 0, Length: 8,
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "missing") {
		t.Fatalf("missing entry read: %+v", resp)
	}
	// The direct read failure names the phase, the entry identity and the
	// concrete cause in one bounded redacted line, and the missing-entry
	// recovery is a runnable exact-run listing that includes the required
	// WORKER_ID from the reference.
	runAction := "cv-worker artifacts " + f.actor.ID + " --run-id 999999 lists surviving entries"
	if !strings.Contains(resp.Error, "Worker artifact read failed") ||
		!strings.Contains(resp.Error, f.actor.ID) || !strings.Contains(resp.Error, "run 999999") ||
		!strings.Contains(resp.Error, "entry evi.txt") || !strings.Contains(resp.Error, "entry is missing") ||
		!strings.Contains(resp.Error, runAction) || !strings.Contains(resp.Error, "Recovery:") ||
		strings.Contains(resp.Error, "retry") || strings.ContainsAny(resp.Error, "\n\r") ||
		len(resp.Error) > 256 {
		t.Fatalf("missing-entry diagnostic: %q", resp.Error)
	}
	// A past-end offset is a caller input error, not a transient failure:
	// the diagnostic keeps the concrete numbers and guides the corrected
	// range instead of a retry. The entry is still intact here.
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: ref.String(), Offset: int64(len("evidence\n")) + 5, Length: 8,
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "past the retained size") ||
		!strings.Contains(resp.Error, "non-negative offset") || strings.Contains(resp.Error, "retry") {
		t.Fatalf("past-end offset read: %+v", resp)
	}
	if strings.ContainsAny(resp.Error, "\n\r") || len(resp.Error) > 256 ||
		!strings.Contains(resp.Error, "run "+strconv.FormatInt(f.turn.ID, 10)) {
		t.Fatalf("past-end offset diagnostic: %q", resp.Error)
	}
	// A size-mismatched entry reads as permanently unusable evidence with
	// its own cause: left as missing evidence, never suggested for retry,
	// clearly distinct from a missing entry.
	replaced := ref
	managed := filepath.Join(f.logRoot, "test__artifacts", "issue-5", "artifacts", f.actor.ID, strconv.FormatInt(f.turn.ID, 10), "evi.txt")
	if err := os.WriteFile(managed, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: replaced.String(), Offset: 0, Length: 8,
	})
	if resp.Error == "" || !strings.Contains(resp.Error, "size") || strings.Contains(resp.Error, "entry is missing") {
		t.Fatalf("replaced entry read: %+v", resp)
	}
	if !strings.Contains(resp.Error, "treat the entry as missing evidence") ||
		strings.Contains(resp.Error, "retry") || strings.ContainsAny(resp.Error, "\n\r") || len(resp.Error) > 256 {
		t.Fatalf("invalid-entry diagnostic: %q", resp.Error)
	}
}

func TestWorkerArtifactDispatchGateReplaysUncertainCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	writeWorktreeFile(t, f.worktree, "gated.txt", "gated evidence\n")
	requestID := uuid.NewString()
	authCtx := context.WithValue(ctx, workerIdentityKey{}, f.actor.ID)
	first, err := f.manager.dispatch(authCtx, f.task.ID, requestID, f.leadToken, listControl{}, Request{
		Op: artifactPutOp, RequestID: requestID, Path: "gated.txt", Name: "gated.txt",
	})
	if err != nil || first.Artifact == nil {
		t.Fatalf("gated put: %+v (%v)", first, err)
	}
	// The same request ID with the same payload replays the durable
	// response (uncertain-completion recovery), a different payload is
	// rejected without touching the store.
	replay, err := f.manager.dispatch(authCtx, f.task.ID, requestID, f.leadToken, listControl{}, Request{
		Op: artifactPutOp, RequestID: requestID, Path: "gated.txt", Name: "gated.txt",
	})
	if err != nil || replay.Artifact.Reference != first.Artifact.Reference {
		t.Fatalf("journal replay: %+v (%v)", replay, err)
	}
	if _, err := f.manager.dispatch(authCtx, f.task.ID, requestID, f.leadToken, listControl{}, Request{
		Op: artifactPutOp, RequestID: requestID, Path: "gated.txt", Name: "other.txt",
	}); err == nil || !strings.Contains(err.Error(), "different command") {
		t.Fatalf("payload mismatch: %v", err)
	}
}

func TestWorkerArtifactCLIParsing(t *testing.T) {
	req, err := cliRequest(artifactPutOp, []string{"--path", "logs/x.log", "--name", "x.log"})
	if err != nil || req.Path != "logs/x.log" || req.Name != "x.log" {
		t.Fatalf("artifact-put parse: %+v (%v)", req, err)
	}
	if _, err := cliRequest(artifactPutOp, []string{"--path", "x.log", "--name", ".hidden"}); err == nil {
		t.Fatal("hidden artifact name accepted")
	}
	if _, err := cliRequest(artifactPutOp, []string{"--path", "x.log"}); err == nil {
		t.Fatal("artifact-put without --name accepted")
	}
	req, err = cliRequest(artifactGetOp, []string{"--ref", "cv-artifact:v1:a", "--offset", "8", "--length", "32"})
	if err != nil || req.Ref != "cv-artifact:v1:a" || req.Offset != 8 || req.Length != 32 {
		t.Fatalf("artifact-get parse: %+v (%v)", req, err)
	}
	if _, err := cliRequest(artifactGetOp, []string{"--ref", "r", "--length", "0"}); err == nil {
		t.Fatal("zero length accepted")
	}
	if _, err := cliRequest(artifactGetOp, []string{"--ref", "r", "--length", "65537"}); err == nil {
		t.Fatal("unbounded length accepted")
	}
	// The handoff log flag selects an explicit run on the existing turn
	// reference field.
	req, err = cliRequest("logs", []string{"w-abc", "--run-id", "77"})
	if err != nil || req.WorkerID != "w-abc" || req.TurnID != 77 {
		t.Fatalf("logs --run-id parse: %+v (%v)", req, err)
	}
	if _, err := cliRequest("logs", []string{"w-abc", "--run-id", "-1"}); err == nil {
		t.Fatal("negative run id accepted")
	}
	// Strict transport decoding for the new operations.
	var decoded Request
	if err := json.Unmarshal([]byte(`{"op":"artifact-put","path":"p","name":"n","extra":1}`), &decoded); err == nil {
		t.Fatal("artifact-put accepted unknown fields")
	}
	if err := json.Unmarshal([]byte(`{"op":"artifact-get","ref":"r","offset":0,"length":8}`), &decoded); err != nil {
		t.Fatalf("artifact-get decode: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"op":"artifact-put","worker_id":"w-override","verification":{"identifier":"x"}}`), &decoded); err == nil {
		t.Fatal("artifact-put accepted record binding selectors")
	}
	// Worker-bound and mutation classifications drive authentication and
	// deduplication.
	if !workerBoundOp(artifactPutOp) || workerBoundOp(artifactGetOp) {
		t.Fatal("artifact operation privilege classification is wrong")
	}
	if !isMutation(artifactPutOp) || isMutation(artifactGetOp) {
		t.Fatal("artifact operation mutation classification is wrong")
	}
	// The Lead token is never forwarded as a Worker retention context, and
	// a Worker credential never unlocks a Lead read.
	if recordContext("lead-token", Request{Op: artifactPutOp}) != "" {
		t.Fatal("Lead token forwarded as retention context")
	}
	if recordContext("w-abc.signature", Request{Op: artifactGetOp}) != "" {
		t.Fatal("Worker credential forwarded as artifact-get context")
	}
}

// TestWorkerArtifactsExactRunListingIPC drives the Lead-authorized exact-run
// artifact listing end to end: bounded pages with an entry-offset
// continuation, run ownership scoped to this task, Lead-only
// authentication, and listing that keeps working after the worker worktree
// is removed.
func TestWorkerArtifactsExactRunListingIPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)

	// One production retention plus sixteen direct ones: twenty total
	// bounded page slots are filled, so the first page carries exactly
	// MaxArtifactListEntries entries and reports the continuation.
	writeWorktreeFile(t, f.worktree, "prod-evidence.txt", "retained through the IPC\n")
	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "prod-evidence.txt", Name: "prod-evidence.txt",
	})
	if put.Error != "" || put.Artifact == nil {
		t.Fatalf("put: %+v", put)
	}
	// Sixteen direct entries plus the production one fill the first page
	// exactly and leave one entry for the continuation page.
	source := writeWorktreeFile(t, f.worktree, "page.txt", "page entry\n")
	for i := 1; i <= runlog.MaxArtifactListEntries; i++ {
		opened, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runlog.RetainArtifact(f.logRoot, f.task, f.actor.ID, f.turn.ID,
			fmt.Sprintf("entry-%02d.txt", i), opened)
		opened.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	list := func(workerID string, turnID, offset int64) (Response, error, bool) {
		t.Helper()
		resp, err, _ := postSocket(ctx, f.socket, f.leadToken, Request{
			Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: workerID, TurnID: turnID, Offset: offset,
		})
		return resp, err, err == nil && resp.Error == ""
	}
	resp, err, ok := list(f.actor.ID, f.turn.ID, 0)
	if !ok {
		t.Fatalf("first page: %+v (%v)", resp, err)
	}
	var entries []listedArtifact
	if err := json.Unmarshal(resp.ArtifactData, &entries); err != nil || len(entries) != runlog.MaxArtifactListEntries {
		t.Fatalf("first page: %d entries (%v)", len(entries), err)
	}
	for i, entry := range entries[:runlog.MaxArtifactListEntries-1] {
		want := fmt.Sprintf("entry-%02d.txt", i+1)
		if entry.Name != want || entry.Size != int64(len("page entry\n")) {
			t.Fatalf("entry %d: %+v", i, entry)
		}
		if ref, ok := runlog.ParseArtifactRef(entry.Reference); !ok || ref.TurnID != f.turn.ID ||
			ref.WorkerID != f.actor.ID || ref.TaskID != f.task.ID {
			t.Fatalf("entry %d reference: %+v", i, entry)
		}
	}
	if !strings.Contains(resp.LogNotice, "--offset 16") {
		t.Fatalf("continuation notice: %q", resp.LogNotice)
	}
	resp, err, ok = list(f.actor.ID, f.turn.ID, runlog.MaxArtifactListEntries)
	if !ok {
		t.Fatalf("continuation page: %+v (%v)", resp, err)
	}
	if err := json.Unmarshal(resp.ArtifactData, &entries); err != nil || len(entries) != 1 ||
		entries[0].Name != "prod-evidence.txt" || entries[0].Size != int64(len("retained through the IPC\n")) ||
		entries[0].Reference != put.Artifact.Reference || resp.LogNotice != "" {
		t.Fatalf("continuation page: %+v (%v)", entries, err)
	}
	resp, err, ok = list(f.actor.ID, f.turn.ID, 99)
	if !ok || err != nil {
		t.Fatalf("offset beyond the page: %+v (%v)", resp, err)
	}
	if err := json.Unmarshal(resp.ArtifactData, &entries); err != nil || len(entries) != 0 {
		t.Fatalf("offset beyond the page must be an empty page: %+v (%v)", entries, err)
	}

	// Only the Lead token lists; the Worker credential is refused.
	resp = postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: f.actor.ID, TurnID: f.turn.ID,
	})
	if resp.Error != errUnauthorized.Error() {
		t.Fatalf("worker credential listed: %+v", resp)
	}
	// The run must belong to this task and to the named Worker.
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: "w-someone-else", TurnID: f.turn.ID,
	})
	if !strings.Contains(resp.Error, "belongs to worker") || !strings.Contains(resp.Error, "Recovery:") {
		t.Fatalf("foreign worker listing: %+v", resp)
	}
	if strings.ContainsAny(resp.Error, "\n\r") {
		t.Fatalf("diagnostic is not single-line: %q", resp.Error)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: f.actor.ID, TurnID: 999999,
	})
	if !strings.Contains(resp.Error, "not part of this task") {
		t.Fatalf("foreign run listing: %+v", resp)
	}
	resp = postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: f.actor.ID,
	})
	if !strings.Contains(resp.Error, "--run-id") {
		t.Fatalf("missing run id: %+v", resp)
	}

	// The listing survives the worktree removal.
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	resp, err, ok = list(f.actor.ID, f.turn.ID, 0)
	if !ok {
		t.Fatalf("post-close listing: %+v (%v)", resp, err)
	}
	if err := json.Unmarshal(resp.ArtifactData, &entries); err != nil || len(entries) != runlog.MaxArtifactListEntries {
		t.Fatalf("post-close listing: %d entries (%v)", len(entries), err)
	}
}

func TestWorkerArtifactsCLIParsing(t *testing.T) {
	req, err := cliRequest(artifactsOp, []string{"w-123", "--run-id", "77", "--offset", "16"})
	if err != nil || req.Op != artifactsOp || req.WorkerID != "w-123" || req.TurnID != 77 || req.Offset != 16 {
		t.Fatalf("parse: %+v (%v)", req, err)
	}
	for _, args := range [][]string{
		{"w-123"},                   // missing --run-id
		{"w-123", "--run-id", "0"},  // zero run
		{"w-123", "--run-id", "-5"}, // negative run
		{"w-123", "--run-id", "5", "--offset", "-1"},
		{"not-a-worker", "--run-id", "5"},
	} {
		if _, err := cliRequest(artifactsOp, args); err == nil {
			t.Fatalf("artifacts %v accepted", args)
		}
	}
}

// TestWorkerArtifactGetLogRootFailureRecoveryIPC pins finding F6 through the
// authenticated IPC: when the task log root cannot be opened — an on-disk
// regular file standing in for any persistent open failure without
// permission assumptions — or is not configured at all, artifact-get keeps
// the evidence missing but names the actual bounded redacted cause with the
// entry identity and offers only recovery for the root itself: never a
// listing of the same unavailable root, never a generic retry. The exact-run
// listing of the same run classifies the same root failure the same way,
// while an ordinary missing entry behind an intact root keeps its valid
// exact-run listing recovery.
func TestWorkerArtifactGetLogRootFailureRecoveryIPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	writeWorktreeFile(t, f.worktree, "evidence.log", "evidence\n")
	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "evidence.log", Name: "evidence.log",
	})
	if put.Error != "" || put.Artifact == nil {
		t.Fatalf("put: %+v", put)
	}
	blocked := filepath.Join(filepath.Dir(f.logRoot), "blocked-root-file")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := f.manager.opts.LogRoot
	t.Cleanup(func() { f.manager.opts.LogRoot = previous })

	for _, tc := range []struct{ name, root, cause string }{
		{"log root is a regular file", blocked, "cannot open the log root: not a directory"},
		{"log root is not configured", "", "log root is not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.manager.opts.LogRoot = tc.root
			get := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
				Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference, Offset: 0, Length: 4,
			})
			if get.Error == "" {
				t.Fatal("artifact-get succeeded without an openable log root")
			}
			for _, want := range []string{
				"Worker artifact read failed", f.actor.ID, fmt.Sprintf("run %d", f.turn.ID), "entry evidence.log",
				tc.cause, "Recovery:", "restore the log root",
			} {
				if !strings.Contains(get.Error, want) {
					t.Fatalf("diagnostic lost %q: %s", want, get.Error)
				}
			}
			for _, banned := range []string{
				"cv-worker artifacts", "lists surviving entries", "retry the bounded read",
				f.logRoot, blocked,
			} {
				if strings.Contains(get.Error, banned) {
					t.Fatalf("diagnostic suggests %q for an unavailable root: %s", banned, get.Error)
				}
			}
			if strings.ContainsAny(get.Error, "\n\r") || len(get.Error) > 2048 {
				t.Fatalf("diagnostic is not a bounded single line: %q", get.Error)
			}
			// The exact-run listing of the same run hits the same classified
			// root failure and offers the same root recovery, never a retry.
			list := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
				Op: artifactsOp, RequestID: uuid.NewString(), WorkerID: f.actor.ID, TurnID: f.turn.ID,
			})
			if list.Error == "" || !strings.Contains(list.Error, tc.cause) ||
				!strings.Contains(list.Error, "Recovery:") || !strings.Contains(list.Error, "restore the log root") ||
				strings.Contains(list.Error, "retry the bounded read once") || strings.Contains(list.Error, blocked) {
				t.Fatalf("exact-run listing misclassified the root failure: %+v", list)
			}
		})
	}

	// The neighboring ordinary missing entry behind an intact root keeps
	// its valid exact-run listing recovery.
	f.manager.opts.LogRoot = previous
	managed := filepath.Join(f.logRoot, "test__artifacts", fmt.Sprintf("issue-%d", f.task.IssueNumber),
		"artifacts", f.actor.ID, strconv.FormatInt(f.turn.ID, 10), "evidence.log")
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	get := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference, Offset: 0, Length: 4,
	})
	if get.Error == "" || !strings.Contains(get.Error, "entry is missing") ||
		!strings.Contains(get.Error, "cv-worker artifacts "+f.actor.ID+" --run-id "+strconv.FormatInt(f.turn.ID, 10)) {
		t.Fatalf("ordinary missing entry lost its listing recovery: %q", get.Error)
	}
}

// TestWorkerArtifactGetRootDiagnosticKeepsRecoveryForLargeIdentity pins the
// bounded-identity rendering of the direct root diagnostic: a large but
// valid entry name must not crowd the recovery action out of the bounded
// summary — the identity is cut deterministically instead, and the full
// phase, cause and recovery stay visible inside the bound.
func TestWorkerArtifactGetRootDiagnosticKeepsRecoveryForLargeIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)
	name := strings.Repeat("longname", 12) + ".log" // 100 runes, a valid artifact name
	writeWorktreeFile(t, f.worktree, name, "evidence\n")
	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: name, Name: name,
	})
	if put.Error != "" || put.Artifact == nil {
		t.Fatalf("put: %+v", put)
	}
	blocked := filepath.Join(filepath.Dir(f.logRoot), "blocked-root-file")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := f.manager.opts.LogRoot
	f.manager.opts.LogRoot = blocked
	t.Cleanup(func() { f.manager.opts.LogRoot = previous })
	get := postArtifactSocket(t, ctx, f.socket, f.leadToken, Request{
		Op: artifactGetOp, RequestID: uuid.NewString(), Ref: put.Artifact.Reference, Offset: 0, Length: 4,
	})
	if get.Error == "" {
		t.Fatal("artifact-get succeeded without an openable log root")
	}
	if !strings.Contains(get.Error, "Recovery: restore the log root with its owner, or keep the evidence missing") {
		t.Fatalf("large identity crowded the recovery out: %q", get.Error)
	}
	if !strings.Contains(get.Error, "cannot open the log root: not a directory") ||
		!strings.Contains(get.Error, f.actor.ID) || !strings.Contains(get.Error, fmt.Sprintf("run %d", f.turn.ID)) {
		t.Fatalf("diagnostic lost the phase, cause or run identity: %q", get.Error)
	}
	if strings.Contains(get.Error, name) {
		t.Fatalf("entry identity rendered unbounded: %q", get.Error)
	}
	if !strings.Contains(get.Error, name[:20]) {
		t.Fatalf("diagnostic lost the usable identity prefix: %q", get.Error)
	}
	if strings.ContainsAny(get.Error, "\n\r") || len([]rune(get.Error)) > 240 {
		t.Fatalf("diagnostic exceeded the summary bound: %d runes %q", len([]rune(get.Error)), get.Error)
	}
}

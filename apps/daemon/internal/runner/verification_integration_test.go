package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

// TestWorkerVerificationIntegrationWithRealWorktrees records Worker evidence
// through the production TaskController request loop against real Git
// worktrees, then evaluates it through the shared candidate-verification
// boundary that Engine.review composes into the reviewer prompt for both the
// direct and detached review flows.
func TestWorkerVerificationIntegrationWithRealWorktrees(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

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
	// GB-scale sparse synthetic artifact inside the worker worktree.
	const sparseSize = 1 << 30
	sparseSource := filepath.Join(workerDir, "trace.bin")
	sparse, err := os.OpenFile(sparseSource, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("trace-head\n"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("trace-tail\n"), sparseSize-11); err != nil {
		t.Fatal(err)
	}
	sparse.Close()

	gitT(t, workerDir, "add", "-A")
	gitT(t, workerDir, "commit", "-q", "-m", "worker change")
	tested := gitT(t, workerDir, "rev-parse", "HEAD")

	// The reported check actually executes on the committed clean detached HEAD.
	check := exec.CommandContext(ctx, "sh", "check.sh")
	check.Dir = workerDir
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("executed check failed: %v: %s", err, out)
	}

	issueBody := "Fix it.\n\n## Verification\n\n- Manual: unit | sh check.sh\n- Manual: lint | make lint\n"
	digest := issueReviewDigest(issueBody)
	h := newControllerHarnessWithReview(t, time.Minute, "", 0, func(h *controllerHarness) {
		h.c.config.Workspace = Workspace{Dir: lead, BaseSHA: base}
		h.c.config.LeadBefore = base
		h.c.config.VerificationIssueDigest = digest
		h.c.config.CreateWorker = func(context.Context, string) (Workspace, error) {
			return Workspace{Dir: workerDir, BaseSHA: base}, nil
		}
	})
	leadSession := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, leadSession.initial)
	worker, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "unit", Prompt: "implement unit"})
	if err != nil || worker.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", worker, err)
	}
	workerSession := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, workerSession.initial)

	// Production record path: the controller request loop authenticates the
	// active Worker actor, captures the real worktree binding and appends to
	// the evidence ledger.
	recordID, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-unit-1", WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested,
	})
	if err != nil || recordID == 0 {
		t.Fatalf("RecordVerification: id=%d err=%v", recordID, err)
	}
	records, err := h.db.ListVerification(h.ctx, h.task.ID)
	if err != nil || len(records) != 1 {
		t.Fatalf("listed %d records: %v", len(records), err)
	}
	ev := records[0].Evidence
	binding := ev.Binding
	if ev.Identifier != "unit" || ev.Command != "sh check.sh" || ev.Result != verification.ResultPass ||
		binding.ObservedCommit != tested || binding.IssueDigest != digest || binding.Dirty || len(binding.Objects) != 2 {
		t.Fatalf("recorded evidence mismatch: %+v binding %+v", ev, binding)
	}
	unrelated := ev
	unrelated.Identifier = "unrelated-worker-execution"
	if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, "w-other:req", unrelated); err != nil {
		t.Fatal(err)
	}

	// A real completion wake arrives while Lead still has the pre-integration
	// HEAD. The advisory must retain the record for the cherry-pick below.
	if err := os.WriteFile(filepath.Join(lead, "base.txt"), []byte("lead work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "commit", "-a", "-q", "-m", "unrelated lead work")
	leadHead := gitT(t, lead, "rev-parse", "HEAD")
	leadSession.finish(t, "The Worker turn is in flight.")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	workerSession.finish(t, "Worker finished implementing and testing.")
	wake := nextValue(t, h.ctx, leadSession.initial)
	for _, value := range []string{"worker_finished", fmt.Sprintf(`"record_id":%d`, recordID),
		leadHead, tested, digest, binding.Objects[0].OID, `"command":"sh check.sh"`, `"result":"pass"`,
		`"applicability":"unproven_on_current_head"`, "cherry-pick"} {
		if !strings.Contains(wake, value) {
			t.Fatalf("Worker completion wake missing %q: %s", value, wake)
		}
	}
	if strings.Contains(wake, unrelated.Identifier) {
		t.Fatalf("wake included a Worker without a completion event: %s", wake)
	}

	// Candidate: cherry-pick onto Lead after an unrelated commit. The SHA is
	// distinct while the covered content stays identical.
	gitT(t, lead, "cherry-pick", tested)
	candidate := gitT(t, lead, "rev-parse", "HEAD")
	if candidate == tested {
		t.Fatal("cherry-pick did not produce a distinct candidate SHA")
	}

	// Advance to the normal review entry point with a published-candidate
	// snapshot. The GitHub fixture serves only existing lifecycle reads.
	task, err := h.db.UpdateTask(ctx, h.task.ID, store.Running, func(task *store.Task) error {
		task.State, task.Branch, task.PRNumber = store.Reviewing, "clickvibe/1", 21
		task.ReviewedBaseSHA = base
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	repo := config.Repo{Repo: task.Repo, BaseBranch: "dev", GitMergeQueue: &config.GitMergeQueue{},
		Roles: config.Roles{Reviewer: config.Role{Backend: "pi", Model: "test-reviewer"}}}
	ws := Workspace{Dir: lead, Branch: task.Branch, BaseSHA: base}
	remote := &verificationReviewRemote{issue: issue.Issue{Repo: task.Repo, Number: task.IssueNumber, State: "open", Body: issueBody}}
	remote.pr = merge.PullRequest{Number: task.PRNumber, URL: "https://example.invalid/pr/21", State: "open",
		HeadBranch: task.Branch, HeadSHA: candidate, BaseBranch: repo.BaseBranch, BaseSHA: base, SameRepositoryHead: true, ChecksGreen: true}
	engine := &Engine{Store: h.db, GitHub: remote, Worktrees: &verificationReviewWorktrees{ws: ws}, LogRoot: filepath.Join(root, "logs")}
	assertPrompt := func(head, wantCause string, want verification.Status, detached bool) {
		t.Helper()
		stop := errors.New("fixture captured reviewer prompt")
		var prompt string
		engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
			prompt = req.Prompt
			return Result{}, stop
		})
		engine.Detached = nil
		if detached {
			engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
				return &verificationReviewSession{prompt: &prompt, stop: stop}
			}}
		}
		if err := engine.review(ctx, &task, repo); !errors.Is(err, stop) {
			t.Fatalf("review entry did not reach the reviewer: %v", err)
		}
		for _, text := range []string{"Daemon verification observations for this HEAD", base, head} {
			if !strings.Contains(prompt, text) {
				t.Fatalf("review prompt missing %q", text)
			}
		}
		_, raw, found := strings.Cut(prompt, "Daemon verification observations for this HEAD (JSON data):\n")
		if !found {
			t.Fatal("missing verification observations")
		}
		line, _, _ := strings.Cut(raw, "\n")
		var report candidateVerification
		if err := json.Unmarshal([]byte(line), &report); err != nil {
			t.Fatal(err)
		}
		if report.Head != head || len(report.Items) != 2 {
			t.Fatalf("verification observations: %+v", report)
		}
		local, missing := report.Items[0], report.Items[1]
		if local.Identifier != "unit" || local.Status != want || local.Cause != wantCause ||
			local.RecordID != recordID || local.TestedHEAD != tested {
			t.Fatalf("worker result = %+v, want %s %q from record %d", local, want, wantCause, recordID)
		}
		if missing.Identifier != "lint" || missing.Status != verification.Missing ||
			!strings.Contains(missing.Cause, "no execution matches the requirement") {
			t.Fatalf("unproven requirement = %+v, want MISSING", missing)
		}
	}
	assertPrompt(candidate, "", verification.ValidLocal, false)
	assertPrompt(candidate, "", verification.ValidLocal, true)

	remote.issue.Body = "Revised acceptance.\n" + issueBody
	assertPrompt(candidate, "verification local: Issue digest changed", verification.Stale, true)
	remote.issue.Body = issueBody

	// Replay the Worker commit onto a Lead branch that independently added
	// the same covered file, and resolve the actual add/add conflict.
	gitT(t, lead, "reset", "--hard", leadHead)
	if err := os.MkdirAll(filepath.Join(lead, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	covered := filepath.Join(lead, "src", "hello.txt")
	if err := os.WriteFile(covered, []byte("lead version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "add", "--", "src/hello.txt")
	gitT(t, lead, "commit", "-q", "-m", "parallel Lead edit")
	pick := exec.CommandContext(ctx, "git", "cherry-pick", tested)
	pick.Dir = lead
	if out, err := pick.CombinedOutput(); err == nil {
		t.Fatalf("expected an add/add conflict: %s", out)
	}
	if status := gitT(t, lead, "status", "--porcelain", "--", "src/hello.txt"); status != "AA src/hello.txt" {
		t.Fatalf("covered file is not in an add/add conflict: %q", status)
	}
	if err := os.WriteFile(covered, []byte("resolved version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "add", "--", "src/hello.txt")
	gitT(t, lead, "-c", "core.editor=true", "cherry-pick", "--continue")
	edited := gitT(t, lead, "rev-parse", "HEAD")
	remote.pr.HeadSHA = edited
	assertPrompt(edited, "verification local: covered content or mode changed", verification.Stale, false)

	// Even while the checkout has VALID_LOCAL, approval still requires the
	// independent Manual evidence already specified by the Issue contract.
	gitT(t, lead, "reset", "--hard", candidate)
	remote.pr.HeadSHA = candidate
	engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		decision := fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"fixture approval"}`, candidate)
		if err := review.SaveDecision(req.WorkDir, req.reviewDecisionFile, []byte(decision), false); err != nil {
			return Result{}, err
		}
		return Result{Text: "Reviewed the candidate."}, nil
	})
	if err := engine.review(ctx, &task, repo); err != nil {
		t.Fatal(err)
	}
	attention, err := h.db.OpenAttention(ctx, task.ID)
	if err != nil || task.State != store.NeedsInput || task.ReviewedSHA != "" {
		t.Fatalf("Worker ledger bypassed Manual gate: state=%s reviewed=%s err=%v", task.State, task.ReviewedSHA, err)
	}
	if detail := attention.ReviewVerification(); detail == nil || len(detail.Requirements) != 2 || detail.Requirements[0].Complete {
		t.Fatalf("Manual gate lost its candidate-bound deficit: %+v", detail)
	}
}

type verificationReviewWorktrees struct {
	Worktrees
	ws Workspace
}

func (w verificationReviewWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	return w.ws, nil
}

func (w verificationReviewWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	return w.ws.BaseSHA, nil
}

type verificationReviewRemote struct {
	fakeReviewGitHub
	issue issue.Issue
}

func (r *verificationReviewRemote) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	return r.issue, nil
}

type verificationReviewSession struct {
	fakeDetachable
	prompt *string
	stop   error
}

func (s *verificationReviewSession) Send(_ context.Context, prompt string, _ SendMode) error {
	*s.prompt = prompt
	return s.stop
}

func TestLeadVerificationLedgerFailureDoesNotBlockWorkerWake(t *testing.T) {
	h := newControllerHarness(t, time.Minute)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "unit", Prompt: "run unit"})
	if err != nil {
		t.Fatal(err)
	}
	session := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, session.initial)
	const privatePayload = "ghp_012345678901234567890123456789012345\nprivate-ledger-payload"
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO verification_records(task_id,source,request_id,evidence_json)
			VALUES (?,?,?,?)`, h.task.ID, verification.SourceWorker, worker.WorkerID+":broken", privatePayload)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lead.finish(t, "Waiting for the Worker.")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	session.finish(t, "Worker finished.")
	wake := nextValue(t, h.ctx, lead.initial)
	const cause = "Lead Worker verification advisory: list verification records: persisted evidence is invalid"
	if !strings.Contains(wake, "worker_finished") ||
		!strings.HasSuffix(wake, "\n\n"+cause) || strings.Contains(wake, "ghp_") || strings.Contains(wake, "private-ledger-payload") {
		t.Fatalf("expected completion and a redacted ledger diagnostic: %s", wake)
	}
}

func TestAdoptedWorkerVerificationRetainsIssueSnapshot(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lead := filepath.Join(root, "repo")
	gitT(t, root, "init", "-b", "dev", lead)
	if err := os.WriteFile(filepath.Join(lead, "input"), []byte("committed"), 0600); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "add", "input")
	gitT(t, lead, "commit", "-qm", "fixture")
	head := gitT(t, lead, "rev-parse", "HEAD")
	oldDigest := issueReviewDigest("Original contract")
	adopted := make(map[string]shim.Meta)
	for _, fixture := range []struct{ id, digest string }{{"w-old", oldDigest}, {"w-legacy", ""}} {
		dir := filepath.Join(root, fixture.id)
		gitT(t, lead, "worktree", "add", "--detach", dir, head)
		actor := store.Actor{ID: fixture.id, TaskID: task.ID, Role: "worker", Label: fixture.id,
			Backend: "pi", WorktreePath: dir, BaseSHA: head, VerificationIssueDigest: fixture.digest}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			if err := tx.CreateActor(&actor); err != nil {
				return err
			}
			turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
			return tx.StartActorTurn(&turn, func(turn *store.ActorTurn) error {
				log, err := runlog.PrepareActorLog(filepath.Join(root, "logs"), task, actor, turn, "fixture")
				if err != nil {
					return err
				}
				return log.Close()
			})
		}); err != nil {
			t.Fatal(err)
		}
		adopted[actor.ID] = shim.Meta{TaskID: task.ID, ActorID: actor.ID, Role: "worker"}
	}
	leadActor, _ := persistRunningLead(t, db, task, repo, root)
	adopted[leadActor.ID] = shim.Meta{TaskID: task.ID, ActorID: leadActor.ID, Role: "lead"}
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.Workspace = Workspace{Dir: lead, BaseSHA: head}
	cfg.Adopted, cfg.LeadIssueUnavailable = adopted, true
	cfg.VerificationIssueDigest = issueReviewDigest("Later contract")
	sessions := make(map[string]*mockDetached, len(adopted))
	for id := range adopted {
		session := newMockDetached()
		session.running = true
		sessions[id] = session
	}
	cfg.Detached = &DetachedSessions{Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, _ string) (DetachableSession, error) {
		return sessions[meta.ActorID], nil
	}}
	controller := NewTaskController(cfg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = controller.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}
	entry := WorkerVerification{Identifier: "fixture", Command: "test -f input", ExpectedHead: head,
		Result: verification.ResultPass, Scopes: []string{"input"}}
	if _, err := controller.RecordVerification(ctx, "w-legacy", "legacy-request", entry); err == nil ||
		!strings.Contains(err.Error(), "Worker Issue snapshot is unavailable") {
		t.Fatalf("legacy Worker registration: %v", err)
	}
	id, err := controller.RecordVerification(ctx, "w-old", "old-request", entry)
	if err != nil {
		t.Fatal(err)
	}
	records, err := db.ListVerification(ctx, task.ID)
	if err != nil || len(records) != 1 || records[0].Evidence.Binding.IssueDigest != oldDigest {
		t.Fatalf("adopted Worker snapshot: %+v, %v", records, err)
	}
	sessions["w-old"].finish(t, "Adopted Worker finished.")
	wake := nextValue(t, ctx, sessions[leadActor.ID].steers)
	for _, value := range []string{"worker_finished", fmt.Sprintf(`"record_id":%d`, id),
		oldDigest, `"applicability":"unknown"`, "Lead Issue snapshot unavailable"} {
		if !strings.Contains(wake, value) {
			t.Fatalf("adopted Lead delivery missing %q: %s", value, wake)
		}
	}
	if strings.Contains(wake, cfg.VerificationIssueDigest) {
		t.Fatalf("adopted Lead delivery used an undelivered Issue snapshot: %s", wake)
	}
}

// TestWorkerArtifactRetentionSurvivesWorktreeRemoval drives the retained
// artifact path end to end: a Worker retains a GB-scale sparse evidence
// file from its own worktree, records verification with the managed
// reference, and the Lead completion wake plus candidate verification keep
// resolving the entry after the worker worktree is removed.
func TestWorkerArtifactRetentionSurvivesWorktreeRemoval(t *testing.T) {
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
	// GB-scale sparse synthetic artifact inside the worker worktree.
	const sparseSize = 1 << 30
	sparseSource := filepath.Join(workerDir, "trace.bin")
	sparse, err := os.OpenFile(sparseSource, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("trace-head\n"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("trace-tail\n"), sparseSize-11); err != nil {
		t.Fatal(err)
	}
	sparse.Close()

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
	worker, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "unit", Prompt: "implement unit"})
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
	if ref.Size != sparseSize {
		t.Fatalf("retained sparse size: %d", ref.Size)
	}
	// A second small retained artifact with no verification record: the
	// completion handoff must surface it from the exact run alone (an
	// interrupted Worker, dirty worktree or raw diagnostic scenario).
	smallSource := filepath.Join(workerDir, "small-diagnostic.txt")
	if err := os.WriteFile(smallSource, []byte("small retained diagnostic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	smallFile, err := os.Open(smallSource)
	if err != nil {
		t.Fatal(err)
	}
	smallRef, err := runlog.RetainArtifact(logRoot, h.task, worker.WorkerID, turn.ID, "small-diagnostic.txt", smallFile)
	smallFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The record capture requires a clean worktree: fold the retained
	// diagnostic into the single worker commit and report from the exact
	// amended HEAD so the candidate carries every declared scope.
	gitT(t, workerDir, "add", "-A")
	gitT(t, workerDir, "commit", "-q", "--amend", "-m", "worker change")
	tested = gitT(t, workerDir, "rev-parse", "HEAD")
	info, err := os.Stat(filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", worker.WorkerID,
		strconv.FormatInt(turn.ID, 10), "trace.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if blocks := info.Sys().(*syscall.Stat_t).Blocks; info.Size() != sparseSize || blocks > 1024 {
		t.Fatalf("sparse retention ballooned: size=%d blocks=%d", info.Size(), blocks)
	}

	// Production record path binds the reference to task, worker and turn.
	recordID, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-artifact-1", WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: ref.String(),
	})
	if err != nil || recordID == 0 {
		t.Fatalf("RecordVerification: id=%d err=%v", recordID, err)
	}
	// A reference bound to another turn is not reusable as this record's
	// artifact entry.
	foreign := ref
	foreign.TurnID = turn.ID + 1
	foreign.PubID = "0123456789abcdef0123456789abcdef"
	if _, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-artifact-2", WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: foreign.String(),
	}); err == nil || !strings.Contains(err.Error(), "does not match this task, Worker and recording turn") {
		t.Fatalf("foreign turn reference accepted: %v", err)
	}

	// A truncated managed reference — its final filename omitted — is
	// rejected input at the recording entry, before persisting or
	// replaying; the exact printed reference stays the only acceptable
	// citation.
	truncated := strings.TrimSuffix(ref.String(), ref.Name)
	truncatedEntry := WorkerVerification{
		Identifier: "unit", Command: "sh check.sh", Result: verification.ResultPass,
		Scopes: []string{"check.sh", "src"}, ExpectedHead: tested, ArtifactIndex: truncated,
	}
	_, err = h.c.RecordVerification(h.ctx, worker.WorkerID, "req-truncated", truncatedEntry)
	if err == nil || !strings.Contains(err.Error(), "malformed") || !strings.Contains(err.Error(), "cv-worker artifact-put") {
		t.Fatalf("truncated managed reference accepted: %v", err)
	}
	// The exact same request ID replays to the same rejection: no ledger
	// row exists for the malformed input and no replay path resurrects it.
	if _, err := h.c.RecordVerification(h.ctx, worker.WorkerID, "req-truncated", truncatedEntry); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("repeated truncated request replayed instead of rejected: %v", err)
	}

	// The worker worktree disappears (post-close) before the Lead wakes.
	if err := os.RemoveAll(workerDir); err != nil {
		t.Fatal(err)
	}
	leadSession.finish(t, "The Worker turn is in flight.")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	workerSession.finish(t, "Worker finished; retained trace as "+ref.String()+".")
	wake := nextValue(t, h.ctx, leadSession.initial)
	for _, value := range []string{"worker_finished", fmt.Sprintf(`"record_id":%d`, recordID),
		ref.String(), `"artifact_status":"ok"`, tested, digest, `"result":"pass"`, "cherry-pick",
		// The retained-artifact handoff lists both entries of the exact
		// run — the recorded trace and the unrecorded diagnostic — even
		// though the worker worktree is already gone.
		"run_artifacts", smallRef.String(), `"name":"small-diagnostic.txt"`} {
		if !strings.Contains(wake, value) {
			t.Fatalf("wake missing %q: %s", value, wake)
		}
	}
	// The assembled wake stays bounded and its size is independent of the
	// retained contents: 1 GiB sparse plus small text add only references.
	if len(wake) > 16384 {
		t.Fatalf("production wake grew with the retained contents: %d bytes", len(wake))
	}
	t.Logf("production Lead wake length with a 1 GiB sparse and one small retained artifact: %d bytes", len(wake))
	// The injected advisory stays bounded regardless of the artifact size.
	if len(wake) > 8192 {
		t.Fatalf("advisory grew with the 1 GiB artifact: %d bytes", len(wake))
	}
	t.Logf("wake advisory length with a 1 GiB retained artifact: %d bytes", len(wake))

	// Candidate: cherry-pick onto Lead after an unrelated commit, then
	// consume the evidence through the shared candidate-verification
	// boundary that Engine.review composes into the reviewer prompt.
	if err := os.WriteFile(filepath.Join(lead, "base.txt"), []byte("lead work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, lead, "commit", "-a", "-q", "-m", "unrelated lead work")
	gitT(t, lead, "cherry-pick", tested)
	candidate := gitT(t, lead, "rev-parse", "HEAD")
	if candidate == tested {
		t.Fatal("cherry-pick did not produce a distinct candidate SHA")
	}
	engine := &Engine{Store: h.db, Worktrees: &Worktrees{}, LogRoot: logRoot}
	requirements := []review.Requirement{{Kind: review.Manual, Name: "unit", Command: "sh check.sh"}}
	report := engine.observeCandidateVerification(ctx, h.task.ID, lead,
		verification.Candidate{Commit: candidate, IssueDigest: digest}, requirements, nil)
	if len(report.Items) != 1 {
		t.Fatalf("candidate report: %+v", report)
	}
	item := report.Items[0]
	if item.Status != verification.ValidLocal || item.ArtifactStatus != runlog.ArtifactStatusOK ||
		item.Artifact != ref.String() || item.TestedHEAD != tested || item.RecordID != recordID {
		t.Fatalf("candidate artifact proof: %+v", item)
	}

	// Bounded range equality on the retained artifact after the worker
	// worktree is gone. These checks use the test context because candidate
	// verification can outlive the controller harness deadline.
	task, err := h.db.Task(ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, more, err := runlog.ReadArtifactRange(logRoot, task, ref, sparseSize-11, runlog.MaxArtifactReadLength)
	if err != nil || string(data) != "trace-tail\n" || more {
		t.Fatalf("post-close tail range: %q more=%t (%v)", data, more, err)
	}
	data, _, err = runlog.ReadArtifactRange(logRoot, task, ref, 0, 11)
	if err != nil || string(data) != "trace-head\n" {
		t.Fatalf("post-close head range: %q (%v)", data, err)
	}

	// A missing managed entry shows the record as missing evidence for the
	// candidate: never as eligible proof, with the concrete entry visible.
	managed := filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", worker.WorkerID,
		strconv.FormatInt(turn.ID, 10), "trace.bin")
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	item = engine.observeCandidateVerification(ctx, h.task.ID, lead,
		verification.Candidate{Commit: candidate, IssueDigest: digest}, requirements, nil).Items[0]
	if item.Status != verification.Missing || item.ArtifactStatus != runlog.ArtifactStatusMissing ||
		!strings.Contains(item.Cause, ref.String()) || item.TestedHEAD != tested {
		t.Fatalf("missing artifact degradation: %+v", item)
	}
}

// reviewerRootRestoreWorktrees drives the real review dispatch against the
// actual workspace while restoring a healthy log root exactly between the
// prompt composition (whose candidate observation must see the unavailable
// root) and the reviewer run-log open (which needs it writable).
type reviewerRootRestoreWorktrees struct {
	fakeReviewWorktrees
	ws       Workspace
	restore  func()
	restored bool
}

func (w *reviewerRootRestoreWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	return w.ws, nil
}

func (w *reviewerRootRestoreWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	return w.ws.BaseSHA, nil
}

func (w *reviewerRootRestoreWorktrees) PrepareReview(ctx context.Context, ws Workspace, head string) (Workspace, error) {
	if !w.restored {
		w.restored = true
		w.restore()
	}
	return w.fakeReviewWorktrees.PrepareReview(ctx, ws, head)
}

// TestReviewerDispatchRootUnavailableBoundPassStaysMissing drives the actual
// Engine.review dispatch with one candidate-bound pass whose managed entry
// resolves against an unavailable log root: the delivered reviewer prompt must
// keep the observation MISSING with the precise reference, the bounded redacted
// root cause and the classified root flag — usable recovery — while every
// gate-observable field keeps its established semantics.
func TestReviewerDispatchRootUnavailableBoundPassStaysMissing(t *testing.T) {
	engine, task, _, fworktrees, dir := newReviewerFixture(t)
	ctx := t.Context()
	gitT(t, dir, "init", "-b", "dev")
	if err := os.WriteFile(filepath.Join(dir, "one"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "--all")
	gitT(t, dir, "commit", "-qm", "fixture")
	head := gitT(t, dir, "rev-parse", "HEAD")
	fworktrees.head[dir] = head
	issueBody := "Fix it.\n\n## Verification\n\n- Manual: unit | make unit\n"
	digest := issueReviewDigest(issueBody)
	logRoot := engine.LogRoot
	ref := retainFixtureArtifact(t, ctx, logRoot, task, "w-unit", 5, "unit.log", "unit output\n")
	ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
		Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: ref}
	var err error
	if ev.Binding, err = verification.Capture(ctx, dir, digest, ev.Scopes); err != nil {
		t.Fatal(err)
	}
	record, _, err := engine.Store.AddVerification(ctx, task.ID, "w-unit:req-ok", ev)
	if err != nil {
		t.Fatal(err)
	}

	// The log root becomes a regular file for the observation; the worktree
	// seam restores it before the reviewer's own run log opens.
	if err := os.Rename(logRoot, logRoot+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logRoot, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.Remove(logRoot); err != nil {
			t.Error(err)
		}
		if err := os.Rename(logRoot+".saved", logRoot); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		if _, statErr := os.Stat(logRoot + ".saved"); statErr == nil {
			restore()
		}
	})

	ws := Workspace{Dir: dir, BaseSHA: head, Branch: task.Branch}
	remote := &verificationReviewRemote{
		fakeReviewGitHub: fakeReviewGitHub{pr: merge.PullRequest{Number: task.PRNumber, URL: task.PRURL,
			State: "open", Title: "fixture title", Body: "fixture body", HeadSHA: head, HeadBranch: task.Branch,
			BaseBranch: "dev", BaseSHA: head, SameRepositoryHead: true, ChecksGreen: true}},
		issue: issue.Issue{Repo: task.Repo, Number: task.IssueNumber, State: "open", Body: issueBody},
	}
	repo := config.Repo{Repo: task.Repo, BaseBranch: "dev", GitMergeQueue: &config.GitMergeQueue{},
		Roles: config.Roles{Reviewer: config.Role{Backend: "pi", Model: "test-reviewer"}}}
	engine.GitHub = remote
	engine.Worktrees = &reviewerRootRestoreWorktrees{fakeReviewWorktrees: *fworktrees, ws: ws, restore: restore}

	stop := errors.New("fixture captured reviewer prompt")
	var prompt string
	engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		prompt = req.Prompt
		return Result{}, stop
	})
	if err := engine.review(ctx, &task, repo); !errors.Is(err, stop) {
		t.Fatalf("review dispatch did not reach the reviewer: %v", err)
	}
	_, raw, found := strings.Cut(prompt, "Daemon verification observations for this HEAD (JSON data):\n")
	if !found {
		t.Fatalf("reviewer prompt lost the verification observations: %s", prompt)
	}
	line, _, _ := strings.Cut(raw, "\n")
	var report candidateVerification
	if err := json.Unmarshal([]byte(line), &report); err != nil {
		t.Fatalf("observations decode: %v (%s)", err, line)
	}
	if report.Head != head || len(report.Items) != 1 {
		t.Fatalf("verification observations: %+v", report)
	}
	item := report.Items[0]
	if item.Identifier != "unit" || item.Status != verification.Missing ||
		item.ArtifactStatus != runlog.ArtifactStatusMissing || !item.ArtifactRootUnavailable ||
		item.Artifact != ref || item.RecordID != record.ID || item.TestedHEAD != head {
		t.Fatalf("root-unavailable bound pass degraded wrong: %+v", item)
	}
	if !strings.Contains(item.Cause, "cannot open the log root: not a directory") ||
		!strings.Contains(item.ArtifactCause, ref) ||
		!strings.Contains(item.ArtifactCause, "evidence stays missing until the log root is available") ||
		strings.ContainsAny(item.ArtifactCause, "\n\r") || strings.Contains(item.ArtifactCause, logRoot) {
		t.Fatalf("root-unavailable cause lost the concrete entry and recovery: %+v", item)
	}
	// The delivered observations stay pure machine-readable evidence: no
	// unavailable read or listing action rides the root failure.
	if strings.Contains(line, "cv-worker") {
		t.Fatalf("observations direct the reviewer to reads against the unavailable root: %s", line)
	}
	t.Logf("delivered reviewer observation for the root-unavailable bound pass: %s", line)
}

// TestCandidateVerificationPromptNamesRootRecoveryOnlyWhenObserved pins the
// delivered Reviewer message: the typed root condition renders the explicit
// restore-with-daemon-owner / keep-missing recovery once, and a dispatch
// whose observations resolved without it stays pure machine-readable data.
func TestCandidateVerificationPromptNamesRootRecoveryOnlyWhenObserved(t *testing.T) {
	ref := "cv-artifact:v1:t-fixture:w-unit:5:9:0123456789abcdef0123456789abcdef:unit.log"
	healthy := candidateVerification{Items: []candidateVerificationItem{{
		Identifier: "unit", Artifact: ref, ArtifactStatus: runlog.ArtifactStatusOK, Status: verification.ValidLocal,
	}}}
	prompt := healthy.prompt()
	if strings.Contains(prompt, "log root") || strings.Contains(prompt, "daemon owner") {
		t.Fatalf("healthy observations grew root recovery prose: %s", prompt)
	}
	if !strings.Contains(prompt, ref) {
		t.Fatalf("healthy observations lost the reference: %s", prompt)
	}
	blocked := candidateVerification{Items: []candidateVerificationItem{{
		Identifier: "unit", Artifact: ref, ArtifactStatus: runlog.ArtifactStatusMissing,
		ArtifactRootUnavailable: true, Status: verification.Missing,
	}}}
	prompt = blocked.prompt()
	if !strings.Contains(prompt, "restore the log root along its configuration or access path") ||
		!strings.Contains(prompt, "daemon owner") || !strings.Contains(prompt, "keep that evidence missing until it is available") ||
		strings.Count(prompt, "The log root was unreachable") != 1 {
		t.Fatalf("root-unavailable observations lost the explicit recovery: %s", prompt)
	}
	if !strings.Contains(prompt, ref) {
		t.Fatalf("root-unavailable observations lost the exact reference: %s", prompt)
	}
}

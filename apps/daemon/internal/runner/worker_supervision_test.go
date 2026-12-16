package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerAssignmentPromptDelegatePi(t *testing.T) {
	spec := WorkerSpec{
		Label:  "slots",
		Prompt: "Implement slot query support.",
	}

	codexWithPi := workerAssignmentPrompt(spec, config.Role{
		Backend: config.BackendCodex,
		Model:   "default",
		DelegatePi: &config.PiDelegate{
			Provider: "zai-coding-cn",
			Model:    "glm-5.3-flash",
		},
	})
	for _, want := range []string{
		"Local Pi sub-execution protocol:",
		"pi --provider zai-coding-cn --model glm-5.3-flash -p --",
		"pi --continue --provider zai-coding-cn --model glm-5.3-flash -p --",
		"Run full-suite regressions and long -race loops yourself after Pi exits.",
		"split the work into 2-3 short, scoped Pi calls",
		"exit 130 or 124",
		"no background Pi child process remains running",
	} {
		if !strings.Contains(codexWithPi, want) {
			t.Fatalf("expected Codex-supervised Pi prompt to contain %q, got:\n%s", want, codexWithPi)
		}
	}

	plainPi := workerAssignmentPrompt(spec, config.Role{
		Backend: config.BackendPi,
		Model:   "zai-coding-cn/glm-5.3-flash",
	})
	if strings.Contains(plainPi, "Local Pi sub-execution protocol:") {
		t.Fatalf("plain Pi worker prompt must not include Codex supervision protocol:\n%s", plainPi)
	}

	plainCodex := workerAssignmentPrompt(spec, config.Role{
		Backend: config.BackendCodex,
		Model:   "default",
	})
	if strings.Contains(plainCodex, "Local Pi sub-execution protocol:") {
		t.Fatalf("plain Codex worker prompt without delegate_pi must not include Pi protocol:\n%s", plainCodex)
	}
}

func TestLeadPromptRightSizedDelegation(t *testing.T) {
	prompt := leadPrompt(
		config.Repo{Repo: "ai-daming/clickvibe", BaseBranch: "v2"},
		discovery.Issue{Number: 258, Title: "Test"},
		"base-sha", nil, "", "",
	)
	words := strings.Join(strings.Fields(prompt), " ")
	for _, want := range []string{
		"identify what can make useful progress now and what requires a prerequisite",
		"Run work in parallel when it helps delivery or verification",
		"a clear, verifiable deliverable",
		"an agreed interface before the other side is implemented",
		"Keep changes that must evolve together with one Worker",
		"Integrate prerequisite commits before dispatching work that needs them",
		"Use cv-worker talk to coordinate during execution and cv-worker send for formal changes to assignments",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("leadPrompt missing %q", want)
		}
	}
	if strings.Contains(words, "for small or single-module changes, use one worker end to end") ||
		strings.Contains(words, "Spawn multiple parallel workers only when modules have clear, independent boundaries") {
		t.Error("leadPrompt retained the old single-module or module-boundary dispatch rule")
	}
}

func initTestRepoForActorWorktree(t *testing.T) (Worktrees, Workspace) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	runGitCmd(t, root, "init", "--bare", remote)

	seed := filepath.Join(root, "seed")
	runGitCmd(t, root, "clone", remote, seed)
	runGitCmd(t, seed, "config", "user.name", "Test")
	runGitCmd(t, seed, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(seed, "client.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "stream.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "other.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, seed, "add", ".")
	runGitCmd(t, seed, "commit", "-m", "init")
	runGitCmd(t, seed, "branch", "-M", "main")
	runGitCmd(t, seed, "push", "-u", "origin", "main")

	worktrees := Worktrees{
		Root:       filepath.Join(root, "wt"),
		resolveURL: func(config.Repo) string { return remote },
	}
	ws, err := worktrees.Prepare(ctx, config.Repo{Repo: "ai-daming/demo", BaseBranch: "main"}, 1, 1)
	if err != nil {
		t.Fatalf("Prepare() err = %v", err)
	}
	return worktrees, ws
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestFinalizeActorWorktreeIsolatedCommitsAndProtections(t *testing.T) {
	ctx := context.Background()
	worktrees, leadWS := initTestRepoForActorWorktree(t)

	// Two independent worker worktrees edit the same tracked file. Legacy
	// TargetFiles do not constrain or block either finalize, and each commit
	// stays isolated in its own worktree.
	sub1, err := worktrees.CreateSubtask(ctx, leadWS, "w-isolated-1")
	if err != nil {
		t.Fatalf("CreateSubtask(1): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub1.Dir, "client.go"), []byte("package demo\n// first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor1 := store.Actor{
		ID: "w-isolated-1", Role: "worker", Label: "first",
		WorktreePath: sub1.Dir, BaseSHA: sub1.BaseSHA, TargetFiles: []string{"other.go"},
	}
	changed1, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor1, true)
	if err != nil {
		t.Fatalf("FinalizeActorWorktree(1) err = %v", err)
	}
	if !slices.Equal(changed1, []string{"client.go"}) {
		t.Fatalf("changed1 = %v, want [client.go]", changed1)
	}
	head1 := runGitCmd(t, sub1.Dir, "rev-parse", "HEAD")
	if head1 == sub1.BaseSHA || runGitCmd(t, sub1.Dir, "rev-parse", "HEAD^") != sub1.BaseSHA {
		t.Fatalf("worker 1 did not commit directly on its frozen base: %s", head1)
	}

	sub2, err := worktrees.CreateSubtask(ctx, leadWS, "w-isolated-2")
	if err != nil {
		t.Fatalf("CreateSubtask(2): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub2.Dir, "client.go"), []byte("package demo\n// second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor2 := store.Actor{
		ID: "w-isolated-2", Role: "worker", Label: "second",
		WorktreePath: sub2.Dir, BaseSHA: sub2.BaseSHA, TargetFiles: []string{"stream.go"},
	}
	changed2, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor2, true)
	if err != nil {
		t.Fatalf("FinalizeActorWorktree(2) err = %v", err)
	}
	if !slices.Equal(changed2, []string{"client.go"}) {
		t.Fatalf("changed2 = %v, want [client.go]", changed2)
	}
	head2 := runGitCmd(t, sub2.Dir, "rev-parse", "HEAD")
	if head2 == sub2.BaseSHA || head2 == head1 || runGitCmd(t, sub2.Dir, "rev-parse", "HEAD^") != sub2.BaseSHA {
		t.Fatalf("worker 2 did not create an isolated commit: head1=%s head2=%s", head1, head2)
	}
	if got := runGitCmd(t, sub1.Dir, "rev-parse", "HEAD"); got != head1 {
		t.Fatalf("worker 2 finalize moved worker 1 HEAD: got %s, want %s", got, head1)
	}
	if content, err := os.ReadFile(filepath.Join(sub1.Dir, "client.go")); err != nil || string(content) != "package demo\n// first\n" {
		t.Fatalf("worker 1 worktree changed: %q (%v)", content, err)
	}

	// A non-ancestor base is still rejected without committing.
	sub3, err := worktrees.CreateSubtask(ctx, leadWS, "w-isolated-3")
	if err != nil {
		t.Fatalf("CreateSubtask(3): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub3.Dir, "other.go"), []byte("package demo\n// rejected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unrelated := runGitCmd(t, sub3.Dir, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"commit-tree", "HEAD^{tree}", "-m", "unrelated base")
	actor3 := store.Actor{
		ID: "w-isolated-3", Role: "worker", Label: "third",
		WorktreePath: sub3.Dir, BaseSHA: unrelated,
	}
	if _, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor3, true); err == nil || !strings.Contains(err.Error(), "frozen base") {
		t.Fatalf("non-ancestor finalize err = %v, want frozen base failure", err)
	}
	if head := runGitCmd(t, sub3.Dir, "rev-parse", "HEAD"); head != sub3.BaseSHA {
		t.Fatalf("rejected finalize committed HEAD %s, want %s", head, sub3.BaseSHA)
	}
}

func TestControllerWorkerReportsActualChangedFiles(t *testing.T) {
	h := newControllerHarness(t, time.Hour, func(_ context.Context, _ store.Actor, commit bool) ([]string, error) {
		if !commit {
			return nil, nil
		}
		return []string{"actual.go"}, nil
	})

	ctx := h.ctx
	lead := nextValue(t, ctx, h.lead)
	nextValue(t, ctx, lead.initial)

	worker, driver := h.startWorker(t, "actual", "planned.go")
	lead.finish(t, "waiting for worker")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	driver.finish(t, "done with actual change")
	prompt := nextValue(t, ctx, lead.initial)
	if !strings.Contains(prompt, `"kind":"worker_finished"`) || !strings.Contains(prompt, worker.WorkerID) ||
		!strings.Contains(prompt, `"changed_files":["actual.go"]`) {
		t.Fatalf("worker_finished did not list actual changed files: %s", prompt)
	}
	if strings.Contains(prompt, "planned.go") || strings.Contains(prompt, "out_of_scope_files") {
		t.Fatalf("worker_finished carried planned paths or out-of-scope advisory: %s", prompt)
	}

	donePayload, _ := json.Marshal(leadResult{Status: "done", Summary: "all set"})
	lead.finish(t, string(donePayload))
	if res := nextValue(t, ctx, h.exit); res.err != nil {
		t.Fatalf("controller Run err = %v", res.err)
	}
}

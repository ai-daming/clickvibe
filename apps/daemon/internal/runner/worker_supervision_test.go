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
		Label:       "slots",
		Prompt:      "Implement slot query support.",
		TargetFiles: []string{"apps/feishu-bridge/internal/daemonclient/client.go"},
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
		"Assigned file boundaries:\n- apps/feishu-bridge/internal/daemonclient/client.go",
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
		"a distinct write scope and a clear, verifiable deliverable",
		"an agreed interface before the other side is implemented",
		"Keep changes that must evolve together with one Worker",
		"Integrate prerequisite commits before dispatching work that needs them",
		"Use cv-worker talk to coordinate during execution and cv-worker send for formal changes to assignments",
		"out_of_scope_files",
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

func TestFinalizeActorWorktreeConflictAwareFileScope(t *testing.T) {
	ctx := context.Background()
	worktrees, leadWS := initTestRepoForActorWorktree(t)

	// 1. Out-of-scope edit with NO conflicting active peer commits cleanly and reports advisory out_of_scope_files.
	sub1, err := worktrees.CreateSubtask(ctx, leadWS, "w-advisory")
	if err != nil {
		t.Fatalf("CreateSubtask(1): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub1.Dir, "client.go"), []byte("package demo\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub1.Dir, "stream.go"), []byte("package demo\n// one-line adapter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor1 := store.Actor{
		ID:           "w-advisory",
		Role:         "worker",
		Label:        "slots",
		WorktreePath: sub1.Dir,
		BaseSHA:      sub1.BaseSHA,
		TargetFiles:  []string{"client.go"},
	}
	disjointPeer := []PeerScope{{WorkerID: "w-peer", Label: "other-work", TargetFiles: []string{"other.go"}}}
	changed, outOfScope, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor1, true, disjointPeer)
	if err != nil {
		t.Fatalf("expected non-conflicting out-of-scope edit to succeed, got err = %v", err)
	}
	if !slices.Equal(changed, []string{"client.go", "stream.go"}) {
		t.Fatalf("changed = %v, want [client.go stream.go]", changed)
	}
	if !slices.Equal(outOfScope, []string{"stream.go"}) {
		t.Fatalf("outOfScope = %v, want [stream.go]", outOfScope)
	}
	if head := runGitCmd(t, sub1.Dir, "rev-parse", "HEAD"); head == sub1.BaseSHA {
		t.Fatal("expected non-conflicting out-of-scope edits to be committed")
	}

	// 2. Out-of-scope edit CONFLICTING with an active peer's TargetFiles is hard-blocked without committing.
	sub2, err := worktrees.CreateSubtask(ctx, leadWS, "w-conflict")
	if err != nil {
		t.Fatalf("CreateSubtask(2): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub2.Dir, "other.go"), []byte("package demo\n// colliding edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor2 := store.Actor{
		ID:           "w-conflict",
		Role:         "worker",
		Label:        "slots",
		WorktreePath: sub2.Dir,
		BaseSHA:      sub2.BaseSHA,
		TargetFiles:  []string{"client.go"},
	}
	_, outOfScope2, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor2, true, disjointPeer)
	if err == nil {
		t.Fatal("expected conflicting out-of-scope edit to fail")
	}
	if !strings.Contains(err.Error(), `"other.go"`) || !strings.Contains(err.Error(), "w-peer (other-work)") {
		t.Fatalf("conflict error missing file or peer worker info: %v", err)
	}
	if !slices.Equal(outOfScope2, []string{"other.go"}) {
		t.Fatalf("outOfScope2 = %v, want [other.go]", outOfScope2)
	}
	if head := runGitCmd(t, sub2.Dir, "rev-parse", "HEAD"); head != sub2.BaseSHA {
		t.Fatal("conflicting out-of-scope edit must not be committed")
	}
}

func TestControllerWorkerOutOfScopeAdvisoryAndConflict(t *testing.T) {
	h := newControllerHarness(t, time.Hour)
	var peerSaw []PeerScope
	h.c.config.WorkerChanges = func(_ context.Context, actor store.Actor, commit bool, peers []PeerScope) ([]string, []string, error) {
		peerSaw = peers
		if !commit {
			return nil, nil, nil
		}
		changed := append([]string{}, actor.TargetFiles...)
		changed = append(changed, "stream.go")
		outOfScope := outOfScopeFiles(changed, actor.TargetFiles)
		if file, peer, conflict := findPeerScopeConflict(outOfScope, peers); conflict {
			return changed, outOfScope, &scopeConflictErr{file: file, peer: peer}
		}
		return changed, outOfScope, nil
	}

	ctx := h.ctx
	lead := nextValue(t, ctx, h.lead)
	nextValue(t, ctx, lead.initial)

	// Spawn two parallel workers with disjoint TargetFiles.
	_, d1 := h.startWorker(t, "slots", "client.go")
	w2, d2 := h.startWorker(t, "triage", "triage.go")

	lead.finish(t, "waiting for workers")

	// w1 finishes touching out-of-scope "stream.go", which does NOT overlap w2 ("triage.go").
	d1.finish(t, "done with stream adapter")
	leadPrompt1 := nextValue(t, ctx, lead.initial)
	if !strings.Contains(leadPrompt1, `"kind":"worker_finished"`) || !strings.Contains(leadPrompt1, `"out_of_scope_files":["stream.go"]`) {
		t.Fatalf("expected worker_finished with advisory out_of_scope_files, got:\n%s", leadPrompt1)
	}
	if len(peerSaw) != 1 || peerSaw[0].WorkerID != w2.WorkerID {
		t.Fatalf("expected active peer scope to include w2 (%s), got %+v", w2.WorkerID, peerSaw)
	}

	// Now spawn w3 owning "stream.go" and finish w2 which also touches "stream.go" -> hard conflict!
	w3, d3 := h.startWorker(t, "stream-owner", "stream.go")

	lead.finish(t, "waiting for w2 and w3")
	d2.finish(t, "done with colliding stream edit")
	leadPrompt2 := nextValue(t, ctx, lead.initial)
	if !strings.Contains(leadPrompt2, `"kind":"worker_failed"`) || !strings.Contains(leadPrompt2, w3.WorkerID) || !strings.Contains(leadPrompt2, "stream.go") {
		t.Fatalf("expected worker_failed naming conflict file and peer %s, got:\n%s", w3.WorkerID, leadPrompt2)
	}

	// Cleanly finish remaining worker and Lead so controller exits.
	lead.finish(t, "waiting for w3")
	d3.finish(t, "stream-owner done")
	_ = nextValue(t, ctx, lead.initial)
	donePayload, _ := json.Marshal(leadResult{Status: "done", Summary: "all set"})
	lead.finish(t, string(donePayload))

	if res := nextValue(t, ctx, h.exit); res.err != nil {
		t.Fatalf("controller Run err = %v", res.err)
	}
}

type scopeConflictErr struct {
	file string
	peer PeerScope
}

func (e *scopeConflictErr) Error() string {
	return `worker changed "` + e.file + `" outside its file assignment, conflicting with active worker ` + e.peer.WorkerID + " (" + e.peer.Label + ")"
}

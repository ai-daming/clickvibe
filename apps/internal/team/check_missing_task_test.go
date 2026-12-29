package team

// Failure-path tests for the ordinary claim's task-scoped EnvMissing
// producer (#1024, Runner wave): a proved pre-start missing-tool fact at a
// formal project check pauses the lease as a task wait with confirmed
// progress head only when the worktree proves it, and every unproved,
// cache-scoped or cancelled case keeps the ordinary failure path.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func taskGapJob(t *testing.T, repo, base string) protocol.Job {
	t.Helper()
	return protocol.Job{
		Base:   base,
		Branch: "clickvibe/tk",
		Claim:  "tk-claim",
		Project: protocol.Project{
			Name: "p", Base: "main",
			Checks: [][]string{{"node", "--version"}},
		},
	}
}

func provedNodeGap(index int, argv []string) *checkMissingError {
	return &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Node, Version: "99.99.99", Stage: execprep.StageReleaseEntry, Command: "node",
		Err: errors.New("provisioned release has no executable node"),
	}, index: index, argv: argv}
}

// A proved gap with a clean, pinned worktree reports the task-scoped gap
// with the confirmed progress head and the exact check binding.
func TestTaskEnvMissingConfirmedHead(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	head := commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", base: head, session: "s"}
	cm := provedNodeGap(2, []string{"node", "--version"})
	res, ok := tw.taskEnvMissingResult(context.Background(), cm)
	if !ok {
		t.Fatal("a proved gap on a clean pinned worktree must produce the task report")
	}
	m := res.EnvMissing
	if m == nil || !m.Valid() {
		t.Fatalf("the task report must be valid: %+v", m)
	}
	if m.Scope != protocol.EnvScopeTask || m.Base != base || m.Head != head {
		t.Fatalf("binding mismatch: scope=%q base=%q head=%q", m.Scope, m.Base, m.Head)
	}
	if m.CheckIndex != 2 || m.ArgvDigest != protocol.EnvMissingArgvDigest([]string{"node", "--version"}) {
		t.Fatalf("check binding mismatch: index=%d digest=%q", m.CheckIndex, m.ArgvDigest)
	}
	if m.Stage != protocol.EnvStageReleaseEntry || m.Tool != "node" {
		t.Fatalf("gap identity mismatch: stage=%q tool=%q", m.Stage, m.Tool)
	}
	if m.CandidateBase != "" || m.Synth != "" || m.SynthTree != "" {
		t.Fatalf("queue-only fields must stay absent: %+v", m)
	}
	if res.Status != "wait" || res.Wait != nil || !strings.Contains(res.Evidence, "progress confirmed at") {
		t.Fatalf("unexpected result: status=%q wait=%v evidence=%q", res.Status, res.Wait, res.Evidence)
	}
}

// A dirty worktree means progress cannot be confirmed: the report still
// carries the proved gap, but Head stays empty and never claims a lossless
// recovery.
func TestTaskEnvMissingUnconfirmedHeadKeepsScene(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tk")
	commitFile(t, repo, "clickvibe/tk", "w.txt", "work\n", "work")
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("unsaved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := taskGapJob(t, repo, base)
	tw := &team{job: j, repo: repo, branch: "clickvibe/tk", session: "s"}
	res, ok := tw.taskEnvMissingResult(context.Background(), provedNodeGap(0, []string{"node", "--version"}))
	if !ok {
		t.Fatal("a proved gap must still be reported when progress is unconfirmed")
	}
	if res.EnvMissing.Head != "" {
		t.Fatalf("an unconfirmed head must never travel: %q", res.EnvMissing.Head)
	}
	if !strings.Contains(res.Evidence, "progress not confirmed") {
		t.Fatalf("the report must say the progress is unconfirmed: %q", res.Evidence)
	}
}

// An unproved refusal (generic acquisition failure) keeps the ordinary
// failure path: no task report is produced.
func TestTaskEnvMissingRefusedForGenericStage(t *testing.T) {
	tw := &team{job: taskGapJob(t, t.TempDir(), ""), session: "s"}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Go, Version: "1.22.0", Stage: execprep.StageProvision, Command: "go",
		Err: errors.New("download failed"),
	}, index: 0, argv: []string{"go", "version"}}
	if _, ok := tw.taskEnvMissingResult(context.Background(), cm); ok {
		t.Fatal("a generic provision gap must never produce a task report")
	}
}

// The task scope carries no cache report: its positive proof belongs to
// the queue scope alone, per the settlement binding.
func TestTaskEnvMissingRefusedForCacheStage(t *testing.T) {
	repo := initRepo(t)
	base := gitOut2(t, repo, "rev-parse", "main")
	tw := &team{job: taskGapJob(t, repo, base), repo: repo, session: "s"}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Go, Stage: execprep.StageCache, Command: "go",
		Err: errors.New("no managed tool cache is configured"),
	}, index: 0, argv: []string{"go", "build", "./..."}}
	if _, ok := tw.taskEnvMissingResult(context.Background(), cm); ok {
		t.Fatal("the task scope must never carry a cache report")
	}
}

// A cancelled run is an interruption, never an environment fact.
func TestTaskEnvMissingRefusedOnCancellation(t *testing.T) {
	tw := &team{job: taskGapJob(t, t.TempDir(), ""), session: "s"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := tw.taskEnvMissingResult(ctx, provedNodeGap(0, []string{"node", "--version"})); ok {
		t.Fatal("a cancellation must never produce a task report")
	}
}

// The platform isolation tool's own absence is a proved pre-start
// isolation fact (#1024); the probe reports it without starting anything.
func TestSandboxToolUsable(t *testing.T) {
	if err := SandboxToolUsable(); err != nil {
		t.Fatalf("a healthy platform isolation must pass: %v", err)
	}
	old := fsboxToolPath
	fsboxToolPath = filepath.Join(t.TempDir(), "missing-sandbox-tool")
	t.Cleanup(func() { fsboxToolPath = old })
	if err := SandboxToolUsable(); err == nil {
		t.Fatal("an unusable isolation tool must fail the probe")
	}
}

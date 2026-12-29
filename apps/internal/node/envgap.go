package node

// The Runner's own pre-start preparation for an ordinary claim
// (Issue #1024, Runner wave): before a Team starts, the claim's Git, the
// required external CLI entries, the filesystem isolation tool and the
// claim's temp directory are retested, and a proved refusal becomes a
// task-scoped EnvMissing wait result instead of a code failure. Nothing
// started, so no progress is lost and no external write happened.
//
// The producer is conservative by construction: only the typed refusals
// below — the git binary itself failing to start, a required CLI name not
// resolvable on PATH, the platform isolation tool unusable, a temp
// directory refusing a real write — become gaps. Ordinary Git transfer,
// network, disk and permission errors keep the ordinary failure path and
// are never exempted by category.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// envGapLineLimit matches the shared EnvMissing cause bound; the gap stays
// a single bounded, redacted line with its trailing cause preserved.
const envGapLineLimit = 512

// prestartGap is one proved pre-start environment gap on an ordinary
// claim: the stage names the preparation phase (one of the task-only
// EnvStage values), tool the single missing command's name ("" for the
// sandbox and tmpdir stages, which name no command), and err the actual
// refusal. It is never a command exit: nothing was started.
type prestartGap struct {
	stage string
	tool  string
	err   error
}

func (g *prestartGap) Error() string {
	line := fmt.Sprintf("%s %q: %v", g.stage, g.tool, g.err)
	line = strings.ToValidUTF8(line, "\uFFFD")
	line = p.ExecutionDiagnosticSummary(line, utf8.RuneCountInString(line))
	return p.ExecutionDiagnosticSummary(line, envGapLineLimit)
}

func (g *prestartGap) Unwrap() error { return g.err }

// prestartEnvGap runs the pre-start preparation checks for one claimed
// job, in a fixed order, and returns the first proved gap; nil means
// preparation may proceed. Every check retests the current machine, so a
// repaired environment clears the gap on the next claim.
func prestartEnvGap(dir string, c Config) *prestartGap {
	if err := probeTmpDir(dir); err != nil {
		return &prestartGap{stage: p.EnvStageTmpDir, err: errors.New(redact(dir, err))}
	}
	if err := probeGit(); err != nil {
		return &prestartGap{stage: p.EnvStageGit, tool: "git", err: errors.New(redact(dir, err))}
	}
	if err := team.SandboxToolUsable(); err != nil {
		return &prestartGap{stage: p.EnvStageSandbox, err: err}
	}
	return nil
}

// probeTmpDir proves the claim directory accepts a real write: the Team's
// worktrees, journals and spools all live under it.
func probeTmpDir(dir string) error {
	f, err := os.CreateTemp(dir, ".envprobe-*")
	if err != nil {
		return fmt.Errorf("temp directory %s is not writable: %v", filepath.Base(dir), err)
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = f.WriteString("probe"); err != nil {
		f.Close()
		return fmt.Errorf("temp directory write failed: %v", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("temp directory write failed: %v", err)
	}
	return nil
}

// probeGit retests the git binary itself: only its failure to start is a
// proved gap, never a transfer, network or object error.
func probeGit() error {
	cmd := exec.Command("git", "--version")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git --version: %v", err)
	}
	return nil
}

// No pre-start CLI probe exists, deliberately: a member CLI's resolvability
// is a Team-side fact — the launch preparation may provision a managed
// release and extend PATH before the entry runs — so a bare PATH lookup at
// claim time would falsely refuse valid claims. A required CLI that truly
// cannot start is reported through the typed missing-tool fact at the
// formal check (taskEnvMissingResult), after the shared preparation has
// retested and attempted the repair, exactly as the design's
// "先复测并尝试修复" rule orders it.

// envGapResult turns one proved pre-start gap into the ordinary claim's
// wait result carrying the task-scoped EnvMissing fact. The report binds
// to the lease through the authenticated result transport alone: Base is
// the claim baseline, Head the claim's saved SHA (empty on a first
// claim), and the empty argv digest with index 0 marks the pre-start
// shape. A report that cannot pass the wire's own Valid rule keeps the
// conservative failure result — an unproved shape never earns the wait.
func envGapResult(j p.Job, g *prestartGap) p.Result {
	cause := oneLineString(g.Error())
	m := &p.EnvMissing{
		Scope:    p.EnvScopeTask,
		Base:     j.Base,
		Head:     j.Head,
		Stage:    g.stage,
		Tool:     g.tool,
		Cause:    cause,
		Platform: p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
	}
	if !m.Valid() {
		return p.Result{Status: "failed",
			Summary: p.ExecutionDiagnosticSummary("环境缺项报告未通过校验，按失败处理："+cause, 200)}
	}
	return p.Result{
		Status: "wait",
		Summary: p.ExecutionDiagnosticSummary(
			"等待环境恢复："+g.stage+" 缺项："+cause, 200),
		EnvMissing: m,
		Evidence:   "task paused before the team started (" + g.stage + " stage): " + cause,
	}
}

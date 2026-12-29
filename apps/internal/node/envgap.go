package node

// The Runner's own pre-start preparation for an ordinary claim
// (Issue #1024, Runner wave): before a Team starts, the claim's Git, the
// role CLI entries, the filesystem isolation tool and the claim's temp
// directory are retested, and a proved refusal becomes a task-scoped
// EnvMissing wait result instead of a code failure. Nothing started, so
// no progress is lost and no external write happened.
//
// The producer is conservative by construction: only the typed refusals
// below — the git binary itself failing to start, a required CLI name not
// resolvable on PATH, the platform isolation tool unusable, a temp
// directory refusing a real write — become gaps. Ordinary Git transfer,
// network, disk and permission errors keep the ordinary failure path and
// are never exempted by category.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// envGapLineLimit matches the shared EnvMissing cause bound; the gap stays
// a single bounded, redacted line with its trailing cause preserved.
const envGapLineLimit = 512

// The gap delivery's own budgets, split so the first attempt can never
// exhaust the caller's whole window before the diagnostic readback: the
// result write gets a bounded sub-window and the readback keeps a
// reserved share regardless of how long the write ran.
const (
	envGapPostWindow     = 20 * time.Second
	envGapReadbackWindow = 10 * time.Second
)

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
// repaired environment clears the gap on the next claim. The CLI check
// goes through the same shared execprep/provision typed entry the model
// launch itself uses — never a bare PATH lookup — with the runner's
// validated managed tool cache, so a CLI is locatable before a Team
// starts exactly as it will be located at launch.
func prestartEnvGap(ctx context.Context, dir string, c Config, cache execprep.CacheSource) *prestartGap {
	if err := probeTmpDir(dir); err != nil {
		return &prestartGap{stage: p.EnvStageTmpDir, err: errors.New(redact(dir, err))}
	}
	if err := probeGit(); err != nil {
		return &prestartGap{stage: p.EnvStageGit, tool: "git", err: errors.New(redact(dir, err))}
	}
	if err := team.SandboxToolUsable(); err != nil {
		return &prestartGap{stage: p.EnvStageSandbox, err: err}
	}
	return probeRoleCLIs(ctx, dir, c, cache)
}

// probeRoleCLIs locates every bound role's actual command through the
// shared execprep.Prepare contract — the same typed entry a model launch
// resolves its toolchain through — using the runner's validated managed
// tool cache (nil behaves like an unconfigured cache and never downloads).
// Only the typed *execprep.MissingError that CurrentlyMissingTool proves
// becomes the cli-stage gap; every unproved refusal (a transient cache,
// a guard, an npm constraint) keeps the ordinary path: the Team's own
// launch preparation retests and reports it exactly as before.
func probeRoleCLIs(ctx context.Context, dir string, c Config, cache execprep.CacheSource) *prestartGap {
	seen := map[string]bool{}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		argv := c.Models.Command(role)
		if len(argv) == 0 || seen[strings.Join(argv, "\x00")] {
			continue
		}
		seen[strings.Join(argv, "\x00")] = true
		_, err := prepareVerifyCommand(ctx, dir, dir, nil, argv, nil, nil, cache)
		if err == nil {
			continue
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || !missing.CurrentlyMissingTool() {
			return nil
		}
		return &prestartGap{stage: p.EnvStageCLI, tool: cliToolToken(missing.Command), err: errors.New(redact(dir, missing))}
	}
	return nil
}

// cliToolToken reduces one command entry to the single, path-free token
// the wire's task rule allows; anything that cannot be reduced safely —
// a path-qualified entry, whitespace, an empty name — stays unnamed.
func cliToolToken(command string) string {
	name := filepath.Base(command)
	if name == "." || name == string(filepath.Separator) || strings.ContainsAny(name, `/\`) {
		return ""
	}
	return name
}

// clientlessEnvWait delivers a pre-start gap that refused the claim
// directory itself: no claim directory and no spool lock exist, so no
// event archive can be spooled; the wait result still travels the
// ordinary authenticated result transport exactly as every other result
// does, and the claim stays uncreated for the next dispatch.
func clientlessEnvWait(ctx context.Context, c Config, token string, j p.Job, gap *prestartGap) error {
	result := envGapResult(j, gap)
	window, cancel := context.WithTimeout(ctx, envGapPostWindow+envGapReadbackWindow)
	defer cancel()
	client := NewClient(c.Server, token, j.Claim, filepath.Join(c.Runtime, j.Claim))
	return postEnvGapResult(window, client, result)
}

// postEnvGapResult delivers one task-scoped EnvMissing result through
// the ordinary authenticated result transport. Only a receipt (nil) is
// success; a definitive refusal (revoked, expired, a 4xx rejection) and
// an unknown outcome (timeout, disconnect, 5xx) never are.
//
// When the write's outcome is unknown, no resend follows. The only
// runner-visible lease read is the heartbeat, and its fast path renews a
// live lease without the issue lock or the settlement read, so a live
// heartbeat cannot prove the result was never executed: finish may
// already hold the issue lock with the wait persisted and only the
// release outstanding. A revoked or expired answer proves the holder
// lost the lease without proving how the write settled. Both answers
// keep the scene with the bounded diagnostic. The gap re-proves itself:
// the pre-start preparation retests on every claim, so the issue's next
// claim re-reports an unapplied gap, and the Server holds the
// authoritative record for an applied one.
func postEnvGapResult(ctx context.Context, client *Client, result p.Result) error {
	postCtx, cancelPost := context.WithTimeout(ctx, envGapPostWindow)
	defer cancelPost()
	err := client.post(postCtx, "result", result, nil)
	if err == nil {
		return nil
	}
	if errors.Is(err, errLeaseExpired) || errors.Is(err, ErrRevoked) {
		return err
	}
	var rejection *serverFailure
	if errors.As(err, &rejection) && rejection.WriteRejected() {
		return rejection
	}
	// The outcome is unknown. The heartbeat readback is diagnostic only —
	// live, revoked or unreadable, none authorizes a write. It runs in its
	// own bounded window so a slow or hung first attempt never exhausts
	// the caller's whole budget before the readback, and its result only
	// shapes the retained diagnostic.
	tickCtx, cancelTick := context.WithTimeout(ctx, envGapReadbackWindow)
	defer cancelTick()
	if tickErr := client.tick(tickCtx); tickErr == nil {
		return fmt.Errorf("result receipt unknown and claim still live: %w", err)
	}
	return err
}

// probeTmpDir proves the target directory accepts a real write: the claim
// directory, the Team's worktrees, journals and spools all live under it.
// It runs before the claim directory itself is created, against the real
// runtime root, so an unwritable host directory is a proved tmpdir gap —
// delivered through the authenticated result transport — instead of a
// bare os.Mkdir failure no receipt ever reports.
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

// probeGit retests the git binary itself. Only a start failure — the
// binary not found or not executable — proves the gap. An arbitrary
// nonzero `git --version` exit is never a missing-tool fact: a git that
// starts but misbehaves stays on the ordinary failure path, and so does
// every transfer, network, disk and cancellation outcome.
func probeGit() error {
	cmd := exec.Command("git", "--version")
	if err := cmd.Run(); err != nil {
		var startErr *exec.Error
		if errors.As(err, &startErr) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("git --version: %v", err)
		}
		return nil
	}
	return nil
}

// The role CLI check above replaced the earlier deliberate absence: a bare
// PATH lookup at claim time would falsely refuse valid claims, but the
// shared typed preparation entry locates the CLI exactly as the launch
// will, after provisioning, so the probe neither guesses from PATH nor
// reports an unproved refusal.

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

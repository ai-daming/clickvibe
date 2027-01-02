//go:build darwin || linux

package team

// The trusted-tool-directory entry (#1220): the Runner's toolchainDirs
// snapshot rides the controlled PATH of every prepared command, and the
// validated canonical directories travel as explicit read-only sandbox
// grants. No per-tool-name planning, probing or pinning exists: a custom
// executable in a configured directory runs directly, a worktree script can
// never shadow it, an invalid configured directory fails the command before
// it starts with a redacted diagnostic, and the configured directories stay
// read-only inside the real sandbox boundary.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const univtoolScript = `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "univtool: no version probes" >&2
  exit 9
fi
echo "univtool-ok args=$*"
`

// writeUnivtool writes the fixture tool that refuses --version probes and
// runs its real command.
func writeUnivtool(t *testing.T, dir string) string {
	t.Helper()
	entry := filepath.Join(dir, "univtool")
	writeRealScript(t, entry, univtoolScript)
	return entry
}

// runSandboxed launches one prepared command through the real platform
// boundary exactly like a member shell command does.
func runSandboxed(t *testing.T, ctx context.Context, launch []string, wt string, env, additions []string) (string, error) {
	t.Helper()
	toolEnv := additions
	full := append(overrideEnv(procBaseEnv(), toolEnv), append(overrideEnv(env, toolEnv), toolEnv...)...)
	cmd, waitStarted, err := sandboxCommand(ctx, launch, wt, writableDirs(env), full, false)
	if err != nil {
		return "", err
	}
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	_ = waitStarted()
	return string(out), err
}

func TestConfiguredCustomToolRunsInSandboxWithoutVersionProbe(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	writeUnivtool(t, dir)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})

	ctx := context.Background()
	lctx, lenv, err := tk.prepareToolchainEnv(ctx, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("prepareToolchainEnv: %v", err)
	}
	// The validated canonical directory is the trusted provenance of this
	// execution: PATH lead and explicit read-only grants at once.
	canonical, cerr := filepath.EvalSymlinks(dir)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if got := trustedToolDirsFromContext(lctx); strings.Join(got, "\x00") != canonical {
		t.Fatalf("trusted context provenance = %q, want the canonical %q", got, canonical)
	}
	if path, ok := envEntry(lenv, "PATH"); !ok || !strings.HasPrefix(path, canonical+string(os.PathListSeparator)) {
		t.Fatalf("controlled PATH = %q, want the configured directory leading", path)
	}

	res, err := tk.prepareToolchain(lctx, []string{"univtool", "build"}, wt, tmp, lenv, nil, nil, nil)
	if err != nil {
		t.Fatalf("a configured tool with no usable --version must still run: %v", err)
	}
	defer res.Close()
	if strings.Join(res.Launch, "\x00") != "univtool\x00build" || len(res.Selections) != 0 {
		t.Fatalf("launch = %v selections = %+v, want the untouched argv and no per-name selection", res.Launch, res.Selections)
	}

	out, serr := runSandboxed(t, lctx, res.Launch, wt, lenv, res.Additions)
	if serr != nil {
		t.Fatalf("configured custom tool must run inside the sandbox: %v\n%s", serr, out)
	}
	if !strings.Contains(out, "univtool-ok args=build") {
		t.Fatalf("sandbox output = %q, want the configured tool's real command output", out)
	}
}

func TestConfiguredToolDirStaysReadOnlyInSandbox(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	writeRealScript(t, filepath.Join(dir, "univtool"), `#!/bin/sh
IFS= read -r message < "$1/payload" || exit 40
printf '%s\n' "$message"
printf x >> "$1/marker"
`)
	writeTextFile(t, filepath.Join(dir, "payload"), "configured runtime data\n", 0o600)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})
	lctx, lenv, err := tk.prepareToolchainEnv(context.Background(), wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("prepareToolchainEnv: %v", err)
	}
	res, err := tk.prepareToolchain(lctx, []string{"univtool", fsboxTestRealPath(t, dir)}, wt, tmp, lenv, nil, nil, nil)
	if err != nil {
		t.Fatalf("prepareToolchain: %v", err)
	}
	defer res.Close()
	out, serr := runSandboxed(t, lctx, res.Launch, wt, lenv, res.Additions)
	if serr == nil {
		t.Fatalf("a write into the configured directory must fail inside the sandbox, output: %s", out)
	}
	if !strings.Contains(out, "configured runtime data") {
		t.Fatalf("the tool must read its sibling file from the configured directory: %q", out)
	}
	if _, merr := os.Stat(filepath.Join(dir, "marker")); merr == nil {
		t.Fatal("the configured tool directory must stay read-only inside the sandbox")
	}
}

func TestInvalidConfiguredDirFailsPreStartWithRedactedDiagnostic(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	missing := filepath.Join(base, "missing-tools")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{missing})

	// A command that needs no managed family at all still fails pre-start:
	// an invalid configured directory is never silently degraded away.
	_, err := tk.prepareToolchain(context.Background(), []string{"sh", "-c", "echo never"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err == nil {
		t.Fatal("a missing configured directory must fail the command before it starts")
	}
	if !strings.Contains(err.Error(), "trusted tool dir") || !strings.Contains(err.Error(), "missing") || strings.Contains(err.Error(), missing) {
		t.Fatalf("diagnostic must name the invalid configured directory, got: %v", err)
	}
	if strings.ContainsAny(err.Error(), "\n\r") {
		t.Fatalf("diagnostic must stay one bounded line, got: %q", err.Error())
	}

	// A configured directory inside the checkout is refused the same way:
	// the repository workspace can never widen its own sandbox.
	inside := filepath.Join(wt, "wt-tools")
	writeUnivtool(t, inside)
	tk2, _, _ := unitToolchainTeamWithDirs(t, "", []string{inside})
	_, err = tk2.prepareToolchain(context.Background(), []string{"sh", "-c", "echo never"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("a configured directory inside the worktree must be refused, got: %v", err)
	}
}

func TestWorktreeScriptCannotShadowConfiguredTool(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	writeUnivtool(t, dir)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{dir})
	// The checkout carries a same-named script: the controlled PATH of the
	// run contains the worktree never, so the configured tool wins.
	writeRealScript(t, filepath.Join(wt, "univtool"), "#!/bin/sh\necho shadowed-by-worktree\n")

	lctx, lenv, err := tk.prepareToolchainEnv(context.Background(), wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("prepareToolchainEnv: %v", err)
	}
	if path, _ := envEntry(lenv, "PATH"); strings.Contains(path, wt) {
		t.Fatalf("controlled PATH %q must never contain the worktree", path)
	}
	res, err := tk.prepareToolchain(lctx, []string{"univtool", "verify"}, wt, tmp, lenv, nil, nil, nil)
	if err != nil {
		t.Fatalf("prepareToolchain: %v", err)
	}
	defer res.Close()
	out, serr := runSandboxed(t, lctx, res.Launch, wt, lenv, res.Additions)
	if serr != nil {
		t.Fatalf("configured tool must run: %v\n%s", serr, out)
	}
	if !strings.Contains(out, "univtool-ok args=verify") || strings.Contains(out, "shadowed-by-worktree") {
		t.Fatalf("the worktree script shadowed the configured tool, output: %s", out)
	}
}

func TestChecksShellChildRunsConfiguredTool(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)

	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	writeUnivtool(t, dir)
	tm, _, journal, repo := checkEvidenceFixture(t)
	tm.job.Base = headSHA(t, repo)
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 4, Dirs: []string{dir}}

	argv := []string{"sh", "-c", "command -v univtool >/dev/null || exit 42\nunivtool check-build"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := tm.runCheckEvidence(ctx, argv, repo, journal, checkEvidenceIdent(1), checkEvidenceMeta(2, "review", tm.job.Base))
	if err != nil {
		t.Fatalf("a check shell child must resolve the configured tool: %v\n%s", err, out)
	}
	if !strings.Contains(out, "univtool-ok args=check-build") {
		t.Fatalf("check output = %q, want the configured tool's output", out)
	}
}

func TestChecksInvalidConfiguredDirFailsCheckBeforeStart(t *testing.T) {
	clearToolchainTestEnv(t)

	missing := filepath.Join(t.TempDir(), "missing-tools")
	tm, _, journal, repo := checkEvidenceFixture(t)
	tm.job.Base = headSHA(t, repo)
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 4, Dirs: []string{missing}}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", "echo never"}, repo, journal, checkEvidenceIdent(1), checkEvidenceMeta(2, "review", tm.job.Base))
	if err == nil {
		t.Fatal("an invalid configured directory must fail the check before it starts")
	}
	if !strings.Contains(err.Error(), "trusted tool dir") {
		t.Fatalf("check refusal must carry the redacted diagnostic, got: %v", err)
	}
}

func TestCVExecRunsConfiguredToolFromControlledPath(t *testing.T) {
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)

	base := t.TempDir()
	dir := filepath.Join(base, "tools")
	writeUnivtool(t, dir)
	tm, _, journal, repo := checkEvidenceFixture(t)
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 4, Dirs: []string{dir}}
	env, err := tm.memberEnv(&member{id: "w1"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _, _, err := tm.runExecEvidence(ctx, []string{"univtool", "exec-build"}, repo, env, journal, checkEvidenceIdent(1), "univtool exec-build", nil, nil)
	if err != nil {
		t.Fatalf("cv_exec must resolve the configured tool from the controlled PATH: %v\n%s", err, out)
	}
	if !strings.Contains(out, "univtool-ok args=exec-build") {
		t.Fatalf("cv_exec output = %q, want the configured tool's output", out)
	}
}

func TestTrustedToolDirsDoNotSelectNativeModelLauncher(t *testing.T) {
	root := t.TempDir()
	modelBin := filepath.Join(root, "model-bin")
	toolBin := filepath.Join(root, "tool-bin")
	writeRealScript(t, filepath.Join(modelBin, "pi"), "#!/bin/sh\necho configured-model\n")
	writeRealScript(t, filepath.Join(toolBin, "pi"), "#!/bin/sh\necho project-tool\n")
	tk, work, tmp := unitToolchainTeamWithDirs(t, "", []string{toolBin})
	ctx, env, err := tk.prepareToolchainEnv(t.Context(), work, tmp, []string{"TMPDIR=" + tmp, "PATH=" + modelBin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := pinNativeLauncher([]string{"pi"}, work, []string{modelBin})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runSandboxed(t, ctx, argv, work, env, nil)
	if err != nil || strings.TrimSpace(out) != "configured-model" {
		t.Fatalf("model dispatch changed after adding a tool directory: %v, %q", err, out)
	}
}

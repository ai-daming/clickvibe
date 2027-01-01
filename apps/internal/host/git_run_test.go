package host

// Focused failure-path tests for the machine-read git helpers (#1142).
// A successful git command can still print advisory diagnostics (the macOS
// xcrun shim warning) to stderr; only stdout may reach parsed facts such as
// commit SHAs. A failure must keep the exit error and a bounded, single-line,
// redacted stderr cause.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// writeGitShim puts a git wrapper first on PATH. It runs body (a /bin/sh
// snippet with $REAL_GIT pointing at the real binary) for every command.
func writeGitShim(t *testing.T, body string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find real git: %v", err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nREAL_GIT=" + shQuote(realGit) + "\n" + body
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TestGitRunIgnoresStderrOnSuccess: an advisory stderr line on a successful
// command must not leak into the returned stdout fact.
func TestGitRunIgnoresStderrOnSuccess(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	want := gitRevParse(t, p.Path, "refs/heads/main")
	writeGitShim(t, `echo "git: error: couldn't create cache file (errno=Operation not permitted)" >&2
exec "$REAL_GIT" "$@"`)

	h := openHost(t, p, dataDir)
	got, err := h.Base(context.Background())
	if err != nil {
		t.Fatalf("Base with advisory stderr: %v", err)
	}
	if got != want {
		t.Fatalf("Base = %q, want the clean commit SHA %q", got, want)
	}
	if strings.ContainsAny(got, " \t\n") || strings.Contains(got, "xcrun") || strings.Contains(got, "cache file") {
		t.Fatalf("Base returned polluted stdout: %q", got)
	}
}

// TestGitOutFailureIsBoundedSingleLineRedacted: a failing command keeps its
// exit error and carries a bounded, single-line, credential-redacted cause.
func TestGitOutFailureIsBoundedSingleLineRedacted(t *testing.T) {
	dir := t.TempDir()
	writeGitShim(t, `cat >&2 <<'EOF'
fatal: could not read from remote
Authorization: token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789
second line with github_pat_0123456789abcdefghijklmnopqrstuvwxyz and more padding to push the cause well beyond the bound `+strings.Repeat("x", 400)+`
EOF
exit 3
`)
	out, err := gitOut(dir, "rev-parse", "HEAD")
	if err == nil {
		t.Fatal("gitOut on a failing command succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("gitOut error lost the command exit error: %v", err)
	}
	if strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "github_pat_") {
		t.Fatalf("diagnostic leaked a credential: %q", err.Error())
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("diagnostic is not single-line: %q", err.Error())
	}
	if utf8.RuneCountInString(err.Error()) > maxCauseChars+200 {
		t.Fatalf("diagnostic is unbounded (%d runes): %q", utf8.RuneCountInString(err.Error()), err.Error())
	}
	if !strings.Contains(err.Error(), "could not read from remote") {
		t.Fatalf("diagnostic lost its trailing cause: %q", err.Error())
	}
	if out != "" {
		t.Fatalf("gitOut returned stdout on failure: %q", out)
	}
}

// TestGitRunFailureKeepsExitErrorAndStderrCause: gitRun itself returns the
// exit error alongside the bounded redacted stdout slot.
func TestGitRunFailureKeepsExitErrorAndStderrCause(t *testing.T) {
	dir := t.TempDir()
	writeGitShim(t, `echo "fatal: not a git repository (ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789)" >&2
exit 128
`)
	out, err := gitRun(dir, "rev-parse", "HEAD")
	if err == nil {
		t.Fatal("gitRun on a failing command succeeded, want an error")
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("gitRun error does not wrap the exit error: %T %v", err, err)
	}
	if ee.ExitCode() != 128 {
		t.Fatalf("exit code = %d, want 128", ee.ExitCode())
	}
	if strings.Contains(out, "ghp_") {
		t.Fatalf("failure cause leaked the token: %q", out)
	}
	if !strings.Contains(out, "not a git repository") {
		t.Fatalf("failure cause lost its stderr cause: %q", out)
	}
	if strings.Contains(out, "\n") {
		t.Fatalf("failure cause is not single-line: %q", out)
	}
}

// TestGitEnvOutKeepsExplicitEnvAndFailureDiagnostic: the explicit-environment
// runner (used for the hand-built removal commit) reads stdout only and keeps
// its phase-named bounded failure cause.
func TestGitEnvOutKeepsExplicitEnvAndFailureDiagnostic(t *testing.T) {
	dir := t.TempDir()
	writeGitShim(t, `if [ "$1" = "commit-tree" ]; then
  echo "warning: advisory stderr" >&2
  echo "0123456789abcdef0123456789abcdef01234567"
  exit 0
fi
echo "fatal: tree object missing (ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789)" >&2
exit 2
`)
	env := append(os.Environ(), "GIT_AUTHOR_DATE=@1700000000 +0000", "GIT_COMMITTER_DATE=@1700000000 +0000")
	hash, err := gitEnvOut(dir, env, "commit-tree", "deadbeef", "-m", "x")
	if err != nil {
		t.Fatalf("gitEnvOut on success: %v", err)
	}
	if hash != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("gitEnvOut returned polluted hash %q", hash)
	}
	_, err = gitEnvOut(dir, env, "update-ref", "refs/heads/x", "y")
	if err == nil {
		t.Fatal("gitEnvOut on a failing command succeeded, want an error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "git update-ref: ") {
		t.Fatalf("gitEnvOut failure lost its phase: %q", msg)
	}
	if strings.Contains(msg, "\n") {
		t.Fatalf("gitEnvOut failure is not single-line: %q", msg)
	}
	if strings.Contains(msg, "ghp_") {
		t.Fatalf("gitEnvOut failure leaked a credential: %q", msg)
	}
	if !strings.Contains(msg, "tree object missing") {
		t.Fatalf("gitEnvOut failure lost its stderr cause: %q", msg)
	}
}

// TestLocalMergeUpdateRefFailureIsBoundedRedacted: a failing update-ref in
// the ref-only merge path carries a bounded, single-line, redacted cause.
func TestLocalMergeUpdateRefFailureIsBoundedRedacted(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishApproved(t, p, dataDir)
	gitRunT(t, p.Path, "switch", "--detach", "main")
	writeGitShim(t, `if [ "$1" = "update-ref" ]; then
  printf 'fatal: cannot lock ref (ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789)\nfatal: another line that must not survive as a second line\n' >&2
  exit 1
fi
exec "$REAL_GIT" "$@"`)

	err := h.Merge(context.Background(), pr)
	if err == nil {
		t.Fatal("Merge with a failing ref update succeeded, want an error")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("Merge failure is not single-line: %q", msg)
	}
	if strings.Contains(msg, "ghp_") {
		t.Fatalf("Merge failure leaked a credential: %q", msg)
	}
	if !strings.Contains(msg, "cannot lock ref") {
		t.Fatalf("Merge failure lost its update-ref cause: %q", msg)
	}
}

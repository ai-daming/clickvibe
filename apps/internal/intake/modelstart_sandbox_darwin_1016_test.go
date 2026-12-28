//go:build darwin

package intake

// Native darwin tests (#1016): the intake model launch wrapper produces the
// shared team sandbox argv shape, checks the disjointness of the model cwd
// against the call's writable grants, and refuses (fail closed) when the
// boundary cannot be established. These run only on macOS — cross
// compilation proves shape/compile, not sandbox behaviour.

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// profileParams parses a wrapped argv into its -D params and profile.
func profileParams(t *testing.T, boxed []string) (map[string]string, string) {
	t.Helper()
	params := map[string]string{}
	profile := ""
	for i := 1; i < len(boxed); i++ {
		if boxed[i] == "--" {
			break
		}
		switch boxed[i] {
		case "-D":
			if i+1 >= len(boxed) {
				t.Fatalf("dangling -D in %v", boxed)
			}
			kv := strings.SplitN(boxed[i+1], "=", 2)
			params[kv[0]] = kv[1]
			i++
		case "-p":
			if i+1 >= len(boxed) {
				t.Fatalf("dangling -p in %v", boxed)
			}
			profile = boxed[i+1]
			i++
		}
	}
	if profile == "" {
		t.Fatalf("wrapper has no profile: %v", boxed)
	}
	return params, profile
}

// realPath resolves a temp path the way the shared boundary does: the
// profile parameters carry the real, symlink-resolved path (on macOS the
// per-app TMPDIR lives under /var/folders/... which resolves through the
// /var → /private/var alias), so assertions must compare resolved paths,
// not the raw t.TempDir() string.
func realPath(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return filepath.Clean(real)
}

// Same-dir shape: the per-call temp dir IS the cwd, so it is the writable
// work root (W0) and every explicit extra writable grant follows as W1, W2,
// ...; a read grant identical to a write root is deduplicated, never added
// as a separate Ri.
func TestSandboxModelArgvDarwinShape1016(t *testing.T) {
	dir := t.TempDir()
	grant := t.TempDir()
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo", "hi"}, dir, dir, []string{grant}, []string{grant})
	if err != nil {
		t.Fatalf("sandboxModelArgvDarwin: %v", err)
	}
	params, profile := profileParams(t, boxed)
	if !strings.Contains(profile, `(deny file-read* (subpath (param "PH")))`) {
		t.Fatalf("profile lacks the personal-home read deny: %q", profile)
	}
	if params["D0"] != realPath(t, dir) {
		t.Fatalf("D0 = %q, want the normalized work dir %q", params["D0"], realPath(t, dir))
	}
	if params["W0"] != realPath(t, dir) {
		t.Fatalf("W0 = %q, want the writable work root %q", params["W0"], realPath(t, dir))
	}
	if params["W1"] != realPath(t, grant) {
		t.Fatalf("W1 = %q, want the normalized extra writable grant %q", params["W1"], realPath(t, grant))
	}
	if _, ok := params["W2"]; ok {
		t.Fatalf("unexpected extra write grant: %v", params)
	}
	if _, ok := params["R0"]; ok {
		t.Fatalf("the write root must not be duplicated as a read grant: %v", params)
	}
	if _, ok := params["PH"]; !ok {
		t.Fatalf("the personal-home parameter PH is missing: %v", params)
	}
	if tail := boxed[len(boxed)-2:]; !reflect.DeepEqual(tail, []string{"/bin/echo", "hi"}) {
		t.Fatalf("wrapped argv tail = %v, want the original argv verbatim", tail)
	}
}

// Disjoint-cwd shape: the conversation cwd is established read-only (D0
// with no write grant) while the per-call temp dir stays writable.
func TestSandboxModelArgvDarwinReadOnlyWorkDir1016(t *testing.T) {
	tempDir := t.TempDir()
	workDir := t.TempDir()
	toolDir := t.TempDir()
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo"}, tempDir, workDir, []string{tempDir}, []string{toolDir})
	if err != nil {
		t.Fatalf("sandboxModelArgvDarwin: %v", err)
	}
	params, _ := profileParams(t, boxed)
	if params["D0"] != realPath(t, workDir) {
		t.Fatalf("D0 = %q, want the normalized read-only conversation cwd %q", params["D0"], realPath(t, workDir))
	}
	if params["W0"] != realPath(t, tempDir) {
		t.Fatalf("W0 = %q, want the normalized writable temp dir %q", params["W0"], realPath(t, tempDir))
	}
	if params["R0"] != realPath(t, toolDir) {
		t.Fatalf("R0 = %q, want the normalized read grant %q", params["R0"], realPath(t, toolDir))
	}
	if _, ok := params["R1"]; ok {
		t.Fatalf("unexpected extra read grant: %v", params)
	}
}

// Checked disjointness: a writable grant inside a read-only conversation
// cwd is refused — the boundary fails closed instead of broadening writes.
func TestSandboxModelArgvDarwinDisjointness1016(t *testing.T) {
	workDir := t.TempDir()
	inside := filepath.Join(workDir, "state")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo"}, t.TempDir(), workDir, []string{inside}, nil)
	if err == nil || boxed != nil {
		t.Fatalf("writable grant inside the read-only cwd: boxed=%v err=%v, want refusal", boxed, err)
	}
	if !strings.Contains(err.Error(), "文件系统隔离不可用") {
		t.Fatalf("refusal does not name the isolation: %v", err)
	}
}

// A boundary that cannot be established returns an error that names the
// isolation failure and its recovery path; no argv is produced, so the
// caller cannot start an unprotected model.
func TestSandboxModelArgvDarwinFailClosed1016(t *testing.T) {
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo"}, t.TempDir(), "", []string{filepath.Join(t.TempDir(), "missing")}, nil)
	if err == nil || boxed != nil {
		t.Fatalf("missing writable grant: boxed=%v err=%v, want refusal", boxed, err)
	}
	if !strings.Contains(err.Error(), "文件系统隔离不可用") || !strings.Contains(err.Error(), "未启动") {
		t.Fatalf("refusal does not name the isolation and non-start: %v", err)
	}
}

// The init wiring replaced the platform hook on darwin, so every model
// launch goes through the shared profile.
func TestSandboxModelHookDarwinWiring1016(t *testing.T) {
	if reflect.ValueOf(sandboxModelArgv).Pointer() != reflect.ValueOf(sandboxModelArgvDarwin).Pointer() {
		t.Fatal("darwin launch hook is not wired to sandboxModelArgvDarwin")
	}
}

//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Construction fixtures for the macOS launch read grants (#1016): the
// granted program is the exact real executable file the entry resolves,
// identity configuration is granted only as the exact real files behind
// the private CLI state's manifest links (directory-type entries refused),
// and an unresolvable program refuses the launch before anything starts.
// These fixtures construct grants and argv; real sandbox enforcement needs
// an authorized Mac and stays a separate acceptance item.

func TestLaunchGrantExecutableResolution(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "lib", "tool-real")
	writeExecutableFile(t, real)
	link := filepath.Join(base, "bin", "tool")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	// An absolute program resolves to its real file — the symlinked
	// installation stays closed except for the exact file.
	exe, err := launchGrantExecutable(link, "", nil)
	if err != nil || exe != real {
		t.Fatalf("absolute program: exe=%q err=%v, want %q", exe, err, real)
	}

	// A bare name resolves against the run's own PATH only.
	env := []string{"PATH=" + filepath.Join(base, "bin"), "HOME=" + base}
	exe, err = launchGrantExecutable("tool", "", env)
	if err != nil || exe != real {
		t.Fatalf("bare name: exe=%q err=%v, want %q", exe, err, real)
	}

	// A bare name never finds a working-directory tool.
	exe, err = launchGrantExecutable("tool", base, nil)
	if err == nil {
		t.Fatalf("bare name found a working-directory tool: %q", exe)
	}

	// An explicitly checkout-relative program resolves against the entry's
	// working directory.
	writeExecutableFile(t, filepath.Join(base, "verifytool"))
	exe, err = launchGrantExecutable("./verifytool", base, nil)
	if err != nil || exe != filepath.Join(base, "verifytool") {
		t.Fatalf("checkout-relative program: exe=%q err=%v", exe, err)
	}

	// A missing program refuses.
	if _, err := launchGrantExecutable("definitely-missing-tool", "", env); err == nil {
		t.Fatalf("missing program did not refuse")
	}
}

func TestCliIdentityReadGrantsExactFilesOnly(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	base := t.TempDir()
	t.Setenv("HOME", base)
	src := filepath.Join(base, ".codex")
	auth := filepath.Join(src, "auth.json")
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(src, "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}

	// The private state links: the auth file and the skills directory.
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(auth, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(skills, filepath.Join(state, "skills")); err != nil {
		t.Fatal(err)
	}

	// The grants come from the host source, not from the state's links:
	// exactly the real auth file, never the state dir, the skills dir or
	// the home.
	grants, err := cliIdentityReadGrants(nativeCLICodex, state)
	if err != nil {
		t.Fatalf("identity grants: %v", err)
	}
	want := []string{auth}
	if !slices.Equal(grants, want) {
		t.Fatalf("identity grants = %v, want exactly %v", grants, want)
	}
	for _, g := range grants {
		if g != auth && (strings.HasPrefix(g, state) || strings.HasPrefix(g, base)) {
			t.Fatalf("identity grant %q reaches the state dir or the home", g)
		}
	}

	// A state entry that is only narrowed (source entry not installed)
	// keeps the grant from the host source.
	cfg := filepath.Join(src, "config.toml")
	if err := os.WriteFile(cfg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	grants, err = cliIdentityReadGrants(nativeCLICodex, state)
	if err != nil {
		t.Fatalf("identity grants with a narrowed state: %v", err)
	}
	if !slices.Equal(grants, append(slices.Clone(want), cfg)) {
		t.Fatalf("identity grants with a narrowed state = %v, want %v", grants, append(slices.Clone(want), cfg))
	}

	// A state link that resolves to anything other than its expected host
	// entry refuses the launch: the state is model-writable and can never
	// authorize.
	other := filepath.Join(base, "other.json")
	if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := cliIdentityReadGrants(nativeCLICodex, state); err == nil {
		t.Fatalf("a substituted state link did not refuse")
	}

	// Without a private state there is nothing to grant and nothing to
	// verify against; ordinary tasks never reach here.
	if got, err := cliIdentityReadGrants(nativeCLICodex, ""); got != nil || err != nil {
		t.Fatalf("identity grants without a private state = %v, err %v", got, err)
	}
}

func TestSandboxLaunchReadGrantsModelVsPlain(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	base := t.TempDir()
	t.Setenv("HOME", base)
	tool := filepath.Join(base, "codex")
	writeExecutableFile(t, tool)
	src := filepath.Join(base, ".codex")
	auth := filepath.Join(src, "auth.json")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(auth, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	env := []string{"CODEX_HOME=" + state, "PATH=" + base}

	// A model launch gets its exact executable and its identity files.
	grants, err := sandboxLaunchReadGrants([]string{"codex", "exec", "-"}, base, env)
	if err != nil {
		t.Fatalf("model launch grants: %v", err)
	}
	want := []string{tool, auth}
	if !slices.Equal(grants, want) {
		t.Fatalf("model launch grants = %v, want %v", grants, want)
	}

	// A substituted state link refuses the whole model launch.
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sandboxCommandReadOnly(t.Context(), []string{"codex", "exec", "-"}, base, []string{base}, env, false, false); err == nil {
		t.Fatalf("model launch with a substituted state link did not refuse")
	}

	// A plain task (shell/check) with the same environment gets only its
	// own executable — never the model identity, whatever environment
	// values it carries.
	writeExecutableFile(t, filepath.Join(base, "sh-real"))
	grants, err = sandboxLaunchReadGrants([]string{"sh-real", "-c", "true"}, base, env)
	if err != nil {
		t.Fatalf("plain task grants: %v", err)
	}
	want = []string{filepath.Join(base, "sh-real")}
	if !slices.Equal(grants, want) {
		t.Fatalf("plain task grants = %v, want %v", grants, want)
	}

	// An unresolvable program refuses the whole launch.
	if _, _, err := sandboxCommandReadOnly(t.Context(), []string{"definitely-missing-tool"}, base, []string{base}, env, false, false); err == nil {
		t.Fatalf("launch with an unresolvable program did not refuse")
	}
}

func TestSandboxArgvReadGrantsCarryExactFiles(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(base, "tool")
	writeExecutableFile(t, tool)
	auth := filepath.Join(base, "auth.json")
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	params, profile := sandboxProfileHomeParams("/users/op", dir, []string{dir}, nil, []string{tool, auth})
	joined := params[0] + "\x00" + profile
	for _, want := range []string{tool, auth} {
		if !strings.Contains(joined, want) {
			t.Fatalf("granted exact file %q missing from the sandbox parameters", want)
		}
	}
}

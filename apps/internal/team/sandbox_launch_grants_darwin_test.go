//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// realPath normalizes a fixture path through the host's root aliases
// (/var → /private/var on macOS): every grant resolution evaluates
// symlinks, so expectations must be compared against resolved paths.
func realPath(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(real)
}

// Construction fixtures for the macOS launch read grants (#1016): the
// granted program is the exact real executable file the entry resolves,
// identity configuration is granted only as the exact real files behind
// the private CLI state's manifest links (directory-type entries refused),
// and an unresolvable program refuses the launch before anything starts.
// These fixtures construct grants and argv; real sandbox enforcement needs
// an authorized Mac and stays a separate acceptance item.

func TestLaunchGrantExecutableResolution(t *testing.T) {
	base := realPath(t, t.TempDir())
	real := filepath.Join(base, "lib", "tool-real")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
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

func TestCliIdentityReadGrantsLinkedOnly(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	base := realPath(t, t.TempDir())
	t.Setenv("HOME", base)
	src := filepath.Join(base, ".codex")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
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

	// Only the state's existing matching links yield grants: exactly the
	// real auth file and the real skills directory resource, never the
	// state dir, the source dir or the home.
	grants, err := cliIdentityReadGrants(nativeCLICodex, state)
	if err != nil {
		t.Fatalf("identity grants: %v", err)
	}
	want := []string{auth, skills}
	if !slices.Equal(grants, want) {
		t.Fatalf("identity grants = %v, want exactly %v", grants, want)
	}
	for _, g := range grants {
		if g != auth && g != skills && (strings.HasPrefix(g, state) || g == base) {
			t.Fatalf("identity grant %q reaches the state dir or the home", g)
		}
	}

	// A host entry absent from the state (no link) narrows the grant:
	// nothing is granted for it.
	cfg := filepath.Join(src, "config.toml")
	if err := os.WriteFile(cfg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	grants, err = cliIdentityReadGrants(nativeCLICodex, state)
	if err != nil {
		t.Fatalf("identity grants with an unlinked host entry: %v", err)
	}
	if !slices.Equal(grants, want) {
		t.Fatalf("identity grants with an unlinked host entry = %v, want %v", grants, want)
	}

	// A copied state entry (the Pi/Windows provisioning form) yields no
	// grant: its content travels inside the readable private state.
	if err := os.WriteFile(filepath.Join(state, "config.toml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	grants, err = cliIdentityReadGrants(nativeCLICodex, state)
	if err != nil {
		t.Fatalf("identity grants with a copied state entry: %v", err)
	}
	if !slices.Equal(grants, want) {
		t.Fatalf("identity grants with a copied state entry = %v, want %v", grants, want)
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

	// Without a private state there is nothing to link and nothing to
	// grant.
	if got, err := cliIdentityReadGrants(nativeCLICodex, ""); got != nil || err != nil {
		t.Fatalf("identity grants without a private state = %v, err %v", got, err)
	}
}

func TestSandboxLaunchReadGrantsModelVsPlain(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	base := realPath(t, t.TempDir())
	work := realPath(t, t.TempDir())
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
	grants, err := sandboxLaunchReadGrants([]string{"codex", "exec", "-"}, work, env, true)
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
	if _, _, err := sandboxCommandReadOnly(t.Context(), []string{"codex", "exec", "-"}, work, []string{work}, env, false, false, true); err == nil {
		t.Fatalf("model launch with a substituted state link did not refuse")
	}

	// A plain task (shell/check) with the same environment gets only its
	// own executable — never the model identity, whatever environment
	// values it carries.
	writeExecutableFile(t, filepath.Join(base, "sh-real"))
	grants, err = sandboxLaunchReadGrants([]string{"sh-real", "-c", "true"}, work, env, false)
	if err != nil {
		t.Fatalf("plain task grants: %v", err)
	}
	want = []string{filepath.Join(base, "sh-real")}
	if !slices.Equal(grants, want) {
		t.Fatalf("plain task grants = %v, want %v", grants, want)
	}

	// An ordinary entry whose argv names a model CLI gets only the
	// executable even under model identity environment values: identity
	// context comes from the trusted dispatch, never from argv or env.
	writeExecutableFile(t, filepath.Join(base, "codex-real"))
	if err := os.Remove(filepath.Join(base, "codex")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "codex-real"), filepath.Join(base, "codex")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(auth, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	grants, err = sandboxLaunchReadGrants([]string{"codex", "exec", "-"}, work, env, false)
	if err != nil {
		t.Fatalf("ordinary launch with a CLI argv: %v", err)
	}
	want = []string{filepath.Join(base, "codex-real")}
	if !slices.Equal(grants, want) {
		t.Fatalf("ordinary launch with a CLI argv = %v, want only the executable %v", grants, want)
	}
	cmd, _, err := sandboxCommandReadOnly(t.Context(), []string{"codex", "exec", "-"}, work, []string{work}, env, false, false, false)
	if err != nil || cmd == nil {
		t.Fatalf("ordinary entry with a CLI argv: cmd=%v err=%v", cmd, err)
	}

	// An unresolvable program refuses the whole launch.
	if _, _, err := sandboxCommandReadOnly(t.Context(), []string{"definitely-missing-tool"}, work, []string{work}, env, false, false, false); err == nil {
		t.Fatalf("launch with an unresolvable program did not refuse")
	}
}

func TestSandboxArgvReadGrantsCarryExactFiles(t *testing.T) {
	base := realPath(t, t.TempDir())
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

	// The real absolute grant values ride only in the sandbox parameters:
	// exactly PH, the resolved work dir (D0 and its W0 write root), and the
	// two exact files as F0/F1 — no readable grants, no extra write roots,
	// no parent-directory or whole-set grant.
	want := map[string]string{
		"PH": "/users/op",
		"D0": dir,
		"W0": dir,
		"F0": tool,
		"F1": auth,
	}
	if len(params) != len(want) {
		t.Fatalf("sandbox parameters = %v, want exactly the %d entries of %v", params, len(want), want)
	}
	for _, p := range params {
		name, value, ok := strings.Cut(p, "=")
		if !ok {
			t.Fatalf("sandbox parameter %q is not NAME=VALUE", p)
		}
		if want[name] != value {
			t.Fatalf("sandbox parameter %s=%q, want %q", name, value, want[name])
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("sandbox parameters %v are missing: %v", params, want)
	}

	// The profile references the exact-file grants only as literal param
	// rules — never the values, never a parent-directory subpath grant.
	if got := strings.Count(profile, `(literal (param "F`); got != 2 {
		t.Fatalf("profile has %d exact-file literal rules, want 2:\n%s", got, profile)
	}
	for _, forbidden := range []string{"(subpath (param \"R", `(param "F2")`, `(param "W1")`, tool, auth, filepath.Dir(tool), filepath.Dir(auth), base} {
		if strings.Contains(profile, forbidden) {
			t.Fatalf("profile leaks %q; it must reference parameters only:\n%s", forbidden, profile)
		}
	}
}

// TestSandboxArgvReadLaunchCarriesNativeLaunchGrants proves the version
// probe's boundary (#1079) carries exactly the verified native launch grants
// for the same argv and probe environment: the Pi runtime reads (the release
// pointer and the pointed release) appear as explicit read grants, the exec
// program is the granted exact executable file, and a pi install WITHOUT the
// runtime layout keeps the entry-file-only grant — never a widened one.
// Actual native grant derivation and boundary construction; the command is
// not executed (nested hosts deny sandbox_apply at exec).
func TestSandboxArgvReadLaunchCarriesNativeLaunchGrants(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	base := realPath(t, t.TempDir())
	pi := filepath.Join(base, "bin", "pi")
	if err := os.MkdirAll(filepath.Dir(pi), 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutableFile(t, pi)
	nodeDir := filepath.Join(base, "tools")
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutableFile(t, filepath.Join(nodeDir, "node"))
	env := []string{"PATH=" + nodeDir, "HOME=" + base}

	// Without the managed Pi runtime layout: the entry file only, granted
	// as an exact read file.
	boxed, err := SandboxArgvReadLaunch([]string{pi, "--version"}, base, []string{base}, env)
	if err != nil {
		t.Fatalf("SandboxArgvReadLaunch without a runtime layout: %v", err)
	}
	if got := boxed[len(boxed)-2]; got != pi {
		t.Fatalf("exec program = %q, want the granted exact executable %q", got, pi)
	}
	for _, a := range boxed {
		if strings.Contains(a, "current-version") || strings.Contains(a, "releases") || strings.Contains(a, "tools/node") {
			t.Fatalf("runtime grant leaked without a runtime layout: %v", boxed)
		}
	}

	// With the managed Pi runtime layout: the pointer, the pointed release
	// and the PATH-selected node join the grants, still read-only.
	inst := filepath.Join(base, "install")
	if err := os.MkdirAll(filepath.Join(inst, "releases", "9.9.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(inst, "current-version")
	if err := os.WriteFile(pointer, []byte("9.9.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(inst, "releases", "9.9.1")
	boxed, err = SandboxArgvReadLaunch([]string{pi, "--version"}, base, []string{base}, env)
	if err != nil {
		t.Fatalf("SandboxArgvReadLaunch with a runtime layout: %v", err)
	}
	if got := boxed[len(boxed)-2]; got != pi {
		t.Fatalf("exec program = %q, want the granted exact executable %q", got, pi)
	}
	var reads []string
	for i, a := range boxed {
		if a == "-D" && i+1 < len(boxed) {
			if key, v, ok := strings.Cut(boxed[i+1], "="); ok && (strings.HasPrefix(key, "R") || strings.HasPrefix(key, "F")) {
				reads = append(reads, v)
			}
		}
	}
	for _, want := range []string{pi, pointer, release, filepath.Join(nodeDir, "node")} {
		if !slices.Contains(reads, want) {
			t.Fatalf("runtime read %q missing from grants %v (argv %v)", want, reads, boxed)
		}
	}
	for i, a := range boxed {
		if a == "-D" && i+1 < len(boxed) {
			if key, v, ok := strings.Cut(boxed[i+1], "="); ok && strings.HasPrefix(key, "W") && (v == pointer || v == release) {
				t.Fatalf("runtime read leaked into the writable set: %v", boxed)
			}
		}
	}

	// An unresolvable program refuses the probe boundary before anything
	// starts.
	if _, err := SandboxArgvReadLaunch([]string{"definitely-missing-tool", "--version"}, base, []string{base}, env); err == nil {
		t.Fatalf("unresolvable probe program did not refuse")
	}
}

// TestSandboxCommandCarriesToolReadGrants proves a launch whose context
// carries selected tool grants reads them into the boundary's explicit
// read-grant flow: a managed release directory becomes a recursive read
// subpath (R), an exact host entry file a literal read file (F), and
// nothing becomes writable.
func TestSandboxCommandCarriesToolReadGrants(t *testing.T) {
	work := t.TempDir()
	release := filepath.Join(work, "release-node-v1")
	if err := os.MkdirAll(release, 0o755); err != nil {
		t.Fatal(err)
	}
	hostEntry := filepath.Join(work, "host-go")
	if err := os.WriteFile(hostEntry, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := withToolReadGrants(t.Context(), []execprep.Selection{
		{Tool: toolenv.Node, Release: release, Entry: filepath.Join(release, "bin", "node")},
		{Tool: toolenv.Go, Entry: hostEntry},
	})
	cmd, _, err := sandboxCommandReadOnly(ctx, []string{"/bin/sh", "-c", "true"}, work, []string{work}, nil, false, false, false)
	if err != nil {
		t.Fatalf("sandboxCommandReadOnly: %v", err)
	}
	var reads, files []string
	for i, a := range cmd.Args {
		if a != "-D" || i+1 >= len(cmd.Args) {
			continue
		}
		key, v, ok := strings.Cut(cmd.Args[i+1], "=")
		if !ok {
			t.Fatalf("invalid sandbox parameter %q", cmd.Args[i+1])
		}
		if strings.HasPrefix(key, "R") {
			reads = append(reads, v)
		}
		if strings.HasPrefix(key, "F") {
			files = append(files, v)
		}
	}
	realRelease, err := filepath.EvalSymlinks(release)
	if err != nil {
		t.Fatal(err)
	}
	realEntry, err := filepath.EvalSymlinks(hostEntry)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(reads, realRelease) {
		t.Fatalf("release directory not granted as a read subpath: %v in %v", realRelease, cmd.Args)
	}
	if !slices.Contains(files, realEntry) {
		t.Fatalf("host entry not granted as an exact read file: %v in %v", realEntry, cmd.Args)
	}
	for _, a := range cmd.Args {
		if strings.HasPrefix(a, "W") && (strings.Contains(a, realRelease) || strings.Contains(a, realEntry)) {
			t.Fatalf("tool grant leaked into the writable set: %v", cmd.Args)
		}
	}
}

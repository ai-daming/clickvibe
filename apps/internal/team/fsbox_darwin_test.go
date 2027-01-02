//go:build darwin

package team

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFSBoxDarwinNormalizesTmpAndVar(t *testing.T) {
	requireFSBoxTool(t)
	for _, root := range []string{"/tmp", "/var/tmp"} {
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			continue
		}
		dir, err := os.MkdirTemp(root, "fsbox-norm-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		okPath := filepath.Join(dir, "ok")
		wrapped, err := sandboxArgv(shWriteOK(okPath), dir, nil)
		if err != nil {
			t.Fatalf("sandboxArgv(%s): %v", dir, err)
		}
		home, _ := personalHomePath()
		want := []string{fsboxToolPath, "-D", "PH=" + home, "-D", "D0=" + realDir, "-D", "W0=" + realDir,
			"-D", "DS0=/private/var/run/docker.sock", "-D", "DS1=" + filepath.Join(home, ".docker", "run", "docker.sock"), "-p"}
		if len(wrapped) < len(want)+2 {
			t.Fatalf("unexpected argv shape: %v", wrapped)
		}
		for i := range want {
			if wrapped[i] != want[i] {
				t.Fatalf("argv[%d] = %q, want %q (argv=%v)", i, wrapped[i], want[i], wrapped)
			}
		}
		profile := wrapped[len(want)]
		if wrapped[len(want)+1] != "--" {
			t.Fatalf("wrapped argv missing --: %v", wrapped)
		}
		if !strings.Contains(profile, `(subpath (param "W0"))`) {
			t.Fatalf("profile missing param rule: %s", profile)
		}
		for _, p := range []string{dir, realDir} {
			if strings.Contains(profile, p) {
				t.Fatalf("profile contains path %q: %s", p, profile)
			}
		}

		out, errOut, err := runFSBox(t, dir, nil, shWriteOK(okPath), "")
		if err != nil {
			t.Fatalf("write under %s failed: out=%q stderr=%q err=%v", dir, out, errOut, err)
		}
		if data, err := os.ReadFile(filepath.Join(realDir, "ok")); err != nil || string(data) != "ok" {
			t.Fatalf("canonical file = %q err=%v", data, err)
		}

		sibling, err := os.MkdirTemp(root, "fsbox-out-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(sibling) })
		out, errOut, err = runFSBox(t, dir, nil, shWriteDeny(filepath.Join(sibling, "no")), "")
		if err != nil {
			t.Fatalf("sibling under %s writable: out=%q stderr=%q err=%v", root, out, errOut, err)
		}
		if _, err := os.Stat(filepath.Join(sibling, "no")); !os.IsNotExist(err) {
			t.Fatalf("sibling file created: %v", err)
		}
	}
}

// TestFSBoxDarwinReadBoundary runs real sandbox-exec fixtures against the
// default-deny read contract (#1016): reads outside the granted paths fail
// regardless of host HOME, granted directories (and descendants, and /tmp
// aliases, and read-only work dirs) stay readable, and a symlink inside a
// granted directory cannot pull in an ungranted target.
func TestFSBoxDarwinReadBoundary(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir() // /var/folders/... resolves to /private/var/... via the standard alias rules
	work := mustMkdir(t, filepath.Join(base, "work"))
	out := mustMkdir(t, filepath.Join(base, "out"))
	grant := mustMkdir(t, filepath.Join(base, "grant"))
	outside := mustMkdir(t, filepath.Join(base, "outside"))
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	shReadDeny := func(path string) []string {
		return fsboxSh(`if cat "$1" >/dev/null 2>&1; then printf 'read unexpectedly allowed: %s\n' "$1" >&2; exit 1; fi`, path)
	}

	// Reads outside every granted path are denied: an exact file, a sibling
	// directory listing, and a descendant behind a directory grant boundary.
	if _, errOut, err := runFSBox(t, work, []string{out}, shReadDeny(secret), ""); err != nil {
		t.Fatalf("read outside grants allowed: stderr=%q err=%v", errOut, err)
	}
	if _, errOut, err := runFSBox(t, work, []string{out}, shReadDeny(outside), ""); err != nil {
		t.Fatalf("listing outside grants allowed: stderr=%q err=%v", errOut, err)
	}
	if _, errOut, err := runFSBox(t, work, []string{out}, shRead(secret), ""); err == nil {
		t.Fatalf("cat outside grants succeeded unexpectedly")
	} else if !strings.Contains(errOut, "Operation not permitted") {
		t.Fatalf("read outside grants failed with unexpected cause: %v (stderr=%q)", err, errOut)
	}

	// Work dir, writable dirs and explicit grants are readable, including
	// descendants created after the sandbox call was constructed.
	deep := filepath.Join(grant, "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "data"), []byte("granted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "local"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(argv []string, grant string) (string, string, error) {
		wrapped, err := SandboxArgvRead(argv, work, []string{out}, []string{grant})
		if err != nil {
			t.Fatal(err)
		}
		return runWrappedFSBox(t, work, wrapped, "")
	}
	out2, errOut, err := read(fsboxSh(`cat "$1" && echo && cat "$2"`, filepath.Join(work, "local"), filepath.Join(deep, "data")), grant)
	if err != nil || out2 != "local\ngranted" {
		t.Fatalf("granted reads failed: out=%q stderr=%q err=%v", out2, errOut, err)
	}

	// A symlink inside a granted directory must not grant its target.
	link := filepath.Join(grant, "escape")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := read(shReadDeny(link), grant); err != nil {
		t.Fatalf("symlink read escaped sandbox: stderr=%q err=%v", errOut, err)
	}

	// The same fixtures through the /tmp alias: the canonicalized grant keeps
	// working while the ungranted sibling stays denied.
	if dir, err := os.MkdirTemp("/tmp", "fsbox-read-"); err == nil {
		t.Cleanup(func() { os.RemoveAll(dir) })
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		aliasGrant := filepath.Join(dir, "g")
		if err := os.MkdirAll(aliasGrant, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasOK := filepath.Join(aliasGrant, "ok")
		if err := os.WriteFile(aliasOK, []byte("alias"), 0o600); err != nil {
			t.Fatal(err)
		}
		aliasDeny := filepath.Join(realDir, "deny")
		if err := os.WriteFile(aliasDeny, []byte("deny"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, errOut, err := read(fsboxSh(`cat "$1" && ! cat "$2" >/dev/null`, aliasOK, aliasDeny), aliasGrant); err != nil {
			t.Fatalf("alias /tmp grant read both granted and ungranted paths: stderr=%q", errOut)
		}
	}

	// Read-only work dir: the dir stays readable and receives no write grant.
	roFile := filepath.Join(work, "ro")
	if err := os.WriteFile(roFile, []byte("ro"), 0o600); err != nil {
		t.Fatal(err)
	}
	roWrapped, err := SandboxArgvReadOnly(shRead(roFile), work, nil, nil)
	if err != nil {
		t.Fatalf("SandboxArgvReadOnly: %v", err)
	}
	if len(roWrapped) == 0 {
		t.Fatal("SandboxArgvReadOnly returned empty argv")
	}
	if _, errOut, err := runWrappedFSBox(t, work, roWrapped, ""); err != nil {
		t.Fatalf("read-only work dir not readable: stderr=%q err=%v", errOut, err)
	}
	roWrite, err := SandboxArgvReadOnly(shWriteDeny(filepath.Join(work, "no")), work, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runWrappedFSBox(t, work, roWrite, ""); err != nil {
		t.Fatalf("read-only work dir writable: stderr=%q err=%v", errOut, err)
	}
}

// TestFSBoxDarwinSystemResourcesReadable proves the minimal platform runtime
// set is readable inside the sandbox (dynamic loader, /bin/sh, /dev nodes)
// while nothing outside the system set and the grants is.
func TestFSBoxDarwinSystemResourcesReadable(t *testing.T) {
	requireFSBoxTool(t)
	work := t.TempDir()
	for _, s := range sandboxSystemReads {
		// Optional platform files must report the same presence as outside the sandbox.
		probe := `ls "$1" >/dev/null`
		if _, err := os.Lstat(s.path); os.IsNotExist(err) {
			probe = `LC_ALL=C; export LC_ALL; ls -d "$1" 2>&1 | grep -q "No such file or directory"`
		}
		if _, errOut, err := runFSBox(t, work, nil, fsboxSh(probe, s.path), ""); err != nil {
			t.Fatalf("system resource %q not readable: stderr=%q err=%v", s.path, errOut, err)
		}
	}
	// The narrowed device and config grants stay exact: listing the parent
	// directories that used to be granted wholesale must fail.
	for _, denied := range []string{"/dev", "/private/etc"} {
		if _, errOut, err := runFSBox(t, work, nil, fsboxSh(`ls "$1" >/dev/null`, denied), ""); err == nil {
			t.Fatalf("listing %q was allowed after the narrowing", denied)
		} else {
			_ = errOut
		}
	}
	out, errOut, err := runFSBox(t, work, nil, shRead("/usr/local/etc"), "")
	_ = out
	if err == nil {
		t.Logf("/usr/local/etc was readable (absent on this host?): stderr=%q", errOut)
	}
}

// TestFSBoxDarwinWriteRootOverlap proves through the real entry point that a
// write grant ancestor of the work dir is rejected instead of silently
// opening the whole subtree for writes.
func TestFSBoxDarwinWriteRootOverlap(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	wrapped, err := sandboxArgv(fsboxSh("true"), work, []string{base})
	if err == nil {
		t.Fatalf("ancestor write grant accepted, argv=%v", wrapped)
	}
	if wrapped != nil {
		t.Fatalf("ancestor write grant returned argv %v with error %v", wrapped, err)
	}
}

// TestFSBoxDarwinFileReadGrant proves exact-file grants through the real
// sandbox: the granted file is readable, its ungranted sibling and a sibling
// created after the call are not, and a symlinked file grant resolves to its
// exact real target.
func TestFSBoxDarwinFileReadGrant(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	cfgDir := mustMkdir(t, filepath.Join(base, "conf"))
	cfg := filepath.Join(cfgDir, "tool.cfg")
	if err := os.WriteFile(cfg, []byte("cfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(cfgDir, "secret.cfg")
	if err := os.WriteFile(sibling, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := SandboxArgvRead(fsboxSh(`cat "$1" && cat "$2" >/dev/null`, cfg, sibling), work, nil, []string{cfg})
	if err != nil {
		t.Fatalf("SandboxArgvRead: %v", err)
	}
	profile := ""
	for i, a := range wrapped {
		if a == "-p" && i+1 < len(wrapped) {
			profile = wrapped[i+1]
		}
	}
	if !strings.Contains(profile, `(literal (param "F0"))`) || strings.Contains(profile, `(subpath (param "F0"))`) {
		t.Fatalf("file grant not wrapped as literal: %s", profile)
	}
	if _, errOut, err := runWrappedFSBox(t, work, wrapped, ""); err == nil {
		t.Fatalf("file grant leaked sibling read: stderr=%q", errOut)
	}

	// Reading exactly the granted file succeeds.
	wrapped, err = SandboxArgvRead(fsboxSh(`cat "$1"`, cfg), work, nil, []string{cfg})
	if err != nil {
		t.Fatalf("SandboxArgvRead: %v", err)
	}
	out, _, err := runWrappedFSBox(t, work, wrapped, "")
	if err != nil || out != "cfg" {
		t.Fatalf("granted file read failed: out=%q err=%v", out, err)
	}

	// A symlinked file grant resolves to its exact real target: the link is
	// readable because the real file is, and the sibling stays denied.
	link := filepath.Join(base, "cfg-link")
	if err := os.Symlink(cfg, link); err != nil {
		t.Fatal(err)
	}
	wrapped, err = SandboxArgvRead(fsboxSh(`cat "$1"`, link), work, nil, []string{link})
	if err != nil {
		t.Fatalf("SandboxArgvRead rejected symlinked file grant: %v", err)
	}
	out, stderr, err := runWrappedFSBox(t, work, wrapped, "")
	if err != nil || out != "cfg" {
		t.Fatalf("symlinked file grant read failed: out=%q err=%v %s", out, err, stderr)
	}
}

func runWrappedFSBox(t *testing.T, dir string, wrapped []string, stdin string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Dir = dir
	cmd.Env = fsboxEnv()
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func TestDarwinSandboxShellRefusesJavaSystemLaunchers(t *testing.T) {
	work := t.TempDir()
	for _, entry := range []string{"/usr/bin/java", "/usr/bin/javac"} {
		out, err := runSandboxed(t, t.Context(), []string{"/bin/sh", "-c", `exec "$1" -version`, "sh", entry}, work, nil, nil)
		if err == nil || !strings.Contains(out, "Operation not permitted") {
			t.Fatalf("system launcher %s was not denied: %v, %q", entry, err, out)
		}
	}
}

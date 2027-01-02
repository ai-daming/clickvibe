//go:build linux || darwin

package team

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func fsboxSh(script string, args ...string) []string {
	return append([]string{"/bin/sh", "-ec", script, "fsbox"}, args...)
}

func shWriteOK(paths ...string) []string {
	return fsboxSh(`for p in "$@"; do printf ok >"$p"; done`, paths...)
}

func shWriteDeny(paths ...string) []string {
	return fsboxSh(`for p in "$@"; do if printf bad >"$p" 2>/dev/null; then printf 'write unexpectedly allowed: %s\n' "$p" >&2; exit 1; fi; done`, paths...)
}

func shRead(path string) []string {
	return fsboxSh(`exec cat "$1"`, path)
}

func shEcho(args ...string) []string {
	return fsboxSh(`for a in "$@"; do printf '%s\n' "$a"; done`, args...)
}

func shIO() []string {
	return fsboxSh(`d=$(cat; printf x); d=${d%x}; printf 'err:%s' "$d" >&2; printf 'out:%s' "$d"`)
}

func shEnv() []string {
	return fsboxSh(`printf 'TMPDIR=%s' "${TMPDIR-}"`)
}

func shDevices() []string {
	return fsboxSh(`for d in /dev/null /dev/zero; do printf x >"$d"; done`)
}

func shShm(path string) []string {
	return fsboxSh(`printf shm >"$1" && rm "$1"`, path)
}

func shSpawn(allowed, denied string) []string {
	return fsboxSh(`/bin/sh -ec 'printf ok >"$1"' fsbox "$1"
if /bin/sh -ec 'printf bad >"$1"' fsbox "$2" 2>/dev/null; then
  printf 'child wrote outside sandbox\n' >&2
  exit 1
fi`, allowed, denied)
}

func requireFSBoxTool(t *testing.T) {
	t.Helper()
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		t.Fatalf("sandbox tool unavailable on this host: %v", err)
	}
}

func fsboxEnv(extra ...string) []string {
	override := map[string]bool{}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			override[k] = true
		}
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || override[k] {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func runFSBox(t *testing.T, dir string, writable []string, argv []string, stdin string, extraEnv ...string) (string, string, error) {
	t.Helper()
	wrapped, err := sandboxArgv(argv, dir, writable)
	if err != nil {
		t.Fatalf("sandboxArgv: %v", err)
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Dir = dir
	cmd.Env = fsboxEnv(extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func TestFSBoxValidationRejectsUnsafeInputs(t *testing.T) {
	base := t.TempDir()
	dir := mustMkdir(t, filepath.Join(base, "work"))
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(base, "link")
	if err := os.Symlink(dir, symlink); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(base, "rootlink")
	if err := os.Symlink("/", rootLink); err != nil {
		t.Fatal(err)
	}
	valid := []string{"/usr/bin/true"}
	cases := []struct {
		name     string
		argv     []string
		dir      string
		writable []string
	}{
		{"nil argv", nil, dir, nil},
		{"empty program", []string{"", "x"}, dir, nil},
		{"argv NUL", []string{"/usr/bin/true", "a\x00b"}, dir, nil},
		{"relative dir", valid, "relative/work", nil},
		{"missing dir", valid, filepath.Join(base, "missing"), nil},
		{"file dir", valid, file, nil},
		{"root dir", valid, "/", nil},
		{"symlink dir", valid, symlink, nil},
		{"symlink root dir", valid, rootLink, nil},
		{"control dir", valid, filepath.Join(base, "bad\nname"), nil},
		{"relative writable", valid, dir, []string{"extra"}},
		{"missing writable", valid, dir, []string{filepath.Join(base, "missing-w")}},
		{"file writable", valid, dir, []string{file}},
		{"root writable", valid, dir, []string{"/"}},
		{"symlink writable", valid, dir, []string{symlink}},
		{"symlink root writable", valid, dir, []string{rootLink}},
		{"control writable", valid, dir, []string{filepath.Join(base, "bad\nextra")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := sandboxArgv(tc.argv, tc.dir, tc.writable)
			if err == nil {
				t.Fatalf("sandboxArgv succeeded with %v", args)
			}
			if args != nil {
				t.Fatalf("sandboxArgv returned args %v with error %v", args, err)
			}
		})
	}
	old := fsboxToolPath
	defer func() { fsboxToolPath = old }()

	fsboxToolPath = filepath.Join(base, "missing-tool")
	args, err := sandboxArgv(shEcho("x"), dir, nil)
	if err == nil || args != nil {
		t.Fatalf("missing tool: args=%v err=%v, want nil args and error", args, err)
	}

	fake := filepath.Join(base, "fake-tool")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsboxToolPath = fake
	args, err = sandboxArgv(shEcho("x"), dir, nil)
	if err == nil || args != nil {
		t.Fatalf("non-executable tool: args=%v err=%v, want nil args and error", args, err)
	}
}

func TestFSBoxReadGrantValidation(t *testing.T) {
	base := t.TempDir()
	dir := mustMkdir(t, filepath.Join(base, "work"))
	cache := mustMkdir(t, filepath.Join(base, "cache"))
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(base, "link")
	grant := mustMkdir(t, filepath.Join(base, "grant"))
	if err := os.Symlink(grant, symlink); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(base, "filelink")
	if err := os.Symlink(file, symlinkFile); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	writable := []string{mustMkdir(t, filepath.Join(base, "out"))}

	if _, err := sandboxPathsReadGrant([]string{"/usr/bin/true"}, dir, writable, []string{"relative", "/", fifo, filepath.Join(base, "missing")}, false); err == nil {
		t.Fatalf("sandboxPathsReadGrant accepted invalid read grants")
	} else if !strings.Contains(err.Error(), "sandbox readable") {
		t.Fatalf("error %v does not name the read-grant entry", err)
	}

	// Read grants resolve symbolic links to their exact real target: the
	// symlinked directory grants the real directory, the symlinked file the
	// real file, and the containing directories stay out of the layout.
	layout, err := sandboxPathsReadGrant([]string{"/usr/bin/true"}, dir, writable, []string{symlink, symlinkFile}, false)
	if err != nil {
		t.Fatalf("sandboxPathsReadGrant: %v", err)
	}
	if len(layout.readable) != 1 || layout.readable[0] != grant {
		t.Fatalf("readable = %v, want resolved %q", layout.readable, grant)
	}
	if len(layout.readFiles) != 1 || layout.readFiles[0] != file {
		t.Fatalf("readFiles = %v, want resolved %q", layout.readFiles, file)
	}
	if len(layout.writable) != 2 || layout.writable[0] != dir || layout.writable[1] != writable[0] {
		t.Fatalf("writable = %v, want [%q %q]", layout.writable, dir, writable[0])
	}

	// Exact files are accepted as read grants and stay distinct from
	// directory grants; duplicates and paths already writable are dropped.
	layout, err = sandboxPathsReadGrant([]string{"/usr/bin/true"}, dir, writable, []string{cache, file, file, cache, dir, writable[0]}, false)
	if err != nil {
		t.Fatalf("sandboxPathsReadGrant: %v", err)
	}
	if len(layout.readable) != 1 || layout.readable[0] != cache {
		t.Fatalf("readable = %v, want only %q", layout.readable, cache)
	}
	if len(layout.readFiles) != 1 || layout.readFiles[0] != file {
		t.Fatalf("readFiles = %v, want only %q", layout.readFiles, file)
	}
	if len(layout.writable) != 2 || layout.writable[0] != dir || layout.writable[1] != writable[0] {
		t.Fatalf("writable = %v, want [%q %q]", layout.writable, dir, writable[0])
	}
}

func TestFSBoxWritesOnlyAuthorizedDirectories(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	extra := mustMkdir(t, filepath.Join(base, "extra"))
	outside := mustMkdir(t, filepath.Join(base, "outside"))
	outsideFile := filepath.Join(outside, "existing")
	if err := os.WriteFile(outsideFile, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The worktree and extra directory stay readable/writable; an
	// unrelated host directory is denied on the synthetic-root Linux
	// boundary and remains readable on the macOS write-only boundary.
	// (The earlier #1016 Linux read-only-host expectation is superseded by
	// the accepted #1017 synthetic-root isolation: unrelated directories
	// are neither listed nor readable on Linux.)
	inside := filepath.Join(work, "existing")
	if err := os.WriteFile(inside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runFSBox(t, work, []string{extra}, shRead(inside), "")
	if err != nil || out != "original" {
		t.Fatalf("read worktree: out=%q stderr=%q err=%v", out, errOut, err)
	}
	out, errOut, err = runFSBox(t, work, []string{extra}, shRead(outsideFile), "")
	if runtime.GOOS == "linux" {
		if err == nil || out != "" {
			t.Fatalf("unrelated host file readable on Linux: out=%q stderr=%q err=%v", out, errOut, err)
		}
	} else if err != nil || out != "original" {
		t.Fatalf("read outside: out=%q stderr=%q err=%v", out, errOut, err)
	}

	// The working directory and the extra directory are writable.
	workFile := filepath.Join(work, "inside")
	extraFile := filepath.Join(extra, "inside")
	out, errOut, err = runFSBox(t, work, []string{extra}, shWriteOK(workFile, extraFile), "")
	if err != nil {
		t.Fatalf("authorized writes failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
	for _, p := range []string{workFile, extraFile} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "ok" {
			t.Fatalf("%s = %q, err=%v; want ok", p, data, err)
		}
	}

	// A sibling directory, and an existing file in it, are not writable.
	newOutside := filepath.Join(outside, "new")
	out, errOut, err = runFSBox(t, work, []string{extra}, shWriteDeny(newOutside, outsideFile), "")
	if err != nil {
		t.Fatalf("denied writes leaked: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if _, err := os.Stat(newOutside); !os.IsNotExist(err) {
		t.Fatalf("outside file was created: %v", err)
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "original" {
		t.Fatalf("outside existing file changed: %q err=%v", data, err)
	}

	// A symlink inside a writable directory must not grant its target.
	escape := filepath.Join(work, "escape")
	if err := os.Symlink(outsideFile, escape); err != nil {
		t.Fatal(err)
	}
	out, errOut, err = runFSBox(t, work, []string{extra}, shWriteDeny(escape), "")
	if err != nil {
		t.Fatalf("symlink escaped sandbox: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "original" {
		t.Fatalf("symlink target changed: %q err=%v", data, err)
	}
	childAllowed := filepath.Join(work, "child")
	childDenied := filepath.Join(outside, "child")
	out, errOut, err = runFSBox(t, work, nil, shSpawn(childAllowed, childDenied), "")
	if err != nil {
		t.Fatalf("child sandbox test failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if data, err := os.ReadFile(childAllowed); err != nil || string(data) != "ok" {
		t.Fatalf("child allowed file: %q err=%v", data, err)
	}
	if _, err := os.Stat(childDenied); !os.IsNotExist(err) {
		t.Fatalf("child wrote outside sandbox: %v", err)
	}
}

func TestFSBoxArgumentLiteralSafety(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, `work "q" (x) $HOME \ 's' ; echo pwn`))
	extra := mustMkdir(t, filepath.Join(base, `extra "dir" \ (y)`))
	inside := filepath.Join(work, `a "b" $(x) \c`)
	out, errOut, err := runFSBox(t, work, []string{extra}, shWriteOK(inside, filepath.Join(extra, "f")), "")
	if err != nil {
		t.Fatalf("special-path write failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if data, err := os.ReadFile(inside); err != nil || string(data) != "ok" {
		t.Fatalf("special path = %q err=%v", data, err)
	}

	arg := `-x "quoted" $(touch /should-not-exist) ; echo pwn *`
	out, errOut, err = runFSBox(t, work, nil, shEcho(arg), "")
	if err != nil || strings.TrimSuffix(out, "\n") != arg {
		t.Fatalf("echo arg: out=%q stderr=%q err=%v, want %q", out, errOut, err, arg)
	}
	out, errOut, err = runFSBox(t, work, nil, shIO(), "hello-stdio\n")
	if err != nil {
		t.Fatalf("io helper failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if out != "out:hello-stdio\n" {
		t.Fatalf("stdout = %q, want out:hello-stdio\\n", out)
	}
	if errOut != "err:hello-stdio\n" {
		t.Fatalf("stderr = %q, want err:hello-stdio\\n", errOut)
	}

	tmp := filepath.Join(base, "caller-tmp")
	out, errOut, err = runFSBox(t, work, nil, shEnv(), "", "TMPDIR="+tmp)
	if err != nil || out != "TMPDIR="+tmp {
		t.Fatalf("TMPDIR passthrough: out=%q stderr=%q err=%v", out, errOut, err)
	}
	out, errOut, err = runFSBox(t, work, nil, shDevices(), "")
	if err != nil {
		t.Fatalf("device writes failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
}

// TestSandboxExecutableContract covers the shared transformation contract for
// the selected tool (#1016 F1): resolution happens only against the run's own
// PATH, nothing but the exact program file is produced — no parent directory,
// no prefix, no PATH neighbor — and a program outside the personal home is
// never filtered by location.
func TestSandboxExecutableContract(t *testing.T) {
	base := canonicalFixtureDir(t)
	bin := mustMkdir(t, filepath.Join(base, "bin"))
	other := mustMkdir(t, filepath.Join(base, "other"))
	tool := filepath.Join(bin, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A non-executable regular file in an earlier PATH entry must not shadow
	// the real tool.
	if err := os.WriteFile(filepath.Join(other, "tool"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + other + ":" + bin, "HOME=" + base}

	got, err := SandboxExecutable("tool", env)
	if err != nil {
		t.Fatalf("SandboxExecutable: %v", err)
	}
	if got != tool {
		t.Fatalf("SandboxExecutable = %q, want %q (first executable in run PATH)", got, tool)
	}

	// A program given with a path is validated the same way: it must be a
	// regular executable file, never a directory or a non-executable file.
	got, err = SandboxExecutable(tool, nil)
	if err != nil || got != tool {
		t.Fatalf("SandboxExecutable(%q) = %q, %v", tool, got, err)
	}
	if _, err = SandboxExecutable(bin, nil); err == nil {
		t.Fatalf("SandboxExecutable accepted absolute directory")
	}
	plain := filepath.Join(base, "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = SandboxExecutable(plain, nil); err == nil {
		t.Fatalf("SandboxExecutable accepted absolute non-executable file")
	}
	if _, err = SandboxExecutable(filepath.Join(base, "relative", "tool"), nil); err == nil {
		t.Fatalf("SandboxExecutable accepted relative program")
	}

	// A symlinked program resolves to its real target file: a symlink to a
	// directory is rejected, a symlink to a regular executable yields the
	// real target path.
	if err := os.Symlink(bin, filepath.Join(base, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if _, err = SandboxExecutable(filepath.Join(base, "dirlink"), nil); err == nil {
		t.Fatalf("SandboxExecutable accepted symlink to directory")
	}
	link := filepath.Join(base, "toollink")
	if err := os.Symlink(tool, link); err != nil {
		t.Fatal(err)
	}
	if g, e := SandboxExecutable(link, nil); e != nil || g != tool {
		t.Fatalf("SandboxExecutable(symlink) = %q, %v, want real file %q", g, e, tool)
	}

	// Outside the personal home is not a reason to drop the entry.
	outside := filepath.Join(base, "opt", "tool")
	if err := os.MkdirAll(filepath.Dir(outside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env = []string{"PATH=" + filepath.Dir(outside)}
	if g, e := SandboxExecutable("tool", env); e != nil || g != outside {
		t.Fatalf("SandboxExecutable outside home = %q, %v", g, e)
	}

	// Failures: no PATH in the run environment, a missing program, and an
	// empty program name.
	if _, err := SandboxExecutable("tool", nil); err == nil {
		t.Fatalf("SandboxExecutable without run PATH succeeded")
	}
	env = []string{"PATH=" + bin}
	if _, err := SandboxExecutable("missing", env); err == nil {
		t.Fatalf("SandboxExecutable accepted missing program")
	}
	if _, err := SandboxExecutable("", env); err == nil {
		t.Fatalf("SandboxExecutable accepted empty program")
	}

	// The resolved program is accepted as an exact read grant and lands in
	// readFiles as its real file; no directory grant appears for it.
	layout, err := sandboxPathsReadGrant([]string{"/usr/bin/true"}, mustMkdir(t, filepath.Join(base, "work")), nil, []string{outside}, false)
	if err != nil {
		t.Fatalf("sandboxPathsReadGrant: %v", err)
	}
	if len(layout.readFiles) != 1 || layout.readFiles[0] != outside {
		t.Fatalf("readFiles = %v, want exact file %q", layout.readFiles, outside)
	}
	if len(layout.readable) != 0 {
		t.Fatalf("readable = %v, want no derived directory grants", layout.readable)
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

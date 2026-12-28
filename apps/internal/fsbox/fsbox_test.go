//go:build linux

package fsbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func findArgvIndex(argv []string, needle string) int {
	for i, a := range argv {
		if a == needle {
			return i
		}
	}
	return -1
}

func TestArgvSyntheticRootNoHostRootBind(t *testing.T) {
	dir := t.TempDir()
	writable := t.TempDir()
	ro := t.TempDir()

	argv, err := Argv([]string{"sh", "-c", "echo hi"}, Spec{
		Dir:           dir,
		Writable:      []string{writable},
		ReadOnly:      []string{ro},
		SystemRuntime: true,
		Tmpfs:         []string{"/tmp"},
	})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")

	if findArgvIndex(argv, "--tmpfs") != 3 {
		// First tmpfs must be the synthetic root, right after the fixed
		// options, before any chdir or bind.
		t.Fatalf("synthetic root not first mount: %v", argv)
	}
	if strings.Contains(joined, "--ro-bind\n/") && strings.Contains(joined, "--ro-bind\n/\n/") {
		t.Fatalf("host root is bound: %v", argv)
	}
	if !strings.Contains(joined, "--tmpfs\n/") {
		t.Fatalf("missing synthetic root: %v", argv)
	}
	if strings.Contains(joined, "--ro-bind\n/\n/") {
		t.Fatalf("host root read-only bound: %v", argv)
	}
	for _, want := range []string{
		"--ro-bind\n" + ro + "\n" + ro,
		"--bind\n" + dir + "\n" + dir,
		"--bind\n" + writable + "\n" + writable,
		"--tmpfs\n/tmp",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in: %v", want, argv)
		}
	}
	// Hide covers come last, then the terminator and argv.
	if findArgvIndex(argv, "--") != len(argv)-4 {
		t.Fatalf("terminator misplaced: %v", argv)
	}
	if argv[len(argv)-3] != "sh" || argv[len(argv)-2] != "-c" {
		t.Fatalf("inner argv lost: %v", argv)
	}
}

func TestArgvReadOnlyDirAndOrder(t *testing.T) {
	dir := t.TempDir()
	argv, err := Argv([]string{"ls"}, Spec{Dir: dir, ReadOnlyDir: true, SystemRuntime: true})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--ro-bind\n"+dir+"\n"+dir) {
		t.Fatalf("read-only worktree not bound read-only: %v", argv)
	}
	if strings.Contains(joined, "\n--bind\n"+dir) {
		t.Fatalf("read-only worktree writable: %v", argv)
	}
	// Read-only binds must precede every writable bind.
	roLast, bindFirst := -1, len(argv)
	for i, a := range argv {
		if a == "--ro-bind" {
			roLast = i
		}
		if a == "--bind" && i < bindFirst {
			bindFirst = i
		}
	}
	if roLast > bindFirst {
		t.Fatalf("writable bind shadows read-only bind: %v", argv)
	}
}

func TestArgvWritableInsideReadOnlyComposes(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "cache")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"ls"}, Spec{Dir: t.TempDir(), ReadOnly: []string{parent}, Writable: []string{child}})
	if err != nil {
		t.Fatalf("writable subtree inside read-only parent: %v", err)
	}
	if findArgvIndex(argv, "--bind") < findArgvIndex(argv, "--ro-bind") {
		t.Fatalf("writable bind must come after read-only bind: %v", argv)
	}
}

func TestArgvValidationFailures(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()

	cases := []struct {
		name string
		spec Spec
		want string
	}{
		{"relative dir", Spec{Dir: "relative"}, "not absolute"},
		{"missing dir", Spec{Dir: filepath.Join(dir, "nope")}, "no such file"},
		{"root dir", Spec{Dir: "/"}, "filesystem root"},
		{"symlink dir", Spec{Dir: link}, "resolves through symlink"},
		{"home as dir", Spec{Dir: homeDir()}, "home directory"},
		{"home as writable", Spec{Dir: dir, Writable: []string{homeDir()}}, "covers the home directory"},
		{"home ancestor as read-only", Spec{Dir: dir, ReadOnly: []string{filepath.Dir(homeDir())}}, "covers the home directory"},
		{"writable inside read-only worktree", Spec{Dir: dir, ReadOnlyDir: true, Writable: []string{dir}}, "read-only dir"},
		{"read-only inside writable worktree", Spec{Dir: dir, ReadOnly: []string{dir}}, "overridden"},
		{"read-only listed twice", Spec{Dir: dir, Writable: []string{other}, ReadOnly: []string{other}}, "listed twice"},
		{"hide outside exposed", Spec{Dir: dir, Hide: []string{other}}, "outside every exposed path"},
		{"hide root", Spec{Dir: dir, ReadOnlyDir: true, Hide: []string{"/"}}, "synthetic root"},
		{"tmpfs root", Spec{Dir: dir, Tmpfs: []string{"/"}}, "synthetic root"},
		{"tmpfs collides with bind", Spec{Dir: dir, Writable: []string{other}, Tmpfs: []string{other}}, "collides"},
		{"relative tmpfs", Spec{Dir: dir, Tmpfs: []string{"tmp"}}, "not absolute"},
	}
	for _, tc := range cases {
		argv, err := Argv([]string{"sh"}, tc.spec)
		if tc.want == "" {
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err %v, want substring %q", tc.name, err, tc.want)
		}
		if argv != nil {
			t.Errorf("%s: argv returned on failure: %v", tc.name, argv)
		}
	}
}

func TestArgvReadOnlyFileEntry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"cat", file}, Spec{Dir: t.TempDir(), ReadOnly: []string{file}})
	if err != nil {
		t.Fatalf("read-only file entry: %v", err)
	}
	if !strings.Contains(strings.Join(argv, "\n"), "--ro-bind\n"+file+"\n"+file) {
		t.Fatalf("file not bound read-only: %v", argv)
	}
}

func TestArgvHideCoversLast(t *testing.T) {
	parent := t.TempDir()
	secret := filepath.Join(parent, "secret")
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"ls"}, Spec{Dir: t.TempDir(), ReadOnly: []string{parent}, Hide: []string{secret}})
	if err != nil {
		t.Fatalf("hide inside read-only: %v", err)
	}
	// The hide tmpfs must come after the read-only bind of the parent and
	// directly before the "--" terminator.
	secretIdx := findArgvIndex(argv, secret)
	if argv[secretIdx-1] != "--tmpfs" || secretIdx-2 <= findArgvIndex(argv, "--ro-bind") {
		t.Fatalf("hide cover before bind: %v", argv)
	}
	if secretIdx != len(argv)-3 {
		t.Fatalf("hide cover not last mount: %v", argv)
	}
}

func TestArgvHideInsideWritableRejected(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Argv([]string{"sh"}, Spec{Dir: dir, Hide: []string{sub}}); err == nil || !strings.Contains(err.Error(), "inside writable") {
		t.Fatalf("hide inside writable worktree: got %v", err)
	}
}

func TestArgvMissingToolFailsClosed(t *testing.T) {
	old := toolPath
	toolPath = "/nonexistent/bwrap"
	defer func() { toolPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "fsbox unavailable") || !strings.Contains(err.Error(), "bubblewrap") {
		t.Fatalf("missing tool: got %v", err)
	}
	if argv != nil {
		t.Fatalf("argv returned on failure: %v", argv)
	}
}

func TestArgvNonExecutableToolFailsClosed(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "bwrap")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := toolPath
	toolPath = fake
	defer func() { toolPath = old }()
	if _, err := Argv([]string{"sh"}, Spec{Dir: dir}); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("non-executable tool: got %v", err)
	}
}

//go:build linux

package fsbox

import (
	"os"
	"path/filepath"
	"slices"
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
	// Pin HOME to an existing controlled directory: the ambient HOME may
	// sit directly under the root (the managed Linux harness runs with
	// HOME=/tmp), where filepath.Dir(home) is "/" and fails earlier as the
	// filesystem root instead of exercising the home-ancestor cases below.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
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
		{"home ancestor as dir", Spec{Dir: filepath.Dir(homeDir())}, "covers the home directory"},
		{"writable worktree covering system runtime", Spec{Dir: "/etc", SystemRuntime: true}, "overridden"},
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
		// An exact host /tmp bind would replace the task-private /tmp tmpfs
		// with host content (Issue #1217); grants nested under /tmp compose.
		{"tmp shadow as dir", Spec{Dir: "/tmp"}, "shadow the task-private /tmp"},
		{"tmp shadow as writable", Spec{Dir: dir, Writable: []string{"/tmp"}}, "shadow the task-private /tmp"},
		{"tmp shadow as read-only", Spec{Dir: dir, ReadOnly: []string{"/tmp"}}, "shadow the task-private /tmp"},
		{"tmp shadow as optional read-only", Spec{Dir: dir, OptionalReadOnly: []string{"/tmp"}}, "shadow the task-private /tmp"},
		{"tmp shadow as alias box", Spec{Dir: dir, Aliases: []Alias{{Host: other, Box: "/tmp"}}}, "shadow the task-private /tmp"},
		{"tmp shadow as alias host", Spec{Dir: dir, Aliases: []Alias{{Host: "/tmp", Box: other}}}, "shadow the task-private /tmp"},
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

// TestArgvDefaultTmpTaskPrivate pins the #1217 contract: /tmp is always a
// synthetic writable task-private tmpfs mounted before every child bind —
// provided by the primitive when the caller does not list it and kept as a
// single mount when it does — never the 0555 read-only mount and never
// remounted read-only by the finalization.
func TestArgvDefaultTmpTaskPrivate(t *testing.T) {
	tmpMountPos := func(argv []string) int {
		for i, a := range argv {
			if a == "--tmpfs" && i+1 < len(argv) && argv[i+1] == "/tmp" {
				return i
			}
		}
		return -1
	}
	for _, spec := range []Spec{
		{Dir: t.TempDir()},
		{Dir: t.TempDir(), SystemRuntime: true},
		{Dir: t.TempDir(), SystemRuntime: true, Tmpfs: []string{"/tmp"}},
		{Dir: t.TempDir(), SystemRuntime: true, Tmpfs: []string{"/scratch"}},
	} {
		argv, err := Argv([]string{"sh"}, spec)
		if err != nil {
			t.Fatalf("Argv(%+v): %v", spec, err)
		}
		pos := tmpMountPos(argv)
		if pos < 0 {
			t.Fatalf("spec %+v: task-private /tmp tmpfs missing: %v", spec, argv)
		}
		if tmpMountPos(argv[pos+1:]) >= 0 {
			t.Fatalf("spec %+v: /tmp mounted more than once: %v", spec, argv)
		}
		if chdir := findArgvIndex(argv, "--chdir"); !(0 < pos && pos < chdir) {
			t.Fatalf("spec %+v: /tmp tmpfs must precede the child binds (pos %d, chdir %d): %v", spec, pos, chdir, argv)
		}
		if slices.Contains(argv, "--perms") {
			t.Fatalf("spec %+v: /tmp must be writable, not the 0555 read-only mount: %v", spec, argv)
		}
		if slices.Contains(finalRemountTargets(t, argv), "/tmp") {
			t.Fatalf("spec %+v: task-private /tmp remounted read-only: %v", spec, argv)
		}
	}
}

// TestArgvWritableUnderTmpComposes: a grant nested under /tmp composes with
// the task-private tmpfs like any nested bind — the bind shadows a subtree
// of the private tmpfs; only the exact /tmp bind is refused.
func TestArgvWritableUnderTmpComposes(t *testing.T) {
	managed, err := os.MkdirTemp("/tmp", "fsbox-under-tmp-")
	if err != nil {
		t.Fatalf("host /tmp not usable for a nested grant: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(managed) })
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), Writable: []string{managed}})
	if err != nil {
		t.Fatalf("nested grant under /tmp refused: %v", err)
	}
	tmpPos := -1
	for i, a := range argv {
		if a == "--tmpfs" && i+1 < len(argv) && argv[i+1] == "/tmp" {
			tmpPos = i
		}
	}
	bindPos := findArgvIndex(argv, "--bind")
	if !(0 < tmpPos && tmpPos < bindPos && slices.Contains(argv[bindPos:], managed)) {
		t.Fatalf("nested grant must bind after the /tmp tmpfs at its own path: %v", argv)
	}
}

// TestArgvSystemRuntimeFalseAddsNoRuntimeEntries pins the contract that
// SystemRuntime=false contributes no implicit /usr, /etc or /run entry and
// no internal mask: the caller owns every granted path.
func TestArgvSystemRuntimeFalseAddsNoRuntimeEntries(t *testing.T) {
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	for i, a := range argv {
		if (a == "--ro-bind" || a == "--tmpfs" || a == "--bind") && i+1 < len(argv) {
			p := argv[i+1]
			for _, banned := range []string{"/usr", "/etc/", "/run/"} {
				if strings.HasPrefix(p, banned) {
					t.Fatalf("implicit system entry %q in argv without SystemRuntime: %v", p, argv)
				}
			}
		}
	}
}

// TestArgvSystemRuntimeMinimized checks that the system runtime binds the
// existing merged-/usr layout, skips absent distribution entries, and masks
// /usr/local and /etc/ssl/private without any caller hide entry.
func TestArgvSystemRuntimeMinimized(t *testing.T) {
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), SystemRuntime: true})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--ro-bind\n/usr\n/usr") {
		t.Fatalf("system runtime missing /usr bind: %v", argv)
	}
	// The closed superset list includes /lib32; whether it enters depends on
	// the host (some runner images install it), so the assertion adapts:
	// present hosts bind it (at its resolved target), absent hosts skip it.
	if _, err := os.Lstat("/lib32"); err == nil {
		if !strings.Contains(joined, "--ro-bind\n/usr/lib32\n/lib32") && !strings.Contains(joined, "--ro-bind\n/lib32\n/lib32") {
			t.Fatalf("host has /lib32 but it is not bound into the system runtime: %v", argv)
		}
	} else if strings.Contains(joined, "/lib32") {
		t.Fatalf("absent distribution entry /lib32 must be skipped: %v", argv)
	}
	for _, want := range []string{"--tmpfs\n/usr/local", "--tmpfs\n/etc/ssl/private"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing internal mask %q: %v", want, argv)
		}
	}
}

// TestSystemBindSkipsAbsentEntries: an entry of the closed superset list
// that does not exist on the current distribution is skipped instead of
// failing the launch; every other error still fails closed.
func TestSystemBindSkipsAbsentEntries(t *testing.T) {
	old := systemRuntimeFiles
	systemRuntimeFiles = []string{"/etc/fsbox-definitely-absent"}
	defer func() { systemRuntimeFiles = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), SystemRuntime: true})
	if err != nil {
		t.Fatalf("absent optional entry must be skipped, got: %v", err)
	}
	if strings.Contains(strings.Join(argv, "\n"), "fsbox-definitely-absent") {
		t.Fatalf("absent entry bound anyway: %v", argv)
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

func TestArgvOptionalReadOnlySkipsVanishedEntry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	present := filepath.Join(dir, "present.new")
	if err := os.WriteFile(present, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "vanished.new")
	missingLink := filepath.Join(dir, "link.new")
	if err := os.Symlink(missing, missingLink); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:              t.TempDir(),
		OptionalReadOnly: []string{present, missing},
		Symlinks:         []Symlink{{Link: missingLink, Target: missing, Optional: true}},
	})
	if err != nil {
		t.Fatalf("optional grants must skip vanished entry: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--ro-bind-try\n"+present+"\n"+present) {
		t.Fatalf("present optional grant must use --ro-bind-try: %v", argv)
	}
	if strings.Contains(joined, missing) {
		t.Fatalf("vanished optional grant or link entered argv: %v", argv)
	}
	// Explicit grants remain fail-closed even when a missing path looks
	// like an opportunistic PATH entry.
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{missing}}); err == nil {
		t.Fatal("explicit read-only grant with missing path must fail closed")
	}
	// Optional entries still cannot grant the home directory or an
	// ancestor. HOME is pinned to an existing controlled directory because
	// the ambient HOME may sit directly under the root (the managed Linux
	// harness runs with HOME=/tmp), where filepath.Dir(home) is "/" and
	// fails earlier as the filesystem root instead of as the home-ancestor
	// case under test.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), OptionalReadOnly: []string{filepath.Dir(home)}}); err == nil || !strings.Contains(err.Error(), "covers the home directory") {
		t.Fatalf("optional home ancestor not refused: %v", err)
	}
}

func TestArgvAliasVanishedHostFailsClosed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, aliasDir); err != nil {
		t.Fatal(err)
	}
	missingHost := filepath.Join(t.TempDir(), "gone-root")
	if _, err := Argv([]string{"sh"}, Spec{
		Dir:     t.TempDir(),
		Aliases: []Alias{{Host: missingHost, Box: aliasDir}},
	}); err == nil {
		t.Fatal("explicit alias with vanished host must fail closed")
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
	// before the trailing read-only finalization (--remount-ro ... --).
	secretIdx := findArgvIndex(argv, secret)
	if secretIdx < 0 {
		t.Fatalf("hide mask for %q missing from argv: %v", secret, argv)
	}
	if argv[secretIdx-1] != "--tmpfs" || secretIdx-2 <= findArgvIndex(argv, "--ro-bind") {
		t.Fatalf("hide cover before bind: %v", argv)
	}
	sepIdx := findArgvIndex(argv, "--")
	if sepIdx < 0 {
		t.Fatalf("argv missing -- terminator: %v", argv)
	}
	// The finalization starts after the hide mask, sits entirely before the
	// terminator, and remounts both the synthetic root and the hide
	// destination (an empty mask, not a granted tmpfs) read-only. The
	// task-private /tmp tmpfs stays writable: it is write authority
	// (Issue #1217), so the finalization never remounts it.
	targets := finalRemountTargets(t, argv)
	for _, want := range []string{"/", secret} {
		if !slices.Contains(targets, want) {
			t.Fatalf("finalization does not remount %q read-only: %v", want, argv)
		}
	}
	if slices.Contains(targets, "/tmp") {
		t.Fatalf("task-private /tmp remounted read-only: %v", argv)
	}
	for i, a := range argv {
		if a == "--remount-ro" {
			if i <= secretIdx || i+1 >= sepIdx {
				t.Fatalf("finalization remount outside the post-mask pre-terminator window: %v", argv)
			}
		}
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

func TestArgvAliases(t *testing.T) {
	real := filepath.Join(t.TempDir(), "opt", "node-v1")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(real, "node")
	if err := os.WriteFile(exe, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:     t.TempDir(),
		Aliases: []Alias{{Host: real, Box: "/home/u/.local/opt/node"}},
	})
	if err != nil {
		t.Fatalf("alias bind: %v", err)
	}
	if !strings.Contains(strings.Join(argv, "\n"), "--ro-bind\n"+real+"\n/home/u/.local/opt/node") {
		t.Fatalf("alias not bound at its sandbox path: %v", argv)
	}

	link := filepath.Join(t.TempDir(), "pi")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), Aliases: []Alias{{Host: link, Box: "/x/pi"}}}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink alias host must be rejected: %v", err)
	}
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), Aliases: []Alias{{Host: real, Box: "relative"}}}); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("relative alias box must be rejected: %v", err)
	}
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), Aliases: []Alias{{Host: real, Box: "/"}}}); err == nil || !strings.Contains(err.Error(), "sandbox root") {
		t.Fatalf("root alias box must be rejected: %v", err)
	}
	if _, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{real}, Aliases: []Alias{{Host: real, Box: real}}}); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("alias box colliding with a bind must be rejected: %v", err)
	}
	// A writable grant inside the alias box composes (read-only parent).
	cache := filepath.Join(real, "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err = Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		Aliases:  []Alias{{Host: real, Box: "/opt/node"}},
		Writable: []string{cache},
	})
	if err != nil {
		t.Fatalf("writable subtree inside alias: %v", err)
	}
	if findArgvIndex(argv, "--bind") < findArgvIndex(argv, "--ro-bind") {
		t.Fatalf("alias bind must precede writable binds: %v", argv)
	}
	// An alias box covered by a writable grant would be overridden.
	wdir := t.TempDir()
	wpath := filepath.Join(wdir, "w")
	if err := os.Mkdir(wpath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		Writable: []string{wpath},
		Aliases:  []Alias{{Host: real, Box: wpath}},
	}); err == nil || !strings.Contains(err.Error(), "overridden") {
		t.Fatalf("alias box inside writable must be rejected: %v", err)
	}
}

func TestArgvWritableAlias(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	neighbor := filepath.Join(root, "neighbor")
	for _, d := range []string{home, neighbor} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A writable alias whose host is not an approved writable grant is an
	// undeclared write source and must fail closed.
	_, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		Writable: []string{neighbor},
		Aliases:  []Alias{{Host: home, Box: "/home/boxhome", Writable: true}},
	})
	if err == nil || !strings.Contains(err.Error(), "not an approved writable grant") {
		t.Fatalf("undeclared writable alias source must be refused: %v", err)
	}
	// The same alias with the host declared writable composes: the alias is
	// only a second sandbox pathname for the already approved grant.
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		Writable: []string{home},
		Aliases:  []Alias{{Host: home, Box: "/home/boxhome", Writable: true}},
	})
	if err != nil {
		t.Fatalf("approved writable alias refused: %v", err)
	}
	if !strings.Contains(strings.Join(argv, "\n"), "--bind\n"+home+"\n/home/boxhome") {
		t.Fatalf("writable alias not bound read-write at its box path: %v", argv)
	}
	// A read-only alias of the same host stays a distinct, non-writable
	// grant and must not smuggle write permission.
	argv, err = Argv([]string{"sh"}, Spec{
		Dir:     t.TempDir(),
		Aliases: []Alias{{Host: home, Box: "/home/boxhome"}},
	})
	if err != nil {
		t.Fatalf("read-only alias refused: %v", err)
	}
	if !strings.Contains(strings.Join(argv, "\n"), "--ro-bind\n"+home+"\n/home/boxhome") {
		t.Fatalf("read-only alias must be bound read-only: %v", argv)
	}
}

func TestMountMasksSubmounts(t *testing.T) {
	binds := []bind{{host: "/h/work", box: "/h/work"}}
	tmpfs := map[string]bool{}
	hidden := map[string]bool{}
	masks, rebinds := mountMasks([]string{
		"/", "/proc", "/h/work", // bind root itself: no mask
		"/h/work/alias",    // recursive alias: masked
		"/h/work/mnt/deep", // nested mount: masked
		"/h/other",         // outside the bind: ignored
	}, binds, tmpfs, hidden)
	want := []string{"/h/work/alias", "/h/work/mnt/deep"}
	if strings.Join(masks, ",") != strings.Join(want, ",") || len(rebinds) != 0 {
		t.Fatalf("mountMasks = %v, %v, want %v, none", masks, rebinds, want)
	}

	// Only an exact bind of the mount root authorizes the whole mounted
	// tree: nothing is masked and nothing is re-applied.
	withRoot := append(append([]bind{}, binds...), bind{host: "/h/work/alias", box: "/h/work/alias"})
	masks, rebinds = mountMasks([]string{"/h/work/alias"}, withRoot, tmpfs, hidden)
	if len(masks) != 0 || len(rebinds) != 0 {
		t.Fatalf("exact mount-root bind must keep the tree: %v, %v", masks, rebinds)
	}

	// A grant strictly inside a mounted tree must not unmask its mounted
	// parent: the parent destination is masked and the child bind is
	// re-applied after the mask (Issue #1017 boundary fix).
	withChild := append(append([]bind{}, binds...), bind{host: "/h/work/alias/data", box: "/h/work/alias/data"})
	masks, rebinds = mountMasks([]string{"/h/work/alias"}, withChild, tmpfs, hidden)
	if strings.Join(masks, ",") != "/h/work/alias" {
		t.Fatalf("mounted parent not masked despite nested child grant: %v", masks)
	}
	if len(rebinds) != 1 || rebinds[0].host != "/h/work/alias/data" || rebinds[0].box != "/h/work/alias/data" {
		t.Fatalf("authorized child not re-applied after the mask: %v", rebinds)
	}

	// Cover is computed against the projected sandbox destination: an
	// aliased bind masks the mount at the aliased path, and a child grant
	// whose destination the mask does not cover is not re-applied (its own
	// bind already scoped it to the authorized subtree).
	masks, rebinds = mountMasks([]string{"/h/work/mnt"}, []bind{{host: "/h/work", box: "/opt/work"}}, tmpfs, hidden)
	if strings.Join(masks, ",") != "/opt/work/mnt" || len(rebinds) != 0 {
		t.Fatalf("alias projection mask wrong: %v, %v", masks, rebinds)
	}
	masks, rebinds = mountMasks([]string{"/h/work/mnt"}, []bind{{host: "/h/work", box: "/opt/work"}, {host: "/h/work/mnt/child", box: "/h/work/mnt/child"}}, tmpfs, hidden)
	if strings.Join(masks, ",") != "/opt/work/mnt" || len(rebinds) != 0 {
		t.Fatalf("child outside the masked destination must not be re-applied: %v, %v", masks, rebinds)
	}

	// Mounts fully covered by an internal runtime mask need no masks of
	// their own: the /usr/local mask is applied before every grant and
	// mount mask and hides everything under it, and the extra masks would
	// only make bubblewrap create their mountpoint directories on the
	// mask, polluting it (observed live on a host mounting trees under
	// /usr/local, Issue #1017). A grant bound at or above the mount
	// replaces the mask content, so its nested mounts keep their masks.
	internal := map[string]bool{"/usr/local": true}
	internalHidden := map[string]bool{"/usr/local": true}
	usrBinds := []bind{{host: "/usr", box: "/usr"}}
	usrMounts := []string{
		"/usr/local",                    // the mask path itself
		"/usr/local/lib/node_modules/x", // submount under the mask
		"/usr/local/bin/mihomo",         // submount under the mask
	}
	masks, rebinds = mountMasks(usrMounts, usrBinds, tmpfs, internalHidden)
	masks, _ = dedupeMountMasks(masks, rebinds, internalHidden, internal, nil, nil, nil)
	if len(masks) != 0 || len(rebinds) != 0 {
		t.Fatalf("mounts under an internal mask must not be masked again: %v, %v", masks, rebinds)
	}
	withBin := []bind{{host: "/h/bin", box: "/usr/local/bin"}}
	masks, rebinds = mountMasks([]string{"/usr/local/lib/node_modules/x", "/usr/local/bin/mihomo"}, append(usrBinds, withBin...), tmpfs, internalHidden)
	masks, _ = dedupeMountMasks(masks, rebinds, internalHidden, internal, withBin, nil, nil)
	if strings.Join(masks, ",") != "/usr/local/bin/mihomo" || len(rebinds) != 0 {
		t.Fatalf("a nested mount under a grant inside the mask keeps its mask; mounts outside the grant stay covered: %v, %v", masks, rebinds)
	}
	masks, rebinds = mountMasks([]string{"/usr/local/lib/node_modules/x", "/usr/local/bin/mihomo"}, usrBinds, tmpfs, internalHidden)
	masks, _ = dedupeMountMasks(masks, rebinds, internalHidden, internal, []bind{{host: "/usr/local", box: "/usr/local"}}, nil, nil)
	if strings.Join(masks, ",") != "/usr/local/lib/node_modules/x,/usr/local/bin/mihomo" || len(rebinds) != 0 {
		t.Fatalf("nested mounts under a covering grant keep their masks: %v, %v", masks, rebinds)
	}
}

func TestMountinfoTruncatedTableFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mountinfo")
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()

	line := "36 60 8:1 / / rw - ext4 /dev/sda1 rw\n"
	// A table whose truncation lands exactly on a newline boundary: the
	// padded first line (leading spaces are valid field separators) makes
	// the total exactly maxMountinfoBytes+1 bytes of complete lines.
	pad := maxMountinfoBytes + 1 - 2*len(line)
	if pad < 0 {
		pad = 0
	}
	table := strings.Repeat(" ", pad) + line + line
	if len(table) != maxMountinfoBytes+1 {
		t.Fatalf("fixture misbuilt: %d bytes", len(table))
	}
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mountPoints(); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("newline-boundary truncation not detected: %v", err)
	}

	// A cut inside a line (no trailing newline) is detected too, even when
	// the partial line still parses: few enough lines to stay under the
	// entry bound, with the byte total exactly at the read bound.
	padded := strings.Repeat(" ", 263) + line      // 300 bytes, still a valid line
	full := strings.Repeat(padded, 3495)           // 1048500 bytes
	partial := strings.Repeat(" ", 43) + line[:34] // 77 bytes, parses as a mount point
	if len(full)+len(partial) != maxMountinfoBytes+1 {
		t.Fatalf("fixture misbuilt: %d bytes", len(full)+len(partial))
	}
	if err := os.WriteFile(path, []byte(full+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mountPoints(); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("mid-line truncation not detected: %v", err)
	}
}

func TestMountinfoMalformedDiagnosticBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mountinfo")
	long := "x" + strings.Repeat("y", 4000) + " garbage line without separator\n"
	if err := os.WriteFile(path, []byte(long), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	_, err := mountPoints()
	if err == nil || !strings.Contains(err.Error(), "malformed mountinfo") {
		t.Fatalf("malformed table must fail closed: %v", err)
	}
	if len(err.Error()) > 300 || strings.Contains(err.Error(), strings.Repeat("y", 300)) {
		t.Fatalf("diagnostic not bounded/redacted (%d bytes): %.120q", len(err.Error()), err.Error())
	}
}

func TestMountinfoParsing(t *testing.T) {
	dir := t.TempDir()
	table := "36 60 8:1 / / rw - ext4 /dev/sda1 rw\n" +
		"40 36 8:1 /x " + dir + "/mnt\\040x rw - ext4 /dev/sda1 rw\n"
	path := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	mps, err := mountPoints()
	if err != nil {
		t.Fatalf("mountPoints: %v", err)
	}
	if len(mps) != 2 || mps[1] != dir+"/mnt x" {
		t.Fatalf("mount points = %q, want escaped space decoded", mps)
	}
	// A malformed table fails closed.
	if err := os.WriteFile(path, []byte("garbage line without separator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mountPoints(); err == nil {
		t.Fatal("malformed mountinfo must fail closed")
	}
}

func TestArgvAutoMasksDiscoveredMounts(t *testing.T) {
	if err := os.MkdirAll("/proc/self", 0o500); err != nil { // /proc/self exists; probe mount table sanity
		t.Fatal(err)
	}
	// The host /run/systemd/resolve is bound by the system runtime; inject a
	// synthetic mount table placing a tree under a granted writable dir and
	// verify the argv masks it without any caller Hide entry.
	work := t.TempDir()
	sub := filepath.Join(work, "mounted")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /x " + sub + " rw - ext4 - rw\n"
	path := filepath.Join(work, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), Writable: []string{work}})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	if !strings.Contains(strings.Join(argv, "\n"), "--tmpfs\n"+sub) {
		t.Fatalf("submount under a writable grant not masked: %v", argv)
	}
}

// TestArgvNestedChildGrantMaskedThenReapplied: a read-only grant strictly
// inside a mounted tree must not expose the mounted parent or its other
// content; the argv masks the projected parent destination and re-applies
// the child bind after the mask.
func TestArgvNestedChildGrantMaskedThenReapplied(t *testing.T) {
	work := t.TempDir()
	mnt := filepath.Join(work, "mnt")
	child := filepath.Join(mnt, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /x " + mnt + " rw - ext4 - rw\n"
	path := filepath.Join(work, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{work, child}})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	maskIdx := findArgvIndex(argv, mnt)
	rebindIdx := -1
	for i, a := range argv {
		if a == child && argv[i-1] == "--ro-bind" {
			rebindIdx = i
		}
	}
	workBindIdx := findArgvIndex(argv, work)
	if maskIdx < 0 || rebindIdx < 0 {
		t.Fatalf("missing mask or child re-bind: %v", argv)
	}
	if argv[maskIdx-1] != "--tmpfs" {
		t.Fatalf("mounted parent not masked: %v", argv)
	}
	if !(maskIdx < rebindIdx && workBindIdx < maskIdx) {
		t.Fatalf("child re-bind must follow the mask, mask after the parent bind: %v", argv)
	}
}

// TestArgvNestedMountMasksDeduplicated: when a mount and its submount are
// both projected under one bind, the submount mask lands strictly inside
// the already-masked parent destination and must be dropped — bubblewrap
// creates the destination of every later mount inside the earlier one, so
// the duplicate mask would re-create an empty directory inside a tree the
// parent mask must show as completely empty. Shadowing is judged per
// projected sandbox destination: the same mount under an aliased bind of
// the same directory keeps its own mask at the aliased path.
func TestArgvNestedMountMasksDeduplicated(t *testing.T) {
	work := t.TempDir()
	mnt := filepath.Join(work, "mnt")
	deep := filepath.Join(mnt, "deep")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /x " + mnt + " rw - ext4 - rw\n" +
		"3 2 8:1 /y " + deep + " rw - ext4 - rw\n"
	path := filepath.Join(work, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()

	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{work}})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--tmpfs\n"+mnt) {
		t.Fatalf("mounted parent not masked: %v", argv)
	}
	if strings.Contains(joined, deep) {
		t.Fatalf("submount mask re-created inside the already-masked parent: %v", argv)
	}

	// An aliased projection of the same directory is masked independently
	// at its own destination: the parent mask there deduplicates its
	// submount, the mask itself stays.
	argv, err = Argv([]string{"sh"}, Spec{
		Dir:     t.TempDir(),
		Aliases: []Alias{{Host: work, Box: "/opt/alias"}},
	})
	if err != nil {
		t.Fatalf("Argv alias: %v", err)
	}
	joined = strings.Join(argv, "\n")
	if !strings.Contains(joined, "--tmpfs\n/opt/alias/mnt") {
		t.Fatalf("aliased mounted parent not masked at its own destination: %v", argv)
	}
	if strings.Contains(joined, "/opt/alias/mnt/deep") {
		t.Fatalf("aliased submount mask duplicated under the aliased parent mask: %v", argv)
	}
}

// TestArgvMaskUnderMaskKeptForReappliedChildGrant: a submount mask under
// another mask must survive when a re-applied child grant re-exposes that
// subtree — the grant's recursive bind carries its submounts, and the
// re-applied tree still needs its masks; a submount outside every
// re-applied grant is still dropped.
func TestArgvMaskUnderMaskKeptForReappliedChildGrant(t *testing.T) {
	work := t.TempDir()
	mnt := filepath.Join(work, "mnt")
	child := filepath.Join(mnt, "child")
	sub := filepath.Join(child, "sub")
	deep := filepath.Join(mnt, "deep")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /x " + mnt + " rw - ext4 - rw\n" +
		"3 2 8:1 /y " + sub + " rw - ext4 - rw\n" +
		"4 2 8:1 /z " + deep + " rw - ext4 - rw\n"
	path := filepath.Join(work, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{work, child}})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	for _, want := range []string{"--tmpfs\n" + mnt, "--tmpfs\n" + sub, "--ro-bind\n" + child} {
		if !strings.Contains(joined, want) {
			t.Fatalf("re-applied child grant lost its submount mask (%q missing): %v", want, argv)
		}
	}
	if strings.Contains(joined, "--tmpfs\n"+deep) {
		t.Fatalf("submount outside every re-applied grant re-created under the parent mask: %v", argv)
	}
	if strings.Contains(joined, "--ro-bind\n"+deep) {
		t.Fatalf("unauthorized submount re-applied: %v", argv)
	}
}

// TestArgvMountTableFailureFailsClosed: a synthetic mount table that cannot
// be read or parsed makes Argv fail closed with the mount-table diagnostic;
// the launch must not proceed against an unknown mount state.
func TestArgvMountTableFailureFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mountinfo")
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()

	// Missing table.
	_, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "mount table") {
		t.Fatalf("unreadable mount table must fail closed: %v", err)
	}

	// Malformed table.
	if err := os.WriteFile(path, []byte("garbage line without separator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Argv([]string{"sh"}, Spec{Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "mount table") || !strings.Contains(err.Error(), "malformed mountinfo") {
		t.Fatalf("malformed mount table must fail closed through Argv: %v", err)
	}
}

// TestArgvSystemRuntimeMaskProjectedOverAliases: an aliased /usr is masked
// at its aliased destination too, so /usr/local leaks nowhere; an explicit
// grant strictly inside /usr/local keeps the mask and is re-applied after
// it, while the unauthorized sibling stays masked.
func TestArgvSystemRuntimeMaskProjectedOverAliases(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:           t.TempDir(),
		SystemRuntime: true,
		Aliases:       []Alias{{Host: "/usr", Box: "/opt/sysusr"}},
	})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	for _, want := range []string{"--tmpfs\n/usr/local", "--tmpfs\n/opt/sysusr/local", "--tmpfs\n/etc/ssl/private"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing projected mask %q: %v", want, argv)
		}
	}

	// An authorized /usr/local-equivalent tool path (here through an alias
	// into the masked tree): mask stays, grant re-applied after it.
	argv, err = Argv([]string{"sh"}, Spec{
		Dir:           t.TempDir(),
		SystemRuntime: true,
		Aliases:       []Alias{{Host: tool, Box: "/usr/local/bin/tool"}},
	})
	if err != nil {
		t.Fatalf("Argv with authorized /usr/local tool: %v", err)
	}
	joined = strings.Join(argv, "\n")
	maskIdx := findArgvIndex(argv, "/usr/local")
	rebindIdx := -1
	for i := 1; i < len(argv); i++ {
		if argv[i] == tool && argv[i-1] == "--ro-bind" {
			rebindIdx = i
		}
	}
	if argv[maskIdx-1] != "--tmpfs" || rebindIdx < 0 || rebindIdx < maskIdx {
		t.Fatalf("/usr/local mask or tool re-bind wrong: %v", argv)
	}
}

// TestArgvInternalMaskCoversNestedMounts is the regression for the live
// /usr/local boundary failure on a host that mounts trees under /usr/local
// (a tmpfs on /usr/local with submounts below it): the /usr/local mask
// already hides those mounts completely, so no nested mount masks may be
// emitted — bubblewrap would create their mountpoint directories on the
// mask, and the masked /usr/local would stop being empty (a lib/ tree and
// a bin sibling appeared, Issue #1017).
func TestArgvInternalMaskCoversNestedMounts(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(t.TempDir(), "fsbox-tool")
	if err := os.WriteFile(tool, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /usr /usr ro - ext4 - rw\n" +
		"3 2 0:42 / /usr/local rw - tmpfs - rw\n" +
		"4 3 8:1 /pkg /usr/local/lib/node_modules/pkg rw - ext4 - rw\n" +
		"5 3 8:1 /mihomo /usr/local/bin/mihomo rw - ext4 - rw\n"
	path := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:           t.TempDir(),
		SystemRuntime: true,
		Aliases:       []Alias{{Host: tool, Box: "/usr/local/bin/fsbox-tool"}},
	})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--tmpfs\n/usr/local") {
		t.Fatalf("internal /usr/local mask missing: %v", argv)
	}
	for _, banned := range []string{"--tmpfs\n/usr/local/lib", "--tmpfs\n/usr/local/bin/mihomo"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("redundant nested mount mask %q would pollute the /usr/local mask: %v", banned, argv)
		}
	}
	// The authorized tool grant itself is unaffected.
	if !strings.Contains(joined, "--ro-bind\n"+tool+"\n/usr/local/bin/fsbox-tool") {
		t.Fatalf("authorized /usr/local tool grant missing: %v", argv)
	}
}

// TestArgvSymlinks pins the sandbox-visible symlink contract: the link is
// emitted after every bind, mask and re-application; its target must be
// covered by the bind set, its path must not collide with a bind, tmpfs,
// writable grant or the work dir, and every invalid form fails closed.
func TestArgvSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "pkg", "cli.js")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := t.TempDir()

	argv, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		ReadOnly: []string{filepath.Join(dir, "pkg")},
		Symlinks: []Symlink{{Link: linkDir + "/pi", Target: target}},
	})
	if err != nil {
		t.Fatalf("symlink spec: %v", err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "--symlink\n"+target+"\n"+linkDir+"/pi") {
		t.Fatalf("symlink not emitted: %v", argv)
	}
	// Links come after the re-application block: a link whose target lies
	// in a re-applied child grant still points at an existing path.
	if findArgvIndex(argv, "--symlink") < findArgvIndex(argv, "--ro-bind") {
		t.Fatalf("symlink must follow every bind: %v", argv)
	}

	other := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	masked := filepath.Join(dir, "pkg", "masked-tool")
	if err := os.WriteFile(masked, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	wdir := t.TempDir()
	wsub := filepath.Join(wdir, "w")
	if err := os.Mkdir(wsub, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		spec Spec
		want string
	}{
		{"relative link", Spec{Dir: dir, Symlinks: []Symlink{{Link: "pi", Target: target}}}, "not absolute"},
		{"root link", Spec{Dir: dir, Symlinks: []Symlink{{Link: "/", Target: target}}}, "sandbox root"},
		{"relative target", Spec{Dir: dir, Symlinks: []Symlink{{Link: linkDir + "/pi", Target: "cli.js"}}}, "not a usable absolute path"},
		{"uncovered target", Spec{Dir: dir, Symlinks: []Symlink{{Link: linkDir + "/pi", Target: other}}}, "not covered by any bind"},
		{"link collides with bind", Spec{Dir: dir, ReadOnlyDir: true, ReadOnly: []string{filepath.Join(dir, "pkg")}, Symlinks: []Symlink{{Link: filepath.Join(dir, "pkg"), Target: target}}}, "collides with a bind"},
		{"link collides with tmpfs", Spec{Dir: dir, Tmpfs: []string{linkDir + "/t"}, Symlinks: []Symlink{{Link: linkDir + "/t", Target: target}}}, "collides with a tmpfs"},
		{"link inside work dir", Spec{Dir: dir, Symlinks: []Symlink{{Link: filepath.Join(dir, "pi"), Target: target}}, ReadOnlyDir: true}, "inside the work dir"},
		{"link inside writable", Spec{Dir: dir, Writable: []string{wsub}, Symlinks: []Symlink{{Link: filepath.Join(wsub, "pi"), Target: target}}}, "inside writable"},
		{"duplicate link", Spec{Dir: dir, ReadOnlyDir: true, ReadOnly: []string{filepath.Join(dir, "pkg")}, Symlinks: []Symlink{{Link: linkDir + "/pi", Target: target}, {Link: linkDir + "/pi", Target: masked}}}, "already linked"},
	}
	for _, tc := range cases {
		argv, err := Argv([]string{"sh"}, tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err %v, want substring %q", tc.name, err, tc.want)
		}
		if argv != nil {
			t.Errorf("%s: argv returned on failure: %v", tc.name, argv)
		}
	}
	// A link inside a masked internal tree (SystemRuntime masks
	// /usr/local-style projections) still validates when its target is a
	// re-applied child grant.
	usrTool := filepath.Join(dir, "usr-local", "bin", "tool")
	if err := os.MkdirAll(filepath.Dir(usrTool), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(usrTool, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Argv([]string{"sh"}, Spec{
		Dir:           t.TempDir(),
		SystemRuntime: true,
		ReadOnly:      []string{usrTool},
		Symlinks:      []Symlink{{Link: linkDir + "/tool", Target: usrTool}},
	}); err != nil {
		t.Fatalf("symlink with re-applied child grant target: %v", err)
	}
}

// A link path inside a bound directory already carries the host's own
// entry. When it resolves exactly to the approved target the created link
// is redundant and must be dropped (bubblewrap cannot create it — it dies
// with "existing destination is ..."); any other shape fails closed.
func TestArgvSymlinkInsideBoundDirectoryDropsIdenticalHostEntry(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	realBin := filepath.Join(tree, "cabal", "3.18.2.0")
	if err := os.MkdirAll(realBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realBin, "cabal"), []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../cabal/3.18.2.0/cabal", filepath.Join(tree, "bin", "cabal")); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		ReadOnly: []string{tree},
		Symlinks: []Symlink{{Link: filepath.Join(tree, "bin", "cabal"), Target: filepath.Join(realBin, "cabal")}},
	})
	if err != nil {
		t.Fatalf("identical bound host entry must drop the redundant link: %v", err)
	}
	if findArgvIndex(argv, "--symlink") != -1 {
		t.Fatalf("redundant link must be omitted: %v", argv)
	}
}

func TestArgvSymlinkInsideBoundDirectoryFailsClosedOnMismatch(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	realBin := filepath.Join(tree, "cabal", "3.18.2.0")
	if err := os.MkdirAll(realBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realBin, "cabal"), []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../cabal/3.18.2.0/cabal", filepath.Join(tree, "bin", "cabal")); err != nil {
		t.Fatal(err)
	}
	if _, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		ReadOnly: []string{tree},
		Symlinks: []Symlink{{Link: filepath.Join(tree, "bin", "cabal"), Target: filepath.Join(tree, "cabal", "other")}},
	}); err == nil || !strings.Contains(err.Error(), "not the approved target") {
		t.Fatalf("mismatched bound host entry must fail closed, got %v", err)
	}
	// A missing host entry at the link path cannot host the link either.
	if _, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		ReadOnly: []string{tree},
		Symlinks: []Symlink{{Link: filepath.Join(tree, "bin", "ghost"), Target: filepath.Join(realBin, "cabal")}},
	}); err == nil || !strings.Contains(err.Error(), "does not resolve") {
		t.Fatalf("missing bound host entry must fail closed, got %v", err)
	}
}

// A link on a synthetic mask (tmpfs covers the path) is still created there:
// the mask replaces the bound content, so no collision exists.
func TestArgvSymlinkOnMaskedTreeIsKept(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(tree, "real", "tool")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:      t.TempDir(),
		ReadOnly: []string{tree},
		Tmpfs:    []string{filepath.Join(tree, "bin")},
		Symlinks: []Symlink{{Link: filepath.Join(tree, "bin", "tool"), Target: real}},
	})
	if err != nil {
		t.Fatalf("link on a mask must validate: %v", err)
	}
	idx := findArgvIndex(argv, "--symlink")
	if idx == -1 || argv[idx+2] != filepath.Join(tree, "bin", "tool") {
		t.Fatalf("masked link must be kept: %v", argv)
	}
}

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
	if strings.Contains(joined, "/lib32") {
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

func TestMountMasksSubmounts(t *testing.T) {
	binds := []bind{{"/h/work", "/h/work"}}
	tmpfs := map[string]bool{}
	hidden := map[string]bool{}
	got := mountMasks([]string{
		"/", "/proc", "/h/work", // bind root itself: no mask
		"/h/work/alias",    // recursive alias: masked
		"/h/work/mnt/deep", // nested mount: masked
		"/h/other",         // outside the bind: ignored
	}, binds, tmpfs, hidden)
	want := []string{"/h/work/alias", "/h/work/mnt/deep"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("mountMasks = %v, want %v", got, want)
	}
	// An explicit grant at or inside the mount point wins over the mask.
	got = mountMasks([]string{"/h/work/alias"}, append(binds, bind{"/h/work/alias/data", "/h/work/alias/data"}), tmpfs, hidden)
	if len(got) != 0 {
		t.Fatalf("explicit grant inside mount must suppress the mask: %v", got)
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

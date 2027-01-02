//go:build linux

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
)

func TestFSBoxLinuxBwrapContract(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	extra := mustMkdir(t, filepath.Join(base, "extra"))
	private := mustMkdir(t, filepath.Join(base, "private"))
	secret := filepath.Join(private, "secret.txt")
	if err := os.WriteFile(secret, []byte("private-sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "work.txt"), []byte("work-sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(work, "leak")); err != nil {
		t.Fatal(err)
	}
	args, err := sandboxArgv(shEcho("x"), work, []string{extra})
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "/usr/bin/bwrap" {
		t.Fatalf("wrapper = %q, want /usr/bin/bwrap", args[0])
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"--tmpfs\x00/",
		"--proc\x00/proc",
		"--dev\x00/dev",
		"--tmpfs\x00/dev/shm",
		"--unshare-pid",
		"--chdir\x00" + work,
		"--bind\x00" + work + "\x00" + work,
		"--bind\x00" + extra + "\x00" + extra,
		"--\x00",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("bwrap argv missing %q: %v", want, args)
		}
	}
	if strings.Contains(joined, "--ro-bind\x00/\x00/") {
		t.Fatalf("the host root is still bound read-only: %v", args)
	}
	if slices.Contains(args, "--unshare-net") {
		t.Fatalf("network was unshared: %v", args)
	}
	// Issue #1217: the sandbox /tmp is the default writable task-private
	// tmpfs, mounted before the child binds — not the old 0555 read-only
	// mount, and never an exact host /tmp bind that would shadow it.
	if !strings.Contains(joined, "--tmpfs\x00/tmp") {
		t.Fatalf("task-private /tmp tmpfs missing: %v", args)
	}
	if strings.Contains(joined, "--perms\x000555\x00--tmpfs\x00/tmp") {
		t.Fatalf("/tmp is still the read-only 0555 mount: %v", args)
	}
	if strings.Contains(joined, "--bind\x00/tmp\x00/tmp") || strings.Contains(joined, "--ro-bind\x00/tmp\x00/tmp") {
		t.Fatalf("an exact host /tmp bind shadows the task-private tmpfs: %v", args)
	}

	out, errOut, err := runFSBox(t, work, nil, shDevices(), "")
	if err != nil {
		t.Fatalf("device writes failed: out=%q stderr=%q err=%v", out, errOut, err)
	}

	shmPath := fmt.Sprintf("/dev/shm/fsbox-test-%d-%d", os.Getpid(), os.Getuid())
	out, errOut, err = runFSBox(t, work, nil, shShm(shmPath), "")
	if err != nil {
		t.Fatalf("/dev/shm write failed: out=%q stderr=%q err=%v", out, errOut, err)
	}

	// Issue #1217: a managed process that ignores TMPDIR and writes /tmp
	// directly lands in the task-private tmpfs; the write succeeds inside
	// its own launch and never reaches the host /tmp.
	tmpMarker := fmt.Sprintf("/tmp/fsbox-team-tmp-%d-%d", os.Getpid(), time.Now().UnixNano())
	out, errOut, err = runFSBox(t, work, nil, fsboxSh(`printf ok > "$1" && cat "$1"`, tmpMarker), "")
	if err != nil || out != "ok" {
		t.Fatalf("task-private /tmp write failed: out=%q stderr=%q err=%v", out, errOut, err)
	}
	if _, serr := os.Stat(tmpMarker); !os.IsNotExist(serr) {
		t.Fatalf("sandbox /tmp write reached the host /tmp: %v", serr)
	}

	out, errOut, err = runFSBox(t, work, nil, shRead(filepath.Join(work, "work.txt")), "")
	if err != nil || out != "work-sample" {
		t.Fatalf("worktree file unreadable: out=%q stderr=%q err=%v", out, errOut, err)
	}
	for _, p := range []string{secret, filepath.Join(work, "leak")} {
		out, errOut, err = runFSBox(t, work, nil, shRead(p), "")
		if err == nil || out != "" {
			t.Fatalf("private path %s readable: out=%q stderr=%q err=%v", p, out, errOut, err)
		}
	}
	// The unrelated directory is absent from the synthetic root listing,
	// and a child shell cannot read the private sample either.
	listing, errOut, err := runFSBox(t, work, nil, fsboxSh(`ls /`), "")
	if err != nil {
		t.Fatalf("root listing: out=%q stderr=%q err=%v", listing, errOut, err)
	}
	if strings.Contains(listing, "private") || strings.Contains(listing, base) {
		t.Fatalf("unrelated host directory visible in root listing: %q", listing)
	}
	child := fsboxSh(`/bin/sh -ec 'cat "$1"' fsbox "$1"`, secret)
	out, errOut, err = runFSBox(t, work, nil, child, "")
	if err == nil || out != "" {
		t.Fatalf("child process read private sample: out=%q stderr=%q err=%v", out, errOut, err)
	}
}

// TestBoxHomeAliasScope pins the writable home alias contract: the alias is
// added only for a managed home that is already an approved writable grant
// on a writable launch; a read-only role or an unapproved home keeps the
// host spellings and adds no sandbox path.
func TestBoxHomeAliasScope(t *testing.T) {
	requireFSBoxTool(t)
	root := t.TempDir()
	home := filepath.Join(root, "members", "m1", "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"UNRELATED=/elsewhere/state",
	}
	box := filepath.Join("/home", boxHomeName(filepath.Base(home)))

	// Unapproved home: not an approved writable grant, no alias, env intact.
	spec := fsbox.Spec{Dir: t.TempDir()}
	boxed := boxHomeAliasMust(t, env, &spec, false)
	if len(spec.Aliases) != 0 {
		t.Fatalf("unapproved home must not gain an alias: %v", spec.Aliases)
	}
	if !slices.Equal(boxed, env) {
		t.Fatalf("unapproved home env must be unchanged: %v", boxed)
	}

	// Read-only role: never pinned, even when the home is a writable grant.
	spec = fsbox.Spec{Dir: t.TempDir(), Writable: []string{home}}
	boxed = boxHomeAliasMust(t, env, &spec, true)
	if len(spec.Aliases) != 0 {
		t.Fatalf("read-only role must not gain an alias: %v", spec.Aliases)
	}
	if !slices.Equal(boxed, env) {
		t.Fatalf("read-only role env must be unchanged: %v", boxed)
	}

	// Approved writable home on a writable launch: the alias is a second
	// sandbox pathname of the same grant, and only managed values are
	// rewritten onto it.
	spec = fsbox.Spec{Dir: t.TempDir(), Writable: []string{home}}
	boxed = boxHomeAliasMust(t, env, &spec, false)
	if len(spec.Aliases) != 1 || spec.Aliases[0].Host != home || spec.Aliases[0].Box != box || !spec.Aliases[0].Writable {
		t.Fatalf("approved home alias wrong: %v", spec.Aliases)
	}
	want := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + box,
		"XDG_CONFIG_HOME=" + filepath.Join(box, ".config"),
		"UNRELATED=/elsewhere/state", // unrelated values keep host spellings
	}
	if !slices.Equal(boxed, want) {
		t.Fatalf("boxed env mismatch:\n got %v\nwant %v", boxed, want)
	}
}

func boxHomeAliasMust(t *testing.T, env []string, spec *fsbox.Spec, readOnlyDir bool) []string {
	t.Helper()
	boxed, err := boxHomeAlias(env, spec, readOnlyDir)
	if err != nil {
		t.Fatalf("boxHomeAlias: %v", err)
	}
	return boxed
}

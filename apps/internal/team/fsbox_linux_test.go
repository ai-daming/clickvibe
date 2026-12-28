//go:build linux

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	if !strings.Contains(joined, "--perms\x000555\x00--tmpfs\x00/tmp") {
		t.Fatalf("synthetic /tmp must stay read-only: %v", args)
	}
	if strings.Contains(joined, "--bind\x00/tmp\x00/tmp") {
		t.Fatalf("/tmp was granted writable: %v", args)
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

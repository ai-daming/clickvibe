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

func nestedSandboxDenied() bool { return false }

func TestFSBoxLinuxBwrapContract(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	extra := mustMkdir(t, filepath.Join(base, "extra"))
	args, err := sandboxArgv(shEcho("x"), work, []string{extra})
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "/usr/bin/bwrap" {
		t.Fatalf("wrapper = %q, want /usr/bin/bwrap", args[0])
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"--ro-bind\x00/\x00/",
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
	if slices.Contains(args, "--unshare-net") {
		t.Fatalf("network was unshared: %v", args)
	}
	if strings.Contains(joined, "--tmpfs\x00/tmp\x00") || strings.Contains(joined, "--bind\x00/tmp\x00/tmp") {
		t.Fatalf("/tmp was overridden: %v", args)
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

	// A host path outside the sandbox's own dirs must stay visible inside
	// bwrap and read-only there. Honor TMPDIR: /tmp can be a read-only mount
	// on a managed host, and os.TempDir() gives a writable host directory
	// with the same outside-work visibility.
	marker, err := os.CreateTemp(os.TempDir(), "fsbox-visible-*")
	if err != nil {
		t.Fatal(err)
	}
	markerPath := marker.Name()
	t.Cleanup(func() { os.Remove(markerPath) })
	if _, err := marker.WriteString("visible"); err != nil {
		t.Fatal(err)
	}
	if err := marker.Close(); err != nil {
		t.Fatal(err)
	}
	out, errOut, err = runFSBox(t, work, nil, shRead(markerPath), "")
	if err != nil || out != "visible" {
		t.Fatalf("host path outside work not readable: out=%q stderr=%q err=%v", out, errOut, err)
	}
	out, errOut, err = runFSBox(t, work, nil, shWriteDeny(markerPath), "")
	if err != nil {
		t.Fatalf("host path outside work writable: out=%q stderr=%q err=%v", out, errOut, err)
	}
}

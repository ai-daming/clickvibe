//go:build darwin

package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var nestedSandboxDenied = sync.OnceValue(func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// An otherwise permissive profile isolates failure to apply the sandbox
	// from failures caused by the Team profile or the command under test.
	out, err := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", "(version 1) (allow default)", "/usr/bin/true").CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == 71 && strings.TrimSpace(string(out)) == "sandbox-exec: sandbox_apply: Operation not permitted"
})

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
		want := []string{fsboxToolPath, "-D", "W0=" + realDir, "-p"}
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

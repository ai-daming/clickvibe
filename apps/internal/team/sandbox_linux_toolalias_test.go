//go:build linux

package team

// Issue #1017 hosted-runner follow-up regression: a host-installed prefix
// that matches a tool-root marker (the runner image's /usr/local Node
// layout) beside an aliasing tool tree (ghcup-style relative bin symlinks)
// must not kill the launch. The alias path inside a bound directory already
// carries the host's own symlink; the sandbox link is omitted and the boxed
// command still runs, instead of bubblewrap dying with
// "existing destination is ../cabal/3.18.2.0/cabal".

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTeamLinuxToolAliasInsideBoundToolRootRuns(t *testing.T) {
	root := t.TempDir()
	// A dedicated Node root at the shared prefix: bin/node, include/node,
	// lib/node_modules/npm — the marker shape the runner image presents at
	// /usr/local.
	mkdir := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(filepath.Join(root, "bin"))
	write := func(p, body string) {
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "bin", "node"), "#!/bin/sh\necho node-ok\n")
	mkdir(filepath.Join(root, "include", "node"))
	mkdir(filepath.Join(root, "lib", "node_modules", "npm"))
	write(filepath.Join(root, "lib", "node_modules", "npm", "package.json"), `{"name":"npm"}`)
	// The ghcup-style tree: relative bin alias symlink.
	realBin := filepath.Join(root, "ghcup", "cabal", "3.18.2.0")
	mkdir(realBin)
	write(filepath.Join(realBin, "cabal"), "#!/bin/sh\necho cabal-ok\n")
	ghcupBin := filepath.Join(root, "ghcup", "bin")
	mkdir(ghcupBin)
	if err := os.Symlink("../cabal/3.18.2.0/cabal", filepath.Join(ghcupBin, "cabal")); err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	home := t.TempDir()
	env := []string{
		"PATH=" + ghcupBin + ":" + filepath.Join(root, "bin") + ":/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + work,
	}
	boxed, _, boxedEnv, err := sandboxArgvCommandReadOnly(nil, []string{"cabal"}, work, []string{work, home}, env, false)
	if err != nil {
		t.Fatalf("sandbox argv: %v", err)
	}
	for i := 0; i+2 <= len(boxed)-1; i++ {
		if boxed[i] == "--symlink" && boxed[i+2] == filepath.Join(ghcupBin, "cabal") {
			t.Fatalf("sandbox link must not be created inside a bound tree: %v", boxed)
		}
	}
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Dir = work
	cmd.Env = boxedEnv
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "cabal-ok") {
		t.Fatalf("boxed cabal through the bound alias failed: %v\n%s", err, out)
	}
}

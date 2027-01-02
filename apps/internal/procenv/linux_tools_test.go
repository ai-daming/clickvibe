//go:build linux

package procenv

import (
	"os"
	"path/filepath"
	"testing"
)

// Issue #1017 hosted-runner follow-up: the GitHub runner image installs
// Node at /usr/local itself (bin/node, include/node, the hoisted npm
// package) and ghcup at /usr/local/.ghcup with relative bin symlinks. The
// marker checks verified /usr/local as a "Node root" and the outermost-first
// discovery bound the whole mixed prefix, exposing unrelated host tools in
// every sandbox and carrying the ghcup alias symlink that collided with the
// sandbox link (bubblewrap "existing destination is ../cabal/3.18.2.0/cabal").

func TestLinuxRefuseToolRootRejectsMixedPrefixes(t *testing.T) {
	for _, p := range []string{"/", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/usr/local"} {
		if !linuxRefuseToolRoot(p) {
			t.Fatalf("%s must be refused as a companion tool root", p)
		}
	}
	for _, p := range []string{"/usr/local/.ghcup", "/opt/tools", "/managed/tools"} {
		if linuxRefuseToolRoot(p) {
			t.Fatalf("%s must stay eligible as a dedicated tool root", p)
		}
	}
}

func TestLinuxToolMountsSkipsRefusedPrefixRoot(t *testing.T) {
	selected := "/usr/local/bin/node"
	fi, err := os.Stat(selected)
	if err != nil || !fi.Mode().IsRegular() {
		t.Skipf("host has no node prefix at /usr/local to model the runner image: %v", err)
	}
	toolMounts, err := LinuxToolMounts(selected, "", []string{"/usr/local/bin"}, nil, true)
	if err != nil {
		t.Fatalf("LinuxToolMounts: %v", err)
	}
	for _, m := range toolMounts.Mounts {
		if m.Box == "/usr/local" {
			t.Fatalf("mixed prefix /usr/local must never be bound as a tool root: %+v", toolMounts.Mounts)
		}
	}
}

func setupBoundRootFixture(t *testing.T) (root, ghcupBin, realCabal, aliasCabal string) {
	t.Helper()
	root = t.TempDir()
	ghcupBin = filepath.Join(root, "ghcup", "bin")
	realCabal = filepath.Join(root, "ghcup", "cabal", "3.18.2.0", "cabal")
	aliasCabal = filepath.Join(ghcupBin, "cabal")
	mkdirTest(t, filepath.Dir(realCabal))
	mkdirTest(t, ghcupBin)
	writeTestFile(t, realCabal, "#!/bin/sh\necho cabal-ok\n", 0o755)
	if err := os.Symlink("../cabal/3.18.2.0/cabal", aliasCabal); err != nil {
		t.Fatal(err)
	}
	return root, ghcupBin, realCabal, aliasCabal
}

// The dedicated root of the aliasing tool is bound as a directory, so the
// alias path inside it already carries the host's own relative symlink. The
// sandbox link must be omitted (the bind provides it) and the launch stays
// green instead of dying in bubblewrap with "existing destination is ...".
func TestLinuxToolMountsOmitsAliasLinkInsideBoundRoot(t *testing.T) {
	root, ghcupBin, _, aliasCabal := setupBoundRootFixture(t)
	tool, err := LinuxToolMounts(aliasCabal, "", []string{ghcupBin}, []string{filepath.Join(root, "ghcup")}, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts: %v", err)
	}
	for _, l := range tool.Links {
		if l.Link == aliasCabal {
			t.Fatalf("sandbox link %q must be omitted when the bound root already exposes the host alias: %+v", aliasCabal, tool.Links)
		}
	}
	if !hasMountBox(tool.Mounts, filepath.Join(root, "ghcup")) {
		t.Fatalf("dedicated ghcup root must stay bound: %+v", tool.Mounts)
	}
	if tool.Executable != aliasCabal {
		t.Fatalf("alias spelling must stay executable, got %q", tool.Executable)
	}
}

// A bound root whose alias symlink does not resolve back to the granted
// tool must fail closed instead of silently launching a different file.
func TestLinuxToolMountsFailsClosedWhenBoundAliasResolvesElsewhere(t *testing.T) {
	root, ghcupBin, _, aliasCabal := setupBoundRootFixture(t)
	outside := filepath.Join(root, "elsewhere", "cabal")
	mkdirTest(t, filepath.Dir(outside))
	writeTestFile(t, outside, "#!/bin/sh\n", 0o755)
	_ = os.Remove(aliasCabal)
	if err := os.Symlink(outside, aliasCabal); err != nil {
		t.Fatal(err)
	}
	if _, err := LinuxToolMounts(aliasCabal, "", []string{ghcupBin}, []string{filepath.Join(root, "ghcup")}, false); err == nil {
		t.Fatal("alias resolving outside the granted file must fail closed")
	}
}

func TestLinuxToolMountsDoesNotGrantExternalTargetsOfConfiguredDirectory(t *testing.T) {
	root, bin, _, alias := setupBoundRootFixture(t)
	outside := filepath.Join(root, "unrelated", "tool")
	mkdirTest(t, filepath.Dir(outside))
	writeTestFile(t, outside, "#!/bin/sh\n", 0o755)
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, alias); err != nil {
		t.Fatal(err)
	}
	tool, err := LinuxToolMounts("/bin/sh", "", []string{bin}, []string{bin}, false)
	if err != nil {
		t.Fatal(err)
	}
	if hasMountBox(tool.Mounts, outside) {
		t.Fatalf("unrelated alias target was mounted: %+v", tool.Mounts)
	}
	if !hasMountBox(tool.Mounts, bin) {
		t.Fatalf("explicit directory mount missing: %+v", tool.Mounts)
	}
}

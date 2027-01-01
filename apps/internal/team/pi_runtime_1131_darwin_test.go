//go:build darwin

package team

// Issue #1131: narrow macOS sandbox grant coverage for Pi plus the new
// default probe PATH's Homebrew node directory. A non-Brew launcher symlink
// (`~/.local/bin/pi` -> `<root>/bin/pi`) resolves to the managed Pi target,
// so piRuntimeReads finds the PATH-selected Homebrew node and grants exactly
// that node file, its Cellar keg lib, the version pointer and the pointed
// release — never the Homebrew prefix/bin/Cellar directory. An unmanaged Pi
// entry without the pointer/release layout still gets the entry file only;
// the new PATH does not widen its sandbox grants.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func grantReads1131(t *testing.T, boxed []string) (reads, writes []string) {
	t.Helper()
	for i, a := range boxed {
		if a != "-D" || i+1 >= len(boxed) {
			continue
		}
		key, val, ok := strings.Cut(boxed[i+1], "=")
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(key, "R"), strings.HasPrefix(key, "F"):
			reads = append(reads, val)
		case strings.HasPrefix(key, "W"):
			writes = append(writes, val)
		}
	}
	return reads, writes
}

func setupBrewNode1131(t *testing.T, base string) (brewRoot, brewBin, nodeTarget, kegLib string) {
	t.Helper()
	brewRoot = filepath.Join(base, "brew")
	brewBin = filepath.Join(brewRoot, "bin")
	keg := filepath.Join(brewRoot, "Cellar", "node", "26")
	nodeTarget = filepath.Join(keg, "bin", "node")
	kegLib = filepath.Join(keg, "lib")
	for _, dir := range []string{filepath.Dir(nodeTarget), kegLib, brewBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutableFile(t, nodeTarget)
	if err := os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(`{"runtime_dependencies":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nodeTarget, filepath.Join(brewBin, "node")); err != nil {
		t.Fatal(err)
	}
	return brewRoot, brewBin, nodeTarget, kegLib
}

func TestPiRuntimeReadsHomebrewNodeViaNonBrewSymlinkLauncher(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	base := realPath(t, t.TempDir())
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	brewRoot, brewBin, nodeTarget, kegLib := setupBrewNode1131(t, base)

	// Managed Pi layout under <base>/piruntime, launched through a
	// non-Brew ~/.local/bin/pi symlink.
	piRoot := filepath.Join(base, "piruntime")
	managed := filepath.Join(piRoot, "bin", "pi")
	if err := os.MkdirAll(filepath.Dir(managed), 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutableFile(t, managed)
	install := filepath.Join(piRoot, "install")
	release := filepath.Join(install, "releases", "1.2.3")
	if err := os.MkdirAll(release, 0o755); err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(install, "current-version")
	if err := os.WriteFile(pointer, []byte("1.2.3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	homeBin := filepath.Join(base, "home", ".local", "bin")
	if err := os.MkdirAll(homeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(homeBin, "pi")
	if err := os.Symlink(managed, launcher); err != nil {
		t.Fatal(err)
	}

	env := []string{"PATH=" + brewBin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin", "HOME=" + base}
	boxed, err := SandboxArgvReadLaunch([]string{launcher, "--version"}, work, []string{work}, env)
	if err != nil {
		t.Fatalf("SandboxArgvReadLaunch: %v", err)
	}
	if got := boxed[len(boxed)-2]; got != managed {
		t.Fatalf("exec program = %q, want the resolved managed entry %q", got, managed)
	}
	reads, writes := grantReads1131(t, boxed)
	for _, want := range []string{managed, pointer, release, nodeTarget, kegLib} {
		found := false
		for _, got := range reads {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("read grant %q missing from %v (boxed %v)", want, reads, boxed)
		}
	}
	for _, forbidden := range []string{
		brewRoot, brewBin, filepath.Join(brewRoot, "Cellar"), filepath.Dir(nodeTarget),
		piRoot, filepath.Join(piRoot, "bin"), install, homeBin, base,
	} {
		for _, got := range reads {
			if got == forbidden {
				t.Fatalf("broad read grant %q leaked into %v", forbidden, reads)
			}
		}
	}
	for _, want := range []string{managed, pointer, release, nodeTarget, kegLib} {
		for _, got := range writes {
			if got == want {
				t.Fatalf("read grant %q leaked into writable set %v", want, writes)
			}
		}
	}
}

func TestPiRuntimeReadsExternalPiKeepsEntryOnlyGrant(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	base := realPath(t, t.TempDir())
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	_, brewBin, nodeTarget, kegLib := setupBrewNode1131(t, base)

	// An unmanaged Pi entry: a plain regular executable outside any
	// pointer/release layout. Even with Homebrew node on PATH, the sandbox
	// grant derivation stays entry-file-only.
	extDir := filepath.Join(base, "external", "bin")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(extDir, "pi")
	writeExecutableFile(t, external)

	env := []string{"PATH=" + brewBin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin", "HOME=" + base}
	boxed, err := SandboxArgvReadLaunch([]string{external, "--version"}, work, []string{work}, env)
	if err != nil {
		t.Fatalf("SandboxArgvReadLaunch: %v", err)
	}
	if got := boxed[len(boxed)-2]; got != external {
		t.Fatalf("exec program = %q, want the entry file %q", got, external)
	}
	reads, _ := grantReads1131(t, boxed)
	if len(reads) != 1 || reads[0] != external {
		t.Fatalf("external Pi read grants = %v, want only the entry file %q", reads, external)
	}
	for _, forbidden := range []string{nodeTarget, kegLib, brewBin} {
		for _, got := range reads {
			if got == forbidden {
				t.Fatalf("external Pi gained Homebrew node grant %q: %v", forbidden, reads)
			}
		}
	}
}

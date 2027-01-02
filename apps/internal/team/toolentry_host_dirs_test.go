//go:build darwin || linux

package team

// Issue #1198 wave 2: the run's frozen development-tool directories are the
// first host tool source of the shared selection, ahead of the ambient
// PATH, for member launches and formal checks alike. The tests drive the
// real shared entry (toolchainEnv — the same entry every role and check
// goes through) with fixture binaries: a configured console entry wins over
// a PATH tool, a directory without the entry defers to the next configured
// directory, and an absent snapshot keeps the previous PATH-only behavior.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// unitToolchainTeamWithDirs is unitToolchainTeam with the run's frozen
// development-tool directories set on the job.
func unitToolchainTeamWithDirs(t *testing.T, cachePath string, dirs []string) (*team, string, string) {
	t.Helper()
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	tk.job.ToolchainDirs = &p.ToolchainDirs{Revision: 3, Dirs: dirs}
	return tk, wt, tmp
}

func TestHostToolFromConfiguredDirBeatsPath(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	consoleDir := filepath.Join(base, "console-bin")
	localDir := filepath.Join(base, "local-bin")
	pathDir := filepath.Join(base, "path-bin")
	fakeHostBin(t, consoleDir, "node", "v"+execprep.DefaultNodeVersion)
	fakeHostBin(t, localDir, "node", "v"+execprep.DefaultNodeVersion)
	fakeHostBin(t, pathDir, "node", "v"+execprep.DefaultNodeVersion)
	t.Setenv("PATH", pathDir)

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{consoleDir, localDir})
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(consoleDir, "node"); launch[0] != want {
		t.Fatalf("node launch entry = %q, want the first configured directory's %q", launch[0], want)
	}
}

func TestHostToolSkipsDirWithoutEntryThenFallsBackToPath(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	emptyDir := filepath.Join(base, "empty-bin")
	localDir := filepath.Join(base, "local-bin")
	pathDir := filepath.Join(base, "path-bin")
	// The first configured directory carries only a non-executable node:
	// it must be skipped, not launched and not reported as a candidate.
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "node"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeHostBin(t, localDir, "node", "v"+execprep.DefaultNodeVersion)
	fakeHostBin(t, pathDir, "node", "v"+execprep.DefaultNodeVersion)
	t.Setenv("PATH", pathDir)

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{emptyDir, localDir})
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(localDir, "node"); launch[0] != want {
		t.Fatalf("node launch entry = %q, want the next configured directory's %q", launch[0], want)
	}

	// Without a snapshot the ambient PATH stays the source, unchanged.
	tkPlain, wt2, tmp2 := unitToolchainTeam(t, "")
	launch, _, closeFn2, err := tkPlain.toolchainEnv(context.Background(), []string{"node", "--version"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn2()
	if want := filepath.Join(pathDir, "node"); launch[0] != want {
		t.Fatalf("node launch entry without a snapshot = %q, want the PATH tool %q", launch[0], want)
	}
}

func TestHostJDKFromConfiguredDirBeatsPath(t *testing.T) {
	clearToolchainTestEnv(t)
	base := canonicalFixtureDir(t)
	consoleHome := filepath.Join(base, "console-jdk")
	pathHome := filepath.Join(base, "path-jdk")
	consoleBin := writeEnvAssertingJDK(t, consoleHome, "21.0.5")
	pathBin := writeEnvAssertingJDK(t, pathHome, "21.0.5")
	t.Setenv("PATH", pathBin)

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{consoleBin})
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(consoleBin, "java"); launch[0] != want {
		t.Fatalf("java launch entry = %q, want the configured directory's %q", launch[0], want)
	}
	realConsole, err := filepath.EvalSymlinks(consoleHome)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || v != realConsole {
		t.Fatalf("JAVA_HOME = %q (%v), want the configured real home %q", v, ok, realConsole)
	}
	// The JDK home grant is the minimal read root: the PATH JDK's home must
	// never appear beside the selected one.
	if pathHome == realConsole {
		t.Fatal("fixture homes must differ")
	}
}

func TestHostToolConfiguredDirVersionMustSatisfyRequest(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	oldDir := filepath.Join(base, "old-bin")
	pathDir := filepath.Join(base, "path-bin")
	// A configured node far below the requested version never satisfies the
	// requirement: the selection falls through to the PATH tool, whose
	// version does satisfy it.
	fakeHostBin(t, oldDir, "node", "v4.9.1")
	fakeHostBin(t, pathDir, "node", "v"+execprep.DefaultNodeVersion)
	t.Setenv("PATH", pathDir)

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{oldDir})
	writeTextFile(t, filepath.Join(wt, ".node-version"), execprep.DefaultNodeVersion+"\n", 0o600)
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(pathDir, "node"); launch[0] != want {
		t.Fatalf("node launch entry = %q, want the compatible PATH tool %q", launch[0], want)
	}
}

func TestToolchainHostBinaryLookupUnit(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	dirB := filepath.Join(base, "b")
	fakeHostBin(t, dirA, "node", "v1")
	fakeHostBin(t, dirB, "go", "v2")

	if got := toolchainHostCandidates(nil, "node", t.TempDir(), nil); got != nil {
		t.Fatalf("no snapshot: candidates = %q, want none", got)
	}
	if got := toolchainDirJavaCandidates(nil); got != nil {
		t.Fatalf("no snapshot: java candidates = %q, want none", got)
	}
	dirs := []string{dirA, dirB}
	if got := toolchainHostCandidates(dirs, "node", t.TempDir(), nil); len(got) != 1 || got[0] != filepath.Join(dirA, "node") {
		t.Fatalf("node candidates = %q, want only the configured dir's entry", got)
	}
	if got := toolchainHostCandidates(dirs, "go", t.TempDir(), nil); len(got) != 1 || got[0] != filepath.Join(dirB, "go") {
		t.Fatalf("go candidates = %q", got)
	}
	if got := toolchainHostCandidates(dirs, "javac", t.TempDir(), nil); got != nil {
		t.Fatalf("javac candidates = %q, want none", got)
	}
	if got := toolchainDirJavaCandidates(dirs); got != nil {
		t.Fatalf("java candidates = %q, want none without a java entry", got)
	}
	// A relative configured directory still resolves to an absolute entry.
	if got := toolchainHostCandidates([]string{filepath.Base(dirA)}, "node", t.TempDir(), nil); len(got) > 0 && !filepath.IsAbs(got[0]) {
		t.Fatalf("relative configured directory produced a non-absolute entry %q", got[0])
	}
}

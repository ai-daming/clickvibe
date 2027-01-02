//go:build darwin || linux

package team

// Member startup trusted-directory tests. Since #1222 the member model
// session no longer discovers repository declarations or assembles managed
// tool families: startup exposes the run's frozen development-tool
// directories on the trusted PATH (#1220) — nothing more — while the
// formal-check boundary keeps its own declaration-driven selection over
// the same configured directories. The tests drive the real product
// startup (*toolSession).run and the real formal-check entry with locally
// controlled fixtures; real-host halves are gated behind
// CV_TOOLENTRY_REAL_HOST=1 like the other real provision fixtures.

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func publishStartupToolDirs(t *testing.T, tm *team, rev int64, dirs ...string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(tm.dir), ToolchainDirsFile)
	body, err := json.Marshal(p.ToolchainDirs{Revision: rev, Dirs: dirs})
	if err != nil {
		t.Fatal(err)
	}
	writeTextFile(t, path+".new", string(body), 0o644)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredNodeAtStartupAndFormalCheck(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_HOST") != "1" {
		t.Skip("requires the existing real-host test opt-in and a compatible Node")
	}
	real, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	real, err = filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(real, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("host node: %v\n%s", err, out)
	}
	version := strings.TrimSpace(string(out))
	tm, sink := cvSessionTeam(t, nil)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	roles := []string{"lead", "w1", "rev", "existing-custom", "new-custom"}
	tm.members["lead"] = &member{id: "lead", role: "lead"}
	tm.members["existing-custom"] = &member{id: "existing-custom", role: "custom"}
	base := t.TempDir()
	bad, _ := candidateNodeDir(t, base, "old", "v20.18.0")
	refused := filepath.Join(base, "refused")
	privateVersion := filepath.Join(base, "private-version")
	writeTextFile(t, privateVersion, version, 0o644)
	writeRealScript(t, filepath.Join(refused, "node"), "#!/bin/sh\nif [ -r "+privateVersion+" ]; then echo "+version+"; else echo private-runtime-denied >&2; exit 7; fi\n")
	candidateMakeDir(t, base, "old")
	next := filepath.Join(base, "updated")
	if err := os.Mkdir(next, 0o755); err != nil {
		t.Fatal(err)
	}
	copyStartupNode(t, real, filepath.Join(next, "node"))
	next = fsboxTestRealPath(t, next)
	memberWT, checkWT := t.TempDir(), t.TempDir()
	expression := "console.log('exec='+process.execPath+' version='+process.version); console.log('path-first='+process.env.PATH.split(require('path').delimiter)[0])"
	model := cvSessionModelCLI(t, "echo lookup=$(command -v node)\nnode -e \""+expression+"\"\necho node-exit=$?\nmake --version")
	memberRun := func(id, expected string, wantMake bool) {
		t.Helper()
		// A newly registered member uses the same start path as existing ones.
		if tm.members[id] == nil {
			tm.members[id] = &member{id: id, role: "custom"}
		}
		if err := cvSessionRun(t, tm, id, model, memberWT); err != nil {
			t.Fatalf("%s: %v; notes=%v", id, err, cvSessionNotes(sink))
		}
		report := cvSessionReport(t, tm, id)
		t.Logf("%s:\n%s", id, report)
		if expected == "" {
			if reportValue(report, "lookup") != "" || !strings.Contains(report, "node-exit=127\n") {
				t.Fatalf("cleared configuration still exposes node:\n%s", report)
			}
			return
		}
		lookup := reportValue(report, "lookup")
		resolved, err := filepath.EvalSymlinks(lookup)
		if err != nil || resolved != expected || (wantMake && !strings.Contains(report, "GNU Make 4.3")) {
			t.Fatalf("configured tool resolution: lookup=%q target=%q err=%v\n%s", lookup, resolved, err, report)
		}
		if !strings.Contains(report, "exec="+expected+" version="+version+"\n") || !strings.Contains(report, "node-exit=0\n") {
			t.Fatalf("actual Node executable, version or exit differs:\n%s", report)
		}
	}
	checkRun := func(expected string) {
		t.Helper()
		out, err := tm.runCheckEvidence(t.Context(), []string{"node", "-e", expression}, checkWT, nil, EvidenceIdent{}, checkEvidenceRun{})
		t.Logf("formal check: err=%v\n%s", err, out)
		if expected == "" {
			if err == nil || !strings.Contains(err.Error(), "node") {
				t.Fatalf("expected a pre-start Node diagnostic, got %v", err)
			}
			return
		}
		if err != nil || !strings.Contains(out, "exec="+expected+" version="+version) ||
			reportValue(out, "path-first") != filepath.Dir(expected) {
			t.Fatalf("formal check did not select and run %s: %v\n%s", expected, err, out)
		}
	}
	publishStartupToolDirs(t, tm, 1, refused)
	_, err = tm.runCheckEvidence(t.Context(), []string{"node", "--version"}, checkWT, nil, EvidenceIdent{}, checkEvidenceRun{})
	t.Logf("refused-only formal check: %v", err)
	if err == nil || !strings.Contains(err.Error(), "private-runtime-denied") {
		t.Fatalf("the boundary must refuse a runtime dependency outside the exact grant: %v", err)
	}
	publishStartupToolDirs(t, tm, 2, refused, bad, filepath.Dir(real))
	checkRun(real)
	for _, id := range roles {
		memberRun(id, real, true)
	}
	publishStartupToolDirs(t, tm, 3, next)
	checkRun(filepath.Join(next, "node"))
	memberRun("new-custom", filepath.Join(next, "node"), false)
	publishStartupToolDirs(t, tm, 4)
	checkRun("")
	memberRun("lead", "", false)
}

func copyStartupNode(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy real Node: %v, close: %v", err, closeErr)
	}
}

func TestConfiguredJDKPairAtFormalCheck(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_HOST") != "1" {
		t.Skip("requires the existing real-host test opt-in and a compatible JDK fixture")
	}
	tm, _ := cvSessionTeam(t, nil)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	t.Setenv("JAVA_HOME", "/usr")
	partial := filepath.Join(t.TempDir(), "partial", "bin")
	writeRealScript(t, filepath.Join(partial, "java"), "#!/bin/sh\necho 'openjdk version \"21.0.6\"'\n")
	root := t.TempDir()
	home := filepath.Join(root, "jdk")
	bin := filepath.Join(home, "bin")
	writeTextFile(t, filepath.Join(home, "lib", "modules"), "jdk-payload", 0o644)
	writeTextFile(t, filepath.Join(root, "neighbor"), "must stay private", 0o644)
	for name, version := range map[string]string{"java": "openjdk version \"21.0.5\"", "javac": "javac 21.0.5"} {
		writeRealScript(t, filepath.Join(bin, name), "#!/bin/sh\n"+
			"test -r \"$JAVA_HOME/lib/modules\" || exit 3\n"+
			"test ! -r \"$JAVA_HOME/../neighbor\" || exit 7\n"+
			"echo '"+version+"'\n")
	}
	linkDir := t.TempDir()
	if err := os.Symlink(filepath.Join(bin, "java"), filepath.Join(linkDir, "java")); err != nil {
		t.Fatal(err)
	}
	writeRealScript(t, filepath.Join(linkDir, "gradle"), "#!/bin/sh\njava -version >/dev/null || exit 5\necho 'Gradle fixture with selected JDK'\n")
	unpaired := filepath.Join(t.TempDir(), "unpaired", "bin")
	writeRealScript(t, filepath.Join(unpaired, "java"), "#!/bin/sh\necho 'openjdk version \"21.0.5\"'\n")
	if err := os.Symlink(filepath.Join(bin, "javac"), filepath.Join(unpaired, "javac")); err != nil {
		t.Fatal(err)
	}
	publishStartupToolDirs(t, tm, 1, unpaired)
	unpairedWork := t.TempDir()
	writeTextFile(t, filepath.Join(unpairedWork, ".java-version"), "21.0.5\n", 0o644)
	_, err := tm.runCheckEvidence(t.Context(), []string{"javac", "-version"}, unpairedWork, nil, EvidenceIdent{}, checkEvidenceRun{})
	t.Logf("formal check with cross-home javac: %v", err)
	if err == nil || !strings.Contains(err.Error(), "resolves outside the selected JDK bin directory") {
		t.Fatalf("formal check must reject a cross-home compiler before start: %v", err)
	}
	publishStartupToolDirs(t, tm, 2, unpaired, partial, linkDir)
	out, err := tm.runCheckEvidence(t.Context(), []string{"javac", "-version"}, t.TempDir(), nil, EvidenceIdent{}, checkEvidenceRun{})
	t.Logf("formal check JDK fixture: err=%v\n%s", err, out)
	if err != nil || !strings.Contains(out, "javac 21.0.5") {
		t.Fatalf("formal check did not run the same compiler: %v\n%s", err, out)
	}
	out, err = tm.runCheckEvidence(t.Context(), []string{"gradle", "--version"}, t.TempDir(), nil, EvidenceIdent{}, checkEvidenceRun{})
	t.Logf("formal check Gradle launcher fixture: err=%v\n%s", err, out)
	if err != nil || strings.TrimSpace(out) != "Gradle fixture with selected JDK" {
		t.Fatalf("formal check did not run configured Gradle with the JDK: %v\n%s", err, out)
	}

}

func TestConfiguredPnpmDeclarationRequiredAtFormalCheck(t *testing.T) {
	tm, _ := cvSessionTeam(t, nil)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	root := t.TempDir()
	nodeDir, _ := candidateNodeDir(t, root, "runtime", "v26.13.0")
	pnpmDir, _ := candidateNodeDir(t, root, "pnpm", "v20.18.0")
	writeRealScript(t, filepath.Join(pnpmDir, "pnpm"), "#!/bin/sh\n"+
		"test \"$(node --version)\" = v26.13.0 || exit 5\necho 10.34.10\n")
	publishStartupToolDirs(t, tm, 1, pnpmDir, nodeDir)
	checkWT := t.TempDir()
	// The formal-check boundary never silently satisfies pnpm from a
	// configured directory that merely happens to carry a launcher: an
	// undeclared pnpm command is refused. The exact diagnostic wording is
	// the checks wave's contract; here only the refusal itself is pinned
	// (#1222: a missing prerequisite is never a silent pass).
	if _, err := tm.runCheckEvidence(t.Context(), []string{"pnpm", "--version"}, checkWT, nil, EvidenceIdent{}, checkEvidenceRun{}); err == nil {
		t.Fatalf("managed pnpm checks must refuse an undeclared launcher")
	}
}

func TestConfiguredNodeDeclarationOwnsFormalCheckSelection(t *testing.T) {
	tm, _ := cvSessionTeam(t, nil)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	newer, _ := candidateNodeDir(t, base, "newer", "v26.13.1")
	pinned, _ := candidateNodeDir(t, base, "pinned", "v26.13.0")
	publishStartupToolDirs(t, tm, 1, newer, pinned)
	wt := t.TempDir()
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	argv := []string{"node", "--version"}
	requirement, requirementErr := checkEntryRequirement(t.Context(), wt, checkenvEntry(0, argv))
	out, err := tm.runCheckEvidence(t.Context(), argv, wt, nil, EvidenceIdent{}, checkEvidenceRun{
		Requirement: requirement, RequirementErr: requirementErr,
	})
	t.Logf("formal check with exact Node declaration: err=%v\n%s", err, out)
	if err != nil || strings.TrimSpace(out) != "v26.13.0" {
		t.Fatalf("formal check did not use the same declared Node: %v\n%s", err, out)
	}
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"engines":{"node":">=27"}}`, 0o644)
	requirement, requirementErr = checkEntryRequirement(t.Context(), wt, checkenvEntry(0, argv))
	if _, err := tm.runCheckEvidence(t.Context(), argv, wt, nil, EvidenceIdent{}, checkEvidenceRun{
		Requirement: requirement, RequirementErr: requirementErr,
	}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("the formal check must still reject the conflicting declaration: %v", err)
	}
}

//go:build darwin || linux

package team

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
	tm, sink := cv1164Team(t, "")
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
	model := cv1164ModelCLI(t, "echo lookup=$(command -v node)\nnode -e \""+expression+"\"\necho node-exit=$?\nmake --version")
	memberRun := func(id, expected string, wantMake bool) {
		t.Helper()
		// A newly registered member uses the same start path as existing ones.
		if tm.members[id] == nil {
			tm.members[id] = &member{id: id, role: "custom"}
		}
		if err := cv1164Run(t, tm, id, model, memberWT); err != nil {
			t.Fatalf("%s: %v; notes=%v", id, err, cv1164Notes(sink))
		}
		report := cv1164Report(t, tm, id)
		t.Logf("%s:\n%s", id, report)
		if expected == "" {
			if fieldValue(report, "lookup") != "" || !strings.Contains(report, "node-exit=127\n") {
				t.Fatalf("cleared configuration still exposes node:\n%s", report)
			}
			return
		}
		lookup := fieldValue(report, "lookup")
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
			fieldValue(out, "path-first") != filepath.Dir(expected) {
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

func TestConfiguredJDKStartupRejectsIncompletePairAndUsesHome(t *testing.T) {
	tm, sink := cv1164Team(t, "")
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
	model := cv1164ModelCLI(t, "echo home=$JAVA_HOME\necho java=$(command -v java)\njava -version && javac -version\necho pair-exit=$?\ngradle --version\necho gradle-exit=$?")
	if err := cv1164Run(t, tm, "w1", model, t.TempDir()); err != nil {
		t.Fatalf("member launch: %v; notes=%v", err, cv1164Notes(sink))
	}
	report := cv1164Report(t, tm, "w1")
	t.Logf("member JDK fixture:\n%s", report)
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	java, err := filepath.EvalSymlinks(fieldValue(report, "java"))
	if err != nil || fieldValue(report, "home") != realHome || java != filepath.Join(realHome, "bin", "java") ||
		!strings.Contains(report, "javac 21.0.5\npair-exit=0\nGradle fixture with selected JDK\ngradle-exit=0\n") {
		t.Fatalf("expected the complete JDK and its bounded read grant:\n%s\nnotes: %v", report, cv1164Notes(sink))
	}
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

func TestConfiguredPnpmAndNodeCompanionEntryAtBothBoundaries(t *testing.T) {
	tm, sink := cv1164Team(t, "")
	useRealSandboxProbe(t)
	shellDir := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(shellDir, "sh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shellDir)
	root := t.TempDir()
	nodeDir, node := candidateNodeDir(t, root, "runtime", "v26.13.0")
	pnpmDir, _ := candidateNodeDir(t, root, "pnpm", "v20.18.0")
	writeRealScript(t, filepath.Join(pnpmDir, "pnpm"), "#!/bin/sh\n"+
		"test \"$(node --version)\" = v26.13.0 || exit 5\necho 10.34.10\n")
	writeRealScript(t, filepath.Join(nodeDir, "npm"), "#!/bin/sh\n"+
		"test \"$(node --version)\" = v26.13.0 || exit 6\necho 11.8.0\n")
	publishStartupToolDirs(t, tm, 1, pnpmDir, nodeDir)
	model := cv1164ModelCLI(t, "echo node=$(command -v node)\npnpm --version\necho pnpm-exit=$?\nnpm --version\necho npm-exit=$?")
	memberWT, checkWT := t.TempDir(), t.TempDir()
	if err := cv1164Run(t, tm, "w1", model, memberWT); err != nil {
		t.Fatal(err)
	}
	undeclared := cv1164Report(t, tm, "w1")
	t.Logf("undeclared pnpm:\n%s\nnotes=%v", undeclared, cv1164Notes(sink))
	if !strings.Contains(undeclared, "pnpm-exit=0\n") || !strings.Contains(strings.Join(cv1164Notes(sink), "\n"), "packageManager") {
		t.Fatalf("the configured directory must remain on PATH while managed pnpm reports the missing declaration: %s", undeclared)
	}
	if _, err := tm.runCheckEvidence(t.Context(), []string{"pnpm", "--version"}, checkWT, nil, EvidenceIdent{}, checkEvidenceRun{}); err == nil || !strings.Contains(err.Error(), "packageManager") {
		t.Fatalf("managed pnpm checks must still require a declaration: %v", err)
	}
	for _, wt := range []string{memberWT, checkWT} {
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
	}
	if err := cv1164Run(t, tm, "rev", model, memberWT); err != nil {
		t.Fatal(err)
	}
	report := cv1164Report(t, tm, "rev")
	t.Logf("declared pnpm + npm companion:\n%s", report)
	lookup := fieldValue(report, "node")
	target, err := filepath.EvalSymlinks(lookup)
	if err != nil || target != fsboxTestRealPath(t, node) {
		t.Fatalf("Node lookup %q points to %q, want %q: %v", lookup, target, node, err)
	}
	if !strings.Contains(report, "10.34.10\npnpm-exit=0\n11.8.0\nnpm-exit=0\n") {
		t.Fatalf("member did not run launchers under the selected Node:\n%s", report)
	}
	for _, check := range []struct {
		argv []string
		want string
	}{
		{[]string{"pnpm", "--version"}, "10.34.10"},
		{[]string{"sh", "-c", "npm --version"}, "11.8.0"},
	} {
		out, err := tm.runCheckEvidence(t.Context(), check.argv, checkWT, nil, EvidenceIdent{}, checkEvidenceRun{})
		t.Logf("formal check %v: err=%v\n%s", check.argv, err, out)
		if err != nil || strings.TrimSpace(out) != check.want {
			t.Fatalf("check did not pair the launcher with the selected Node: %v\n%s", err, out)
		}
	}
}

func TestConfiguredNodeDeclarationStillOwnsSelection(t *testing.T) {
	tm, sink := cv1164Team(t, "")
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	newer, _ := candidateNodeDir(t, base, "newer", "v26.13.1")
	pinned, expected := candidateNodeDir(t, base, "pinned", "v26.13.0")
	_, _ = candidateMakeDir(t, base, "newer")
	publishStartupToolDirs(t, tm, 1, newer, pinned)
	model := cv1164ModelCLI(t, "echo node=$(command -v node)\nnode --version\necho exit=$?\nmake --version")
	wt := t.TempDir()
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	if err := cv1164Run(t, tm, "w1", model, wt); err != nil {
		t.Fatal(err)
	}
	report := cv1164Report(t, tm, "w1")
	t.Logf("exact Node declaration:\n%s", report)
	target, err := filepath.EvalSymlinks(fieldValue(report, "node"))
	if err != nil || target != fsboxTestRealPath(t, expected) || !strings.Contains(report, "v26.13.0\nexit=0\n") {
		t.Fatalf("member did not use the declared Node %s:\n%s", expected, report)
	}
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
	if err := cv1164Run(t, tm, "rev", model, wt); err != nil {
		t.Fatal(err)
	}
	report = cv1164Report(t, tm, "rev")
	t.Logf("Node declaration conflict:\n%s", report)
	if !strings.Contains(report, "v26.13.1\nexit=0\nGNU Make 4.3") ||
		!strings.Contains(strings.Join(cv1164Notes(sink), "\n"), "conflicting declared constraints") {
		t.Fatalf("the configured PATH must stay usable while managed assembly diagnoses the conflict:\n%s\nnotes=%v", report, cv1164Notes(sink))
	}
	requirement, requirementErr = checkEntryRequirement(t.Context(), wt, checkenvEntry(0, argv))
	if _, err := tm.runCheckEvidence(t.Context(), argv, wt, nil, EvidenceIdent{}, checkEvidenceRun{
		Requirement: requirement, RequirementErr: requirementErr,
	}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("the formal check must still reject the conflicting declaration: %v", err)
	}
}

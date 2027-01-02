//go:build darwin || linux

package team

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProjectDeclaredGoCheck(t *testing.T) {
	tk, wt, _ := unitToolchainTeamWithDirs(t, "", []string{filepath.Join(runtime.GOROOT(), "bin")})
	tk.sink = &memSink{}
	writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.com/projectcheck\n\ngo 1.24.0\n", 0o600)
	writeTextFile(t, filepath.Join(wt, "answer_test.go"), `package projectcheck

import "testing"

func TestAnswer(t *testing.T) {
	if 6*7 != 42 {
		t.Fatal("unexpected answer")
	}
}
`, 0o600)
	tk.job.Project = protocol.Project{Checks: [][]string{{"go", "test", "./..."}}}
	if err := tk.checks(t.Context(), wt, "review"); err != nil {
		t.Fatal(err)
	}
}

func TestProjectDeclaredNPMSetupAndCheck(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("real Node check requires npm on the host PATH")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("real Node check requires node on the host PATH")
	}
	// Keep the selected runtime visible without sending unrelated host
	// paths through Node's child-process lookup inside the sandbox.
	t.Setenv("PATH", strings.Join([]string{filepath.Dir(node), filepath.Dir(npm), "/usr/bin", "/bin"}, string(filepath.ListSeparator)))
	tk, wt, _ := unitToolchainTeam(t, "")
	tk.sink = &memSink{}
	writeTextFile(t, filepath.Join(wt, "package.json"), `{
  "name": "project-check",
  "version": "1.0.0",
  "dependencies": { "local-check": "file:./local-check" },
  "scripts": { "test": "node check.cjs" }
}`, 0o600)
	writeTextFile(t, filepath.Join(wt, "package-lock.json"), `{
  "name": "project-check",
  "version": "1.0.0",
  "lockfileVersion": 3,
  "packages": {
    "": { "name": "project-check", "version": "1.0.0", "dependencies": { "local-check": "file:./local-check" } },
    "local-check": { "version": "1.0.0" },
    "node_modules/local-check": { "resolved": "local-check", "link": true }
  }
}`, 0o600)
	writeTextFile(t, filepath.Join(wt, "local-check", "package.json"), `{"name":"local-check","version":"1.0.0"}`, 0o600)
	writeTextFile(t, filepath.Join(wt, "local-check", "index.js"), "module.exports = 42\n", 0o600)
	writeTextFile(t, filepath.Join(wt, "check.cjs"), "if (require('local-check') !== 42) process.exit(1);\n", 0o600)
	tk.job.Project = protocol.Project{Checks: [][]string{{"npm", "ci", "--offline", "--no-audit", "--no-fund"}, {"npm", "test"}}}
	if err := tk.checks(t.Context(), wt, "review"); err != nil {
		t.Fatal(err)
	}
}

func TestProjectMissingToolNamesConfiguration(t *testing.T) {
	tk, wt, _ := unitToolchainTeam(t, "")
	tk.sink = &memSink{}
	const cmd = "clickvibe-fixture-tool-not-installed"
	tk.job.Project = protocol.Project{Checks: [][]string{{cmd}}}
	err := tk.checks(t.Context(), wt, "review")
	if err == nil {
		t.Fatal("missing tool passed the project check")
	}
	for _, want := range []string{cmd, "projects[].checks[0]", "toolchain_paths"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in diagnostic %q", want, err)
		}
	}
	if strings.Contains(err.Error(), wt) {
		t.Errorf("diagnostic exposed the workspace path: %q", err)
	}
}

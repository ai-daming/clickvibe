package procenv

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestPreparePointsHomeTempAndXDGInsideManagedRoot(t *testing.T) {
	root := t.TempDir()
	env, err := Prepare(filepath.Join(root, "home"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := envMap(env)
	xdg := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"USERPROFILE":     filepath.Join(root, "home"),
		"TMPDIR":          filepath.Join(root, "tmp"),
		"TEMP":            filepath.Join(root, "tmp"),
		"TMP":             filepath.Join(root, "tmp"),
		"XDG_CONFIG_HOME": filepath.Join(root, "home", ".config"),
		"XDG_CACHE_HOME":  filepath.Join(root, "home", ".cache"),
		"XDG_STATE_HOME":  filepath.Join(root, "home", ".local", "state"),
		"XDG_DATA_HOME":   filepath.Join(root, "home", ".local", "share"),
	}
	for k, want := range xdg {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	// Existing directories are kept, not recreated or emptied.
	if _, err := os.Stat(filepath.Join(root, "home")); err != nil {
		t.Fatalf("managed home missing: %v", err)
	}
}

func TestPrepareRejectsRelativePaths(t *testing.T) {
	if _, err := Prepare("relhome", "/abs/tmp"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("Prepare relative home: err = %v, want absolute-path error", err)
	}
	if _, err := Prepare("/abs/home", "reltmp"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("Prepare relative tmp: err = %v, want absolute-path error", err)
	}
}

func TestPrepareCreateFailureNamesEntry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Prepare(filepath.Join(file, "home"), filepath.Join(t.TempDir(), "tmp"))
	if err == nil || !strings.Contains(err.Error(), "HOME") || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("Prepare under a file: err = %v, want entry-naming cause", err)
	}
}

func TestControlledPathDropsRelativeAndCurrentDirectory(t *testing.T) {
	cwd, _ := os.Getwd()
	host := []string{
		"/usr/local/bin",
		"relative/bin",
		"", // empty entry: relative to cwd, rejected
		".",
		cwd,
		"/usr/bin:/opt/homebrew/bin", // a full PATH string, not a directory
		"/usr/bin",
		"/usr/local/bin", // duplicate
	}
	got := ControlledPath(cwd, []string{"/managed/tools"}, host)
	want := []string{"/managed/tools", "/usr/local/bin", "/usr/bin"}
	if runtime.GOOS == "windows" {
		want = []string{"/managed/tools", "/usr/local/bin"}
	}
	if len(got) != len(want) {
		t.Fatalf("ControlledPath = %v, want %v", got, want)
	}
	for i := range want {
		if runtime.GOOS == "windows" {
			if !strings.EqualFold(got[i], want[i]) {
				t.Fatalf("ControlledPath = %v, want %v", got, want)
			}
			continue
		}
		if got[i] != want[i] {
			t.Fatalf("ControlledPath = %v, want %v", got, want)
		}
	}
}

func TestBaseEnvAllowlist(t *testing.T) {
	host := []string{
		"PATH=/host/bin",
		"HOME=/private/home",
		"LANG=en_US.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=/evil/askpass",
		"CV_SERVER_TOKEN=sekret",
		"BASH_ENV=/evil/rc",
		"NODE_OPTIONS=--require /evil.js",
		"IFS=/evil",
		"MY_API_KEY=abc",
		"=novalue",
	}
	path := []string{"/controlled/bin"}
	env := BaseEnv(host, path)
	got := envMap(env)
	for _, keep := range []string{"LANG", "GIT_TERMINAL_PROMPT"} {
		if _, ok := got[keep]; !ok {
			t.Errorf("%s dropped from base environment", keep)
		}
	}
	for _, drop := range []string{"GIT_ASKPASS", "CV_SERVER_TOKEN", "BASH_ENV", "NODE_OPTIONS", "IFS", "MY_API_KEY"} {
		if _, ok := got[drop]; ok {
			t.Errorf("%s survived the allowlisted base environment", drop)
		}
	}
	want := "/controlled/bin"
	if got["PATH"] != want {
		t.Errorf("PATH = %q, want %q", got["PATH"], want)
	}
}

func TestExecutableLookup(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "procenv-lookup-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	script := filepath.Join(bin, name)
	body := "#!/bin/sh\necho ok\n"
	if runtime.GOOS == "windows" {
		body = "@echo ok\r\n"
	}
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ExecutableLookup(name, []string{bin})
	if err != nil || got != script {
		t.Fatalf("ExecutableLookup(%s) = %q, %v; want %q, nil", name, got, err, script)
	}
	if _, err := ExecutableLookup(name, []string{"/procenv/no-such-dir"}); err == nil || !strings.Contains(err.Error(), "controlled PATH") {
		t.Fatalf("ExecutableLookup missing tool: err = %v, want controlled-PATH failure", err)
	}
	if _, err := ExecutableLookup("./local/tool", []string{bin}); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Fatalf("ExecutableLookup relative name: err = %v, want refusal", err)
	}
	abs := filepath.Join(root, "abs-cli")
	if err := os.WriteFile(abs, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = ExecutableLookup(abs, nil)
	if err != nil || got != abs {
		t.Fatalf("ExecutableLookup absolute = %q, %v; want %q, nil", got, err, abs)
	}
	// A configured absolute CLI that is not executable fails with its cause.
	plain := filepath.Join(root, "plain")
	if err := os.WriteFile(plain, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if _, err := ExecutableLookup(plain, nil); err == nil || !strings.Contains(err.Error(), "not executable") {
			t.Fatalf("ExecutableLookup non-executable: err = %v, want not-executable cause", err)
		}
	}
	// A non-executable file in a PATH directory is not found.
	notExe := filepath.Join(bin, "shadow")
	if err := os.WriteFile(notExe, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if _, err := ExecutableLookup("shadow", []string{bin}); err == nil {
			t.Fatalf("ExecutableLookup found non-executable shadow entry")
		}
	}
}

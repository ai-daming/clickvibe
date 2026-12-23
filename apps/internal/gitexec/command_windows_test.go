//go:build windows

package gitexec

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCommandEnvFiltersCaseInsensitively verifies that on Windows the
// environment filter matches variable names case-insensitively, so
// mixed-case ambient names like gIt_DiR and Lc_All are stripped exactly
// like their canonical spellings, and the isolated defaults are present
// exactly once each under their canonical spellings with their required
// values.
func TestCommandEnvFiltersCaseInsensitively(t *testing.T) {
	wrongRepo := filepath.Join(t.TempDir(), "wrong-repo")
	t.Setenv("gIt_DiR", wrongRepo)
	t.Setenv("Lc_All", "C.UTF-8")

	dir := initOfflineRepo(t)

	cmd := Command(context.Background(), "config", "--get", "does.not.exist")
	cmd.Dir = dir

	want := map[string]string{
		"GIT_NO_REPLACE_OBJECTS": "1",
		"GIT_NO_LAZY_FETCH":      "1",
		"GIT_TERMINAL_PROMPT":    "0",
		"GIT_CONFIG_NOSYSTEM":    "1",
		"GIT_CONFIG_GLOBAL":      os.DevNull,
		"LC_ALL":                 "C",
	}
	seen := map[string]int{}
	for _, kv := range cmd.Env {
		name, value, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if _, ok := want[upper]; !ok {
			if strings.HasPrefix(upper, "GIT_") || upper == "LC_ALL" {
				t.Fatalf("extra isolated or ambient entry %q leaked into child env", kv)
			}
			// Non-Git ambient variables are allowed through.
			continue
		}
		seen[upper]++
		if name != upper {
			t.Fatalf("case-variant name %q leaked into child env", kv)
		}
		if value != want[upper] {
			t.Fatalf("%s = %q, want %q", name, value, want[upper])
		}
	}
	for name, count := range seen {
		if count != 1 {
			t.Fatalf("%s appears %d times in child env, want exactly once", name, count)
		}
		delete(want, name)
	}
	for name := range want {
		t.Fatalf("isolated default %s missing from child env", name)
	}

	// Running the child must not be redirected by the leaked gIt_DiR:
	// the key stays missing and Git exits 1 against the repo at Dir.
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("git config --get: %v\n%s", err, out.String())
	}
	if ee.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1 (output %q)", ee.ExitCode(), out.String())
	}
	if strings.Contains(out.String(), "wrong-repo") {
		t.Fatalf("ambient gIt_DiR redirected the child: %s", out.String())
	}
}

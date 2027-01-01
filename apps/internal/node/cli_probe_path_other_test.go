//go:build !darwin

package node

// Issue #1131: outside macOS the probe PATH keeps the literal pre-#1131
// expression unchanged — the executable's directory, the deduped declared
// toolchain directories, then /usr/bin:/bin. No default Homebrew directory
// and no platform-specific behavior change outside darwin. These fixture
// tests run on Linux and Windows; the darwin-only default directories and
// default-path probe cases are covered by cli_probe_path_darwin_test.go.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envPATH(t *testing.T, env []string) string {
	t.Helper()
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PATH" {
			return v
		}
	}
	t.Fatal("probe env carries no PATH")
	return ""
}

func TestProbeEnvWithDirsNonDarwinDefaults(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "bin", "pi")
	got := envPATH(t, probeEnvWithDirs(t.TempDir(), exe, nil))
	// Literal pre-#1131 expression: with no toolchain paths the joined
	// toolchain segment is empty, so the output retains that exact shape.
	want := filepath.Dir(exe) + string(os.PathListSeparator) + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	if got != want {
		t.Fatalf("non-darwin default probe PATH = %q, want the literal pre-#1131 %q", got, want)
	}
}

func TestProbeEnvWithDirsNonDarwinDedupesToolchainPaths(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "tools", "pi")
	extra := filepath.Join(dir, "jdk", "bin")
	extra2 := filepath.Join(dir, "go", "bin")
	got := envPATH(t, probeEnvWithDirs(t.TempDir(), exe, []string{extra, extra, extra2}))
	want := strings.Join([]string{
		filepath.Dir(exe), extra, extra2,
		"/usr/bin", "/bin",
	}, string(os.PathListSeparator))
	if got != want {
		t.Fatalf("non-darwin toolchain probe PATH = %q, want %q", got, want)
	}
}

func TestDefaultProbePathDirsEmptyOutsideDarwin(t *testing.T) {
	if dirs := defaultProbePathDirs(); len(dirs) != 0 {
		t.Fatalf("non-darwin defaultProbePathDirs = %v, want empty", dirs)
	}
}

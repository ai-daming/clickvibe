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

// initOfflineRepo creates a fully offline bare Git repository under a
// t.TempDir() subdirectory whose path contains Chinese characters and
// spaces, proving Command handles such Dir values on every platform.
// It keeps the Command-provided environment untouched; no local user
// identity is configured, because GIT_DIR-style pollution would write
// into the wrong repository.
func initOfflineRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "仓库 路径", "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cmd := Command(context.Background(), "init", "-q", "--bare",
		"--template=", "--object-format=sha1", dir)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

// TestBinaryBlobRoundTrip pipes binary content containing NUL, CR, LF and
// 0xff bytes through git hash-object -w --stdin and reads it back with
// git cat-file, comparing the exact bytes.
func TestBinaryBlobRoundTrip(t *testing.T) {
	dir := initOfflineRepo(t)
	content := []byte("前置\x00mid\xffCR\rLF\n\xff尾\x00")

	hashCmd := Command(context.Background(), "hash-object", "-w", "--stdin")
	hashCmd.Dir = dir
	hashCmd.Stdin = bytes.NewReader(content)
	var hashOut bytes.Buffer
	hashCmd.Stdout = &hashOut
	hashCmd.Stderr = &hashOut
	if err := hashCmd.Run(); err != nil {
		t.Fatalf("hash-object: %v\n%s", err, hashOut.String())
	}
	hash := strings.TrimSpace(hashOut.String())
	if len(hash) != 40 {
		t.Fatalf("unexpected hash output %q", hash)
	}

	catCmd := Command(context.Background(), "cat-file", "blob", hash)
	catCmd.Dir = dir
	var blob bytes.Buffer
	catCmd.Stdout = &blob
	catCmd.Stderr = &blob
	if err := catCmd.Run(); err != nil {
		t.Fatalf("cat-file: %v\n%s", err, blob.String())
	}
	if !bytes.Equal(blob.Bytes(), content) {
		t.Fatalf("round trip mismatch: got %q want %q", blob.Bytes(), content)
	}
}

// TestCommandEnvIsolation verifies that Command strips ambient GIT_*
// variables (a fake GIT_CONFIG_GLOBAL, GIT_TERMINAL_PROMPT=1 and a
// stale GIT_CONFIG_COUNT must not leak into the child), keeps the
// non-interactive and isolated defaults, and still lets callers append
// narrowly scoped config via GIT_CONFIG_COUNT / GIT_CONFIG_KEY_0 /
// GIT_CONFIG_VALUE_0. A missing key keeps Git's exit code 1.
func TestCommandEnvIsolation(t *testing.T) {
	fakeGlobal := filepath.Join(t.TempDir(), "fake-global-config")
	if err := os.WriteFile(fakeGlobal, []byte("[clickvibe]\n\tmarker = leaked\n"), 0o644); err != nil {
		t.Fatalf("write fake global config: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", fakeGlobal)
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GIT_CONFIG_COUNT", "9")

	dir := initOfflineRepo(t)

	// Inspect the environment Command builds without running a child.
	cmd := Command(context.Background(), "config", "--get", "does.not.exist")
	cmd.Dir = dir
	envMap := map[string]string{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["GIT_CONFIG_GLOBAL"] == fakeGlobal {
		t.Fatalf("ambient GIT_CONFIG_GLOBAL leaked into child env")
	}
	if envMap["GIT_CONFIG_GLOBAL"] == "" {
		t.Fatalf("isolated GIT_CONFIG_GLOBAL default missing")
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q, want 0 (non-interactive preserved)", envMap["GIT_TERMINAL_PROMPT"])
	}
	if envMap["GIT_CONFIG_COUNT"] == "9" {
		t.Fatalf("ambient GIT_CONFIG_COUNT leaked into child env")
	}

	gitConfig := func(extra ...string) (string, int) {
		t.Helper()
		c := Command(context.Background(), "config", "--get", "clickvibe.marker")
		c.Dir = dir
		c.Env = append(c.Env, extra...)
		var out bytes.Buffer
		c.Stdout = &out
		c.Stderr = &out
		err := c.Run()
		code := 0
		if err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("git config --get: %v\n%s", err, out.String())
			}
			code = ee.ExitCode()
		}
		return out.String(), code
	}

	// Without caller config: the fake global config is not read and the
	// key is missing, so Git exits 1.
	out, code := gitConfig()
	if strings.Contains(out, "leaked") {
		t.Fatalf("fake global config leaked into child: %s", out)
	}
	if code != 1 {
		t.Fatalf("missing key exit code = %d, want 1 (output %q)", code, out)
	}

	// Caller appends narrowly scoped config; it must take effect while
	// the missing-key exit code stays 1 when the config is absent.
	out, code = gitConfig(
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=clickvibe.marker",
		"GIT_CONFIG_VALUE_0=from-caller",
	)
	if code != 0 {
		t.Fatalf("caller config exit code = %d, want 0 (output %q)", code, out)
	}
	if strings.TrimSpace(out) != "from-caller" {
		t.Fatalf("caller config not applied, got %q", out)
	}
}

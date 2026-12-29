//go:build windows

package intake

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

func TestWindowsIntakeCLIState(t *testing.T) {
	// Windows command recognition: supported CLI suffixes and case
	// differences resolve to the canonical native CLI names.
	for _, c := range []struct{ in, want string }{
		{"pi", "pi"},
		{"pi.exe", "pi"},
		{"PI.EXE", "pi"},
		{"codex.exe", "codex"},
		{"CODEX.EXE", "codex"},
		{"claude.cmd", "claude"},
		{"Claude.CMD", "claude"},
	} {
		if got := nativeCLIForArgv([]string{c.in}); got != c.want {
			t.Errorf("nativeCLIForArgv(%q) = %q, want %q", c.in, got, c.want)
		}
		if got := nativeCLIFor([]string{c.in}); got != c.want {
			t.Errorf("nativeCLIFor(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// The private state root is isolated before any CLI entry runs: no test
	// step may touch the host configuration before PI_CODING_AGENT_DIR points
	// here.
	src := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", src)
	// The argv[0] handed to the private CLI entry is not rewritten; the
	// caller's spelling reaches exec untouched.
	argv, _ := sanitizeSessionlessArgs([]string{"PI.EXE", "--no-session", "-p", "hi"})
	if strings.Join(argv, " ") != "PI.EXE -p hi" {
		t.Errorf("sanitizeSessionlessArgs out = %v, want [PI.EXE -p hi]", argv)
	}

	// Legacy persistence-disable flags are stripped before exec; explicit
	// false values and arguments after `--` stay untouched.
	out, removed := sanitizeSessionlessArgs([]string{"pi", "--no-session", "-p", "hello"})
	if len(removed) != 1 || removed[0] != "--no-session" {
		t.Errorf("sanitizeSessionlessArgs removed = %v, want [--no-session]", removed)
	}
	if strings.Join(out, " ") != "pi -p hello" {
		t.Errorf("sanitizeSessionlessArgs out = %v, want [pi -p hello]", out)
	}
	out, removed = sanitizeSessionlessArgs([]string{"pi", "--", "--no-session"})
	if len(removed) != 0 || strings.Join(out, " ") != "pi -- --no-session" {
		t.Errorf("sanitizeSessionlessArgs after -- = %v, removed %v", out, removed)
	}
	out, removed = sanitizeSessionlessArgs([]string{"pi", "--no-session=false"})
	if len(removed) != 0 || strings.Join(out, " ") != "pi --no-session=false" {
		t.Errorf("sanitizeSessionlessArgs explicit false = %v, removed %v", out, removed)
	}

	// Mixed-case cv_ credentials must not pass through to the CLI: Windows
	// environment variable names are case-insensitive.
	for _, kv := range []string{"cv_server_token=x", "CV_intake_TOKEN=y", "Cv_Admin_Password=z"} {
		if !credential(kv) {
			t.Errorf("credential(%q) = false, mixed-case cv_ credential must be filtered", kv)
		}
	}
	t.Setenv("cv_server_token", "leak")
	envEntries, _, err := modelEnv(t.TempDir())
	if err != nil {
		t.Fatalf("modelEnv: %v", err)
	}
	for _, kv := range envEntries {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, "cv_server_token") {
			t.Errorf("modelEnv passed through %s", name)
		}
	}

	// Private CLI state: only the pi allowlist is carried over as
	// independent copies; files outside the allowlist stay behind.
	settings := `{"theme":"test"}`
	if err := os.WriteFile(filepath.Join(src, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "skills", "greet.md"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "secret.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	key, state, err := intakePrivateCLI(parent, argv)
	if err != nil {
		t.Fatalf("intakePrivateCLI: %v", err)
	}
	if key != "PI_CODING_AGENT_DIR" || state == "" {
		t.Fatalf("intakePrivateCLI = (%q, %q)", key, state)
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || string(data) != settings {
		t.Errorf("state settings.json = %q, err %v; want %q", data, err, settings)
	}
	data, err = os.ReadFile(filepath.Join(state, "skills", "greet.md"))
	if err != nil || string(data) != "hello" {
		t.Errorf("state skills/greet.md = %q, err %v; want copied content", data, err)
	}
	// Independent copies, not links back into the host configuration.
	for _, rel := range []string{"settings.json", "skills"} {
		fi, err := os.Lstat(filepath.Join(state, rel))
		if err != nil {
			t.Fatalf("lstat %s: %v", rel, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s is a symlink, want an independent copy", rel)
		}
	}
	// Writing the state copy must not touch the host configuration.
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"theme":"changed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(src, "settings.json"))
	if err != nil || string(data) != settings {
		t.Errorf("host settings.json = %q, err %v; state copy is not independent", data, err)
	}
	// Nothing outside the allowlist may be copied.
	if _, err := os.Stat(filepath.Join(state, "secret.txt")); !os.IsNotExist(err) {
		t.Errorf("allowlist-external secret.txt copied: err %v", err)
	}
}

func TestWindowsModelMarkerHandoff(t *testing.T) {
	root := t.TempDir()
	lock, dir, err := tw.Create(root, modelTempPrefix)
	if err != nil {
		t.Fatalf("tempwrite.Create: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The child blocks on stdin; cwd stays outside the marked directory so
	// the marker lock is only held through the inherited handle.
	cmd := exec.CommandContext(ctx, os.Getenv("SystemRoot")+`\System32\cmd.exe`, "/d", "/q", "/c", "set /p x=")
	if cmd.Err != nil {
		t.Fatalf("exec.CommandContext: %v", cmd.Err)
	}
	cmd.Dir = os.Getenv("SystemRoot")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := startModel(cmd, lock); err != nil {
		t.Fatalf("startModel: %v", err)
	}
	// Whatever happens below, the started child must not outlive the test.
	childRunning := true
	defer func() {
		stdin.Close()
		if childRunning {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()

	// The child now holds the marker; the parent closing the original lock
	// must not make a live run look abandoned.
	if err := lock.Close(); err != nil {
		t.Fatalf("parent lock close: %v", err)
	}
	reclaimModelTemp(root, time.Now().Add(26*time.Hour), func(string) {})
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("marked directory reclaimed while the child holds the lock: %v", err)
	}

	// Release the child and wait; nothing may leak past the bounded context.
	if _, err := io.WriteString(stdin, "go\n"); err != nil {
		t.Fatalf("stdin write: %v", err)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait: %v", err)
	}
	childRunning = false

	// After the CLI exits the marked directory must be reclaimable.
	reclaimModelTemp(root, time.Now().Add(26*time.Hour), func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("marked directory not reclaimed after CLI exit: err %v", err)
	}
}

func TestWindowsModelMarkerHandoffFailures(t *testing.T) {
	// A valid lock handle holds the marked directory while Start launches a
	// nonexistent executable; the launch must fail, the original lock must
	// stay closeable and the directory must become reclaimable, so no
	// duplicate handle leaked into this process.
	root := t.TempDir()
	lock, dir, err := tw.Create(root, modelTempPrefix)
	if err != nil {
		t.Fatalf("tempwrite.Create: %v", err)
	}
	bad := exec.Command(filepath.Join(root, "no-such-cli.exe"))
	if err := startModel(bad, lock); err == nil {
		bad.Process.Kill()
		bad.Wait()
		t.Fatal("startModel with a missing executable succeeded, want error")
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("close original lock after failed Start: %v", err)
	}
	// An already-closed lock handle must be rejected before any duplication:
	// the call fails and nothing is started.
	closed := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/q", "/c", "exit 0")
	if err := startModel(closed, lock); err == nil {
		closed.Process.Kill()
		closed.Wait()
		t.Fatal("startModel with a closed lock handle succeeded, want error")
	} else if closed.Process != nil {
		closed.Wait() // best effort cleanup on unexpected success path
	}
	reclaimModelTemp(root, time.Now().Add(26*time.Hour), func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("marked directory not reclaimable after close: err %v", err)
	}
}

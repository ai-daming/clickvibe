//go:build windows

package intake

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// writeIntakeBatchScript lays down a standalone ASCII batch script under dir.
func writeIntakeBatchScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestWindowsIntakeBatchEntry drives one .cmd entry through startModel from
// an absolute directory whose name holds spaces and Chinese characters, and
// proves the child inherits the temp-write marker lock: while it runs the
// marked directory is never reclaimed; after the child exits it is.
func TestWindowsIntakeBatchEntry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work dir 中文")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	script := writeIntakeBatchScript(t, root, "PI.CMD", "@echo off\r\necho [%~1][%~2][%~3]\r\nset /p x=\r\n")
	lock, dir, err := tw.Create(root, modelTempPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, "two words", "", "tail")
	cmd.Dir = t.TempDir() // independent work directory, never the marked one
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := startModel(cmd, lock); err != nil {
		t.Fatalf("startModel: %v", err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read first output line: %v", err)
	}
	if got := strings.TrimSpace(line); got != "[two words][][tail]" {
		t.Fatalf("batch args garbled: got %q", got)
	}
	// The child is live and blocked on stdin: close the parent-side lock;
	// only the inherited child handle still holds the marker.
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(tw.ReclaimAfter + time.Hour)
	if n := reclaimModelTemp(root, stale, nil); n != 0 {
		t.Fatalf("live child's marked directory reclaimed")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("marked directory vanished under a live child: %v", err)
	}
	if _, err := stdin.Write([]byte("go\r\n")); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if n := reclaimModelTemp(root, stale, nil); n != 1 {
		t.Fatalf("exited child's marked directory not reclaimed (n=%d)", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("marked directory still present after reclaim: %v", err)
	}
}

// TestWindowsIntakeBatchRejectsLossyArgs proves startModel refuses arguments
// that cannot survive the .cmd quoting round trip, without any process.
func TestWindowsIntakeBatchRejectsLossyArgs(t *testing.T) {
	root := t.TempDir()
	script := writeIntakeBatchScript(t, root, "noop.cmd", "@exit /b 0\r\n")
	lock, dir, err := tw.Create(root, modelTempPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tw.Finish(lock, dir); err != nil {
			t.Error(err)
		}
	}()
	for _, arg := range []string{`say "hi"`, `100%done`} {
		cmd := exec.Command(script, arg)
		cmd.Dir = root
		err := startModel(cmd, lock)
		if err == nil {
			cmd.Wait()
			t.Fatalf("startModel accepted lossy argument %q", arg)
		}
		if cmd.Process != nil {
			t.Errorf("startModel rejected %q but left a process", arg)
		}
		if !strings.Contains(err.Error(), "losslessly") {
			t.Fatalf("reject error for %q misses reason: %v", arg, err)
		}
	}
}

// TestWindowsIntakeBatchRejectsLossyResolvedPath proves startModel also
// refuses a lossless-check bypass through PATH: a script resolved by
// LookPath from an absolute directory whose name holds a percent sign is
// checked with the resolved absolute path, not only the raw argv, so the
// interpreter can never consume the directory name. No process is started.
func TestWindowsIntakeBatchRejectsLossyResolvedPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "100%done dir")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIntakeBatchScript(t, root, "pi.cmd", "@echo off\r\nexit /b 0\r\n")
	t.Setenv("PATH", root)
	lock, dir, err := tw.Create(t.TempDir(), modelTempPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tw.Finish(lock, dir); err != nil {
			t.Error(err)
		}
	}()
	cmd := exec.Command("pi.cmd")
	if err := startModel(cmd, lock); err != nil {
		if cmd.Process != nil {
			t.Errorf("startModel rejected the resolved path but left a process")
		}
		if !strings.Contains(err.Error(), "losslessly") {
			t.Fatalf("reject error misses reason: %v", err)
		}
		return
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("unexpected successful start failed to wait: %v", err)
	}
	t.Fatal("startModel accepted a lossy resolved script path")
}

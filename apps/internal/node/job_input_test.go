package node

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jobInputPayload() []byte {
	b := make([]byte, 2<<20)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func jobInputLock(t *testing.T) *os.File {
	lock, err := lockTask(filepath.Join(t.TempDir(), "lock"))
	if err != nil {
		t.Fatalf("lockTask: %v", err)
	}
	t.Cleanup(func() { lock.Close() })
	return lock
}

func jobInputCmd(t *testing.T, env ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJobInputChild$")
	cmd.Env = append(os.Environ(), env...)
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return cmd
}

func TestJobInputStartFailure(t *testing.T) {
	cmd := exec.Command(filepath.Join(t.TempDir(), "missing.exe"))
	start := time.Now()
	err := startTeamWithInput(cmd, jobInputLock(t), jobInputPayload(), 5*time.Second)
	if err == nil || cmd.Process != nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v proc=%v elapsed=%v", err, cmd.Process, time.Since(start))
	}
}

func TestJobInputTimeoutUnread(t *testing.T) {
	cmd := jobInputCmd(t, "JOB_INPUT_CHILD=noread")
	start := time.Now()
	err := startTeamWithInput(cmd, jobInputLock(t), jobInputPayload(), 300*time.Millisecond)
	if err == nil || cmd.ProcessState == nil || time.Since(start) > 5*time.Second || !strings.Contains(err.Error(), "team input write timed out") {
		t.Fatalf("err=%v state=%v elapsed=%v", err, cmd.ProcessState, time.Since(start))
	}
}

func TestJobInputDeliversWithoutWaiting(t *testing.T) {
	exit := filepath.Join(t.TempDir(), "exit")
	cmd := jobInputCmd(t, "JOB_INPUT_CHILD=read", "JOB_INPUT_EXIT="+exit)
	if err := startTeamWithInput(cmd, jobInputLock(t), jobInputPayload(), 5*time.Second); err != nil {
		t.Fatalf("startTeamWithInput: %v", err)
	}
	if err := os.WriteFile(exit, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func TestJobInputChild(t *testing.T) {
	switch os.Getenv("JOB_INPUT_CHILD") {
	case "noread":
		time.Sleep(8 * time.Second)
		t.Fatal("unread child outlived handoff timeout")
	case "read":
		got, err := io.ReadAll(os.Stdin)
		if err != nil || !bytes.Equal(got, jobInputPayload()) {
			t.Fatalf("stdin len=%d err=%v", len(got), err)
		}
		deadline := time.Now().Add(8 * time.Second)
		for {
			if _, err := os.Stat(os.Getenv("JOB_INPUT_EXIT")); err == nil {
				return
			} else if time.Now().After(deadline) {
				t.Fatal("exit signal missing")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

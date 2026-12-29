//go:build darwin || linux

package team

// The Unix sandboxCommand contract, exercised on the development platform:
// the isolated command keeps the authorized argv tail, runs in the request
// directory with exactly the caller's final filtered environment — an
// ambient credential planted in this process must not ride along — and the
// start wait is a no-op because the sandbox prefix execs the command in
// place. The positive isolation paths for Windows live in the
// TestWindowsMXC Windows tests; this one pins the shared construction
// contract that both platforms must keep.

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestWindowsMXCUnixSandboxCommandKeepsContract(t *testing.T) {
	work, tmp := t.TempDir(), t.TempDir()
	// The ambient credential is planted in this process, but env is the
	// authoritative final environment: nothing ambient may be appended.
	t.Setenv("OPENAI_API_KEY", "sk-fake-not-a-real-key")
	t.Setenv("CV_UNIX_STAGE_SECRET", "leak-not")
	env := []string{"TEAM_WINDOWS_MXC_UNIX_MARKER=keep-me"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, []string{"/bin/echo", "hello"}, work, []string{tmp}, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand: %v", err)
	}
	if cmd == nil || waitStarted == nil {
		t.Fatalf("sandboxCommand must return the command and the wait, got cmd=%t wait=%t", cmd == nil, waitStarted == nil)
	}
	if cmd.Dir != work {
		t.Errorf("cmd.Dir = %q, want the request directory %q", cmd.Dir, work)
	}
	if tail := cmd.Args[len(cmd.Args)-2:]; tail[0] != "/bin/echo" || tail[1] != "hello" {
		t.Errorf("the authorized argv must stay the command tail, got %v", cmd.Args)
	}
	var marker bool
	for _, kv := range cmd.Env {
		if kv == "TEAM_WINDOWS_MXC_UNIX_MARKER=keep-me" {
			marker = true
		}
		if strings.HasPrefix(kv, "OPENAI_API_KEY=") || strings.Contains(kv, "sk-fake-not-a-real-key") {
			t.Errorf("an ambient credential must not reach the command environment, got %q", kv)
		}
		if strings.Contains(kv, "leak-not") {
			t.Errorf("an ambient CV_ credential value must not reach the command environment, got %q", kv)
		}
	}
	if !marker {
		t.Error("the caller's final env entry must reach the command environment")
	}
	if len(cmd.Env) != len(env) {
		t.Errorf("cmd.Env must be exactly the final env %v, got %v", env, cmd.Env)
	}
	if err := waitStarted(); err != nil {
		t.Errorf("the Unix start wait must be a no-op, got %v", err)
	}
}

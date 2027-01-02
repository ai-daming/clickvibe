package node

// Failure-path classification for the sandbox-argv pre-start errors
// (#1187 round 5): a deterministic policy refusal of the requested command
// (procenv.ToolPolicyError from the producer, wrapped by the per-platform
// boundary) is an explicit failed-before-start result — never a replayable
// environment gap — while a boundary that cannot be established stays
// untested and recheckable. The producer's typed error decides, never the
// human error text.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestVerifySandboxArgvToolPolicyRefusalIsFailedNotUntested(t *testing.T) {
	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	origSandbox := verifySandboxArgv
	t.Cleanup(func() { verifySandboxArgv = origSandbox })
	// The requested executable must exist and be selectable, so the
	// refusal is reached at the sandbox boundary, not at tool lookup.
	private := filepath.Join(t.TempDir(), "private-tool")
	if err := os.WriteFile(private, []byte("#!/bin/sh\necho pwned\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	verifySandboxArgv = func(_ context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
		return nil, &procenv.ToolPolicyError{Msg: fmt.Sprintf("linux tool selected %q is outside the trusted tool directories, worktree and authorized roots", private)}
	}
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "unauthorized-policy",
		Argv: []string{private, "--version"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("policy refusal outcome = %s, want failed (not replayable untested)", res.Outcome)
	}
	if res.ExitCode != nil {
		t.Fatalf("refused start must not carry an exit code: %+v", res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.IsZero() {
		t.Fatalf("failed-before-start result must carry its zero-duration window: %+v", res)
	}
	if !strings.Contains(res.Cause, "tool policy refusal") ||
		!strings.Contains(res.Cause, "outside the trusted tool directories") ||
		strings.Contains(res.Cause, "filesystem isolation unavailable") {
		t.Fatalf("cause must name the policy refusal stage and boundary, not an environment gap: %q", res.Cause)
	}
}

func TestVerifySandboxArgvBoundaryUnavailabilityStaysUntested(t *testing.T) {
	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	origSandbox := verifySandboxArgv
	t.Cleanup(func() { verifySandboxArgv = origSandbox })
	verifySandboxArgv = func(_ context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
		return nil, errors.New("verify sandbox filesystem isolation unavailable: injected boundary failure")
	}
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "no-boundary",
		Argv: []string{"sh", "-c", "echo must-not-run"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("boundary unavailability outcome = %s, want untested", res.Outcome)
	}
	if res.ExitCode != nil || !res.StartedAt.IsZero() || !res.EndedAt.IsZero() {
		t.Fatalf("untested no-start must carry no window or exit code: %+v", res)
	}
	if !strings.Contains(res.Cause, "filesystem isolation unavailable") ||
		strings.Contains(res.Cause, "tool policy refusal") {
		t.Fatalf("cause must stay an environment gap: %q", res.Cause)
	}
}

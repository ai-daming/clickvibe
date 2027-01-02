//go:build darwin || linux

package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestVerifyCommandUsesTrustedToolDirectory(t *testing.T) {
	requireRealVerifySandbox(t)
	dir, work, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	const tool = "clickvibe-verify-fixture"
	if err := os.WriteFile(filepath.Join(dir, tool), []byte(`#!/bin/sh
set -eu
IFS= read -r value < "${0%/*}/payload"
printf '%s\n' "$value" > observed
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "payload"), []byte("trusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirs, err := procenv.TrustedToolDirs([]string{dir}, work, []string{scratch})
	if err != nil {
		t.Fatal(err)
	}
	env, toolPath, err := verifyAttemptEnv(work, scratch, dirs...)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), verifyTrustedToolDirsKey{}, dirs)
	res := runVerifyCommand(ctx, work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "custom-tool", Argv: []string{tool},
	}, nil, time.Minute)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("trusted tool failed: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(work, "observed"))
	if err != nil || string(got) != "trusted\n" {
		t.Fatalf("tool did not read the trusted fixture: %q, %v", got, err)
	}
	missing := runVerifyCommand(ctx, work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "missing-tool", Argv: []string{tool + "-missing"},
	}, nil, time.Minute)
	if missing.Outcome == p.PlatformVerifyPassed || !strings.Contains(missing.Cause, "toolchain_paths") ||
		!strings.Contains(missing.Cause, tool+"-missing") || strings.Contains(missing.Cause, dir) {
		t.Fatalf("missing tool diagnostic: %+v", missing)
	}
	outside := filepath.Join(t.TempDir(), tool)
	if err := os.WriteFile(outside, []byte("#!/bin/sh\nprintf ran > escaped\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, tool+"-link")); err != nil {
		t.Fatal(err)
	}
	refused := runVerifyCommand(ctx, work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "untrusted-target", Argv: []string{tool + "-link"},
	}, nil, time.Minute)
	if refused.Outcome != p.PlatformVerifyFailed || !strings.Contains(refused.Cause, "tool policy refusal") {
		t.Fatalf("tool directory symlink must not grant an unrelated target: %+v", refused)
	}
	if _, err := os.Stat(filepath.Join(work, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("refused tool must not start: %v", err)
	}
}

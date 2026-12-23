package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeCodexCLI writes an executable named `codex` that emits the given
// stderr and exits with the given code, so the command recorder sees the
// real Codex argv shape.
func fakeCodexCLI(t *testing.T, stderr string, code int) string {
	t.Helper()
	dir := t.TempDir()
	stderrPath := filepath.Join(dir, "stderr.txt")
	if err := os.WriteFile(stderrPath, []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "codex")
	sh := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
cat %q >&2
exit %d
`, stderrPath, code)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func runFakeCodex(t *testing.T, script string, capture *launchCapture) error {
	t.Helper()
	raw := []string{script, "exec", "-"}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), "prompt", nil, nil, capture, nil, nil)
	return err
}

func codexIssueStderr(terminal string) string {
	prompt := strings.Repeat("工单正文：核对权限、计费、重连和超时；附注 permission denied / invalid api key / billing / HTTP 401 / rate limit exceeded。\n", 80)
	warnings := strings.Repeat("2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill \"clickvibe\" failed: Operation not permitted\n", 4)
	reconnect := "2026-12-23T07:10:02Z WARN codex_core::client: stream error: connection reset; reconnecting (attempt 1/5)\n" +
		"2026-12-23T07:10:03Z INFO codex_core::transport: switching to HTTPS transport\n"
	return prompt + warnings + reconnect + terminal + "\n"
}

func TestCodexCommandMixedLogClassifiesTransientAndKeepsRawCapture(t *testing.T) {
	secret := "sk-live-CodexSynthetic0123456789"
	terminal := "ERROR: workspace routing discovery timed out while using Bearer " + secret
	stderr := codexIssueStderr(terminal)
	script := fakeCodexCLI(t, stderr, 1)
	capture := newLaunchCapture(nil, LaunchIdent{})

	err := runFakeCodex(t, script, capture)
	if err == nil {
		t.Fatal("non-zero codex exit must fail")
	}
	mf, ok := modelFailureOf(err)
	if !ok || mf.Kind != "transient" || !mf.Waitable() || !mf.ShouldFailover() {
		t.Fatalf("modelFailureOf(%v) = (%+v, %v), want waitable transient", err, mf, ok)
	}
	msg := diagnosticShape(t, err, secret)
	if !strings.Contains(msg, "workspace routing discovery timed out") {
		t.Fatalf("diagnostic lost the terminal timeout: %q", msg)
	}
	if !strings.HasPrefix(msg, "codex: ") {
		t.Fatalf("diagnostic should name the model CLI, got %q", msg)
	}
	for _, unwanted := range []string{"codex_skills_extension", "Operation not permitted", "工单正文", "reconnecting", "switching to HTTPS"} {
		if strings.Contains(msg, unwanted) {
			t.Fatalf("diagnostic kept noise %q: %q", unwanted, msg)
		}
	}
	if got := capture.err.String(); got != stderr {
		t.Fatalf("raw launch capture changed: got %d bytes, want original %d bytes", len(got), len(stderr))
	}
}

func TestCodexCommandTerminalRefusalAfterTimeoutStaysPermanent(t *testing.T) {
	stderr := "工单正文 echoes workspace routing discovery timed out and HTTP 429 rate limited\n" +
		"2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill failed: Operation not permitted\n" +
		"2026-12-23T07:10:02Z ERROR codex_core::client: stream error: timed out; retrying (attempt 1/5)\n" +
		"ERROR: permission denied\n"
	script := fakeCodexCLI(t, stderr, 1)
	err := runFakeCodex(t, script, nil)
	if err == nil {
		t.Fatal("non-zero codex exit must fail")
	}
	if mf, ok := modelFailureOf(err); ok && mf.ShouldFailover() {
		t.Fatalf("real refusal must not fail over or wait: %+v", mf)
	}
	msg := diagnosticShape(t, err)
	if !strings.Contains(msg, "permission denied") || strings.Contains(msg, "workspace routing discovery timed out") {
		t.Fatalf("diagnostic should keep the terminal refusal, got %q", msg)
	}
}

func TestCodexCommandTerminalBillingRemainsBilling(t *testing.T) {
	stderr := "2026-12-23T07:10:02Z ERROR codex_core::client: stream error: connection reset; retrying (attempt 1/5)\n" +
		"ERROR: billing_hard_limit_reached\n"
	script := fakeCodexCLI(t, stderr, 1)
	err := runFakeCodex(t, script, nil)
	mf, ok := modelFailureOf(err)
	if !ok || mf.Kind != "billing" || mf.Waitable() || !mf.ShouldFailover() {
		t.Fatalf("modelFailureOf(%v) = (%+v, %v), want non-waitable billing failover", err, mf, ok)
	}
}

func TestCodexCommandSuccessWithSkillWarningsRemainsSuccess(t *testing.T) {
	stderr := strings.Repeat("2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill failed: Operation not permitted\n", 4)
	script := fakeCodexCLI(t, stderr, 0)
	if err := runFakeCodex(t, script, nil); err != nil {
		t.Fatalf("successful codex run with skill warnings must stay successful: %v", err)
	}
}

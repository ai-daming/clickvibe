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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	stderr := strings.Repeat("2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill failed: Operation not permitted\n", 4)
	script := fakeCodexCLI(t, stderr, 0)
	if err := runFakeCodex(t, script, nil); err != nil {
		t.Fatalf("successful codex run with skill warnings must stay successful: %v", err)
	}
}

// fakeCodexEchoCLI writes a `codex` that echoes its stdin to stderr after
// the given suffix (the CLI's own records), then exits with code. This is
// how a real codex exec run mixes the prompt text into the failure log.
func fakeCodexEchoCLI(t *testing.T, suffix string, code int) string {
	t.Helper()
	dir := t.TempDir()
	suffixPath := filepath.Join(dir, "suffix.txt")
	if err := os.WriteFile(suffixPath, []byte(suffix), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "codex")
	sh := fmt.Sprintf(`#!/bin/sh
cat >&2
cat %q >&2
exit %d
`, suffixPath, code)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// TestCodexCommandEchoedStderrTailScenarios covers the stderr-echo overlay
// round: the CLI writes the whole prompt to stderr before its own records,
// and the bounded tail may hold only part of it. Echo recognition must
// remove only the contiguous echo segment, keeping real errors that repeat
// prompt wording outside it.
func TestCodexCommandEchoedStderrTailScenarios(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, prompt, suffix string) error {
		t.Helper()
		script := fakeCodexEchoCLI(t, suffix, 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		return err
	}

	t.Run("echoed backticked error must not hide the real repeated timeout", func(t *testing.T) {
		prompt := "user\n工单包含 `ERROR: workspace routing discovery timed out`\n"
		suffix := "WARN codex_skills_extension: Operation not permitted\nERROR: workspace routing discovery timed out\n"
		err := run(t, prompt, suffix)
		mf, ok := modelFailureOf(err)
		if !ok || mf.Kind != "transient" || !mf.Waitable() {
			t.Fatalf("real timeout outside the echo must stay waitable transient, got (%+v, %v): %v", mf, ok, err)
		}
		msg := diagnosticShape(t, err)
		if !strings.Contains(msg, "workspace routing discovery timed out") {
			t.Fatalf("diagnostic lost the real timeout: %q", msg)
		}
		for _, unwanted := range []string{"工单包含", "codex_skills_extension"} {
			if strings.Contains(msg, unwanted) {
				t.Fatalf("diagnostic kept noise %q: %q", unwanted, msg)
			}
		}
	})

	t.Run("tail window holding only a prompt suffix does not decide", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 100; i++ {
			b.WriteString("上下文行：核对权限、计费与重连记录。\n")
		}
		for i := 0; i < 220; i++ {
			b.WriteString("ERROR: workspace routing discovery timed out\n")
		}
		prompt := b.String() // error block alone exceeds the 8 KiB tail
		err := run(t, prompt, "")
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echo-only tail must not wait or fail over: %+v", mf)
		}
	})

	t.Run("prompt line identical to the real error then the same error repeated", func(t *testing.T) {
		prompt := "user\nERROR: workspace routing discovery timed out\nend of context\n"
		suffix := "WARN codex_skills_extension: Operation not permitted\nERROR: workspace routing discovery timed out\n"
		err := run(t, prompt, suffix)
		mf, ok := modelFailureOf(err)
		if !ok || mf.Kind != "transient" || !mf.Waitable() {
			t.Fatalf("real recurrence of an echoed error line must stay waitable transient, got (%+v, %v): %v", mf, ok, err)
		}
		if msg := diagnosticShape(t, err); !strings.Contains(msg, "workspace routing discovery timed out") {
			t.Fatalf("diagnostic lost the real repeated timeout: %q", msg)
		}
	})

	t.Run("echoed timeout followed by a real refusal stays permanent", func(t *testing.T) {
		prompt := "user\n工单提到 workspace routing discovery timed out\n"
		suffix := "ERROR: workspace routing discovery timed out\nERROR: codex_api: request failed: HTTP 401 Unauthorized\n"
		err := run(t, prompt, suffix)
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("real refusal after a real timeout must stay permanent: %+v", mf)
		}
		msg := diagnosticShape(t, err)
		if !strings.Contains(msg, "401 Unauthorized") || strings.Contains(msg, "workspace routing discovery timed out") {
			t.Fatalf("diagnostic should keep only the terminal refusal, got %q", msg)
		}
	})

	t.Run("full window whose complete echo block sits behind startup logs does not wait", func(t *testing.T) {
		// Issue #806: a full 8 KiB tail window can cut inside the startup logs,
		// leaving the complete echoed block entirely inside the window. The
		// whole-block match must run first there too, so the echoed timeout is
		// removed and only the nonfatal warning remains.
		cause := "ERROR: workspace routing discovery timed out"
		prompt := "context\n" + cause + "\nend\n"
		suffix := strings.Repeat("startup\n", textBound/8) + "user\n" + prompt + "WARN codex_skills_extension: Operation not permitted\n"
		err := run(t, prompt, suffix)
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echoed timeout behind startup logs must not wait or fail over: %+v", mf)
		}
		if msg := diagnosticShape(t, err); strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic kept the echoed timeout as a cause: %q", msg)
		}
	})

	// Issue #806 reverse misjudgments: the echoed prompt block carries the
	// timeout wording, and the same wording appears alone as a real error.
	// Both real-tail regressions below run a prompt whose echo block alone
	// exceeds the 8 KiB tail, so the window is genuinely cut inside it — the
	// overlap basis, not line syncing, must remove the echo.
	t.Run("real 8 KiB tail cut mid-line inside the echo does not wait", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		prompt := strings.Repeat("a", textBound+100) + "\n" + cause + "\nend\n"
		suffix := "WARN codex_skills_extension: Operation not permitted\n"
		err := run(t, prompt, suffix)
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echoed timeout cut mid-line must not wait or fail over: %+v", mf)
		}
		if msg := diagnosticShape(t, err); strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic kept the echoed timeout as a cause: %q", msg)
		}
	})

	t.Run("real 8 KiB tail cut exactly at an echo line boundary does not wait", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		suffix := "WARN codex_skills_extension: Operation not permitted\n"
		// Pad so the window starts exactly at a line boundary inside the echo
		// (here: the first byte of the filler line, right after "end\n").
		fill := strings.Repeat("z", textBound-54)
		prompt := strings.Repeat("x", 50) + "\n" + cause + "\nend\n" + fill + "\n" + suffix
		if cut := len(prompt) - textBound; prompt[cut-1] != '\n' {
			t.Fatalf("test cut is not line-aligned: byte %d is %q", cut, prompt[cut-1])
		}
		err := run(t, prompt, suffix)
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echoed timeout cut at a line boundary must not wait or fail over: %+v", mf)
		}
		if msg := diagnosticShape(t, err); strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic kept the echoed timeout as a cause: %q", msg)
		}
	})

	t.Run("replayed prompt block whose timeout is followed only by a warning must not wait", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		prompt := "context\n\n" + cause + "\nend\n"
		suffix := "WARN codex_skills_extension: Operation not permitted\n"
		err := run(t, prompt, suffix)
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echo-only timeout wording with a skill warning must not wait or fail over: %+v", mf)
		}
		if msg := diagnosticShape(t, err); strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic kept the echoed timeout as a cause: %q", msg)
		}
	})

	t.Run("lone real timeout whose wording also sits in the prompt stays transient", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		prompt := "context\n\n" + cause + "\nend\n"
		script := fakeCodexCLI(t, cause+"\n", 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		mf, ok := modelFailureOf(err)
		if !ok || mf.Kind != "transient" || !mf.Waitable() {
			t.Fatalf("lone real timeout must stay waitable transient, got (%+v, %v): %v", mf, ok, err)
		}
		if msg := diagnosticShape(t, err); !strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic lost the real timeout: %q", msg)
		}
	})

	t.Run("no echo: real refusal sharing prompt wording stays permanent", func(t *testing.T) {
		prompt := "user\n工单提到 permission denied 与重连超时\n"
		script := fakeCodexCLI(t, "ERROR: permission denied\n", 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("real refusal without echo must stay permanent: %+v", mf)
		}
		if msg := diagnosticShape(t, err); !strings.Contains(msg, "permission denied") {
			t.Fatalf("diagnostic lost the real refusal: %q", msg)
		}
	})
}

// TestStripStdinEcho removes only the prompt block the CLI echoed into
// stderr; scattered repeats of prompt wording outside it stay.
func TestStripStdinEcho(t *testing.T) {
	t.Parallel()
	t.Run("real error after echo survives substring overlap with the prompt", func(t *testing.T) {
		stdin := "user\n工单包含 `ERROR: workspace routing discovery timed out`\n"
		text := "exit status 1\nuser\n工单包含 `ERROR: workspace routing discovery timed out`\nWARN codex_skills_extension: Operation not permitted\nERROR: workspace routing discovery timed out\n"
		got := stripStdinEcho(stdin, text)
		want := "exit status 1\nWARN codex_skills_extension: Operation not permitted\nERROR: workspace routing discovery timed out\n"
		if got != want {
			t.Fatalf("stripStdinEcho = %q, want %q", got, want)
		}
	})

	t.Run("no echo leaves the text unchanged", func(t *testing.T) {
		text := "exit status 1\nERROR: permission denied\n"
		if got := stripStdinEcho("user\n工单包含 `ERROR: permission denied`\n", text); got != text {
			t.Fatalf("stripStdinEcho = %q, want unchanged %q", got, text)
		}
	})

	t.Run("truncated tail drops the contiguous overlap, leaving only the cut line's newline", func(t *testing.T) {
		prompt := strings.Repeat("x", textBound+40) +
			"ERROR: workspace routing discovery timed out\nERROR: workspace routing discovery timed out\n"
		// A full-bound window cut inside the echo's first line.
		text := tailCut(prompt, textBound)
		if len(text) != textBound {
			t.Fatalf("test window is %d bytes, want the full bound", len(text))
		}
		if got := stripStdinEcho(prompt, text); got != "\n" {
			t.Fatalf("stripStdinEcho = %q, want the lone newline of the cut line", got)
		}
	})

	// No truncation evidence: a window shorter than the bound starts at the
	// stream's first byte, so only the complete block match may apply and a
	// lone line that repeats the prompt is never dropped.
	t.Run("short window with a lone repeated prompt line is unchanged", func(t *testing.T) {
		stdin := "context\n\nERROR: workspace routing discovery timed out\nend\n"
		text := "OR: workspace routing discovery timed out\nERROR: workspace routing discovery timed out\n"
		if got := stripStdinEcho(stdin, text); got != text {
			t.Fatalf("stripStdinEcho = %q, want unchanged %q", got, text)
		}
	})

	// The two reverse misjudgments the line-sync heuristic produced: the
	// prompt block contains the timeout and must be dropped whole, and a
	// lone stderr line that repeats prompt wording must never be dropped.
	t.Run("complete prompt block holding the timeout is removed whole", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		stdin := "context\n\n" + cause + "\nend\n"
		text := stdin + "WARN codex_skills_extension: Operation not permitted\n"
		got := stripStdinEcho(stdin, text)
		want := "WARN codex_skills_extension: Operation not permitted\n"
		if got != want {
			t.Fatalf("stripStdinEcho = %q, want %q", got, want)
		}
	})

	t.Run("lone real timeout repeating prompt wording survives", func(t *testing.T) {
		cause := "ERROR: workspace routing discovery timed out"
		stdin := "context\n\n" + cause + "\nend\n"
		text := cause + "\n"
		if got := stripStdinEcho(stdin, text); got != text {
			t.Fatalf("stripStdinEcho = %q, want unchanged %q", got, text)
		}
	})
}

// TestCodexCommandEchoedPromptCannotDecideFailure reproduces the follow-up
// overlay round through the real command path: the CLI echoes the known
// prompt (whose lines carry failure keywords, even "ERROR:" wording) and
// fails without any real error frame. The echo must not decide the
// classification, trigger wait/failover, or leak into the diagnostic.
func TestCodexCommandEchoedPromptCannotDecideFailure(t *testing.T) {
	t.Parallel()
	t.Run("timeout wording only in the echoed prompt", func(t *testing.T) {
		prompt := "user\nPlease investigate workspace routing discovery timed out\n"
		suffix := "WARN codex_skills_extension: Operation not permitted\n"
		script := fakeCodexEchoCLI(t, suffix, 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		if mf, ok := modelFailureOf(err); ok && (mf.Waitable() || mf.ShouldFailover()) {
			t.Fatalf("echo-only failure must not wait or fail over: %+v", mf)
		}
		msg := diagnosticShape(t, err)
		if strings.Contains(msg, "Please investigate") || strings.Contains(msg, "timed out") {
			t.Fatalf("diagnostic kept the echoed task: %q", msg)
		}
	})

	t.Run("billing wording only in the echoed prompt", func(t *testing.T) {
		prompt := "user\nPlease investigate billing_hard_limit_reached\n"
		suffix := "unrecognized command format\n"
		script := fakeCodexEchoCLI(t, suffix, 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		if mf, ok := modelFailureOf(err); ok && mf.Kind == "billing" {
			t.Fatalf("echoed billing wording must not classify billing: %+v", mf)
		}
		msg := diagnosticShape(t, err)
		if !strings.Contains(msg, "unrecognized command format") {
			t.Fatalf("diagnostic lost the real unknown-error line: %q", msg)
		}
		if strings.Contains(msg, "billing_hard_limit_reached") || strings.Contains(msg, "Please investigate") {
			t.Fatalf("diagnostic kept the echoed task: %q", msg)
		}
	})

	t.Run("echoed prompt line containing ERROR wording is dropped", func(t *testing.T) {
		prompt := "context\nERROR: this wording comes from the task, not the CLI\nend of context\n"
		suffix := "2026-12-23T07:10:02Z ERROR codex_api: request failed: HTTP 401 Unauthorized\n"
		script := fakeCodexEchoCLI(t, suffix, 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		if mf, ok := modelFailureOf(err); ok && mf.ShouldFailover() {
			t.Fatalf("real 401 refusal must stay permanent: %+v", mf)
		}
		msg := diagnosticShape(t, err)
		if !strings.Contains(msg, "401 Unauthorized") || strings.Contains(msg, "comes from the task") {
			t.Fatalf("diagnostic should keep only the terminal refusal, got %q", msg)
		}
	})

	t.Run("unknown failure diagnostic shows the real tail, not the prompt", func(t *testing.T) {
		prompt := strings.Repeat("工单正文 echoes billing_hard_limit_reached and permission denied\n", 20)
		suffix := "codex: some unrecognized internal failure\n"
		script := fakeCodexEchoCLI(t, suffix, 1)
		raw := []string{script, "exec", "-"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), prompt, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("non-zero codex exit must fail")
		}
		msg := diagnosticShape(t, err)
		if !strings.Contains(msg, "unrecognized internal failure") || strings.Contains(msg, "工单正文") {
			t.Fatalf("unknown-failure diagnostic must show the real tail only: %q", msg)
		}
	})
}

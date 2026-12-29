package team

// Command-level positive/negative regression for #695: a Claude CLI that
// exits non-zero with an empty (or classification-irrelevant) stderr must
// still have its structured stdout error (`result` is_error, `errors`,
// top-level `error.message`) reach the existing failure classification, so
// ShouldFailover / cooldown and Waitable / RetryAt keep working unchanged.
// Everything here drives the real command entries (runModelCommandWithStdout
// for the one-shot direction, runDuplex + claudeDuplex.complete for the
// duplex direction) with a fake `claude` executable — no new internal
// interfaces, no #695 implementation types.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeClaudeCLI writes a `claude` executable that prints the given stream-json
// stdout lines, copies stderr, and exits with the given code.
func fakeClaudeCLI(t *testing.T, stdoutLines []string, stderr string, code int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stdout.jsonl"), []byte(strings.Join(stdoutLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stderr.txt"), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "claude")
	sh := fmt.Sprintf(`#!/bin/sh
cat "$(dirname "$0")/stdout.jsonl"
cat "$(dirname "$0")/stderr.txt" >&2
exit %d
`, code)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func zhipuArgv(extra ...string) []string {
	return append([]string{"claude", "-p", "--model", "glm-5.3", "--provider", "zhipu"}, extra...)
}

// runSingleShotClaude drives the one-shot command entry exactly the way a
// streaming `claude -p` session does: claudeStreamArgv rewrites the argv, the
// extractor owns stdout, and classifyCommandFailure types the failure.
func runSingleShotClaude(t *testing.T, bin string) (string, error) {
	t.Helper()
	raw := zhipuArgv()
	raw[0] = bin
	args, ok := claudeStreamArgv(raw)
	if !ok {
		t.Fatalf("claudeStreamArgv did not upgrade %v", raw)
	}
	var out io.Writer
	ex := newClaudeStreamExtractor()
	out = ex
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	text, err := runModelCommandWithStdout(ctx, args, raw, t.TempDir(), "hello", nil, out, nil, nil, nil)
	if err == nil && ex != nil {
		text = ex.Text()
	}
	return text, err
}

// runSingleShotClaudeExplicit runs the same entry with an explicit
// --output-format stream-json: no injection happens, but the extractor still
// parses the stream and the failure must be recognized (#695 scope).
func runSingleShotClaudeExplicit(t *testing.T, bin string) error {
	t.Helper()
	raw := zhipuArgv("--output-format", "stream-json", "--verbose")
	raw[0] = bin
	ex := newClaudeStreamExtractor()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := runModelCommandWithStdout(ctx, raw, raw, t.TempDir(), "hello", nil, ex, nil, nil, nil)
	return err
}

// runDuplexClaude drives the duplex command entry the way the session does:
// claudeDuplexInputArgv extends the stream argv, d.send owns stdin, and
// d.complete joins the process failure with the stream verdict and classifies
// the combined reason.
func runDuplexClaude(t *testing.T, bin, initial string) error {
	t.Helper()
	tm, _, _ := journalTeam(t)
	s := newSession(t.Context(), tm, tm.members["api"], false)
	raw := zhipuArgv()
	raw[0] = bin
	args, ok := claudeStreamArgv(raw)
	if !ok {
		t.Fatalf("claudeStreamArgv did not upgrade %v", raw)
	}
	args = claudeDuplexInputArgv(args)
	ex := newClaudeStreamExtractor()
	d := newClaudeDuplex(s, initial, ex)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := runDuplex(ctx, args, raw, t.TempDir(), "", nil, ex, nil, nil, nil, d.send)
	return d.complete(raw, err)
}

// classificationCheck completes a wantFailover assertion with the expected
// kind and waitability.
type classificationCheck func(kind string, waitable bool)

// wantFailover asserts the typed classification: the failure must fail over.
func wantFailover(t *testing.T, err error) classificationCheck {
	t.Helper()
	if err == nil {
		t.Fatalf("non-zero CLI exit must fail the run, got nil")
	}
	mf, ok := modelFailureOf(err)
	if !ok {
		t.Fatalf("failure %q carries no typed model failure", err)
	}
	if !mf.ShouldFailover() {
		t.Fatalf("failure %q classified %q, want failover", err, mf.Kind)
	}
	return func(kind string, waitable bool) {
		if kind != "" && string(mf.Kind) != kind {
			t.Fatalf("failure %q classified %q, want %q", err, mf.Kind, kind)
		}
		if mf.Waitable() != waitable {
			t.Fatalf("failure %q Waitable = %v, want %v", err, mf.Waitable(), waitable)
		}
	}
}

// wantNoFailover keeps the negative cases honest both before and after the
// fix: no typed failover, and never a waitable reason.
func wantNoFailover(t *testing.T, err error) {
	t.Helper()
	if mf, ok := modelFailureOf(err); ok && mf.ShouldFailover() {
		t.Fatalf("ordinary output must not trigger failover, got %q from %q", mf.Kind, err)
	}
}

// diagnosticShape asserts the bounded single-line redaction contract shared
// by every diagnostic this issue feeds.
func diagnosticShape(t *testing.T, err error, secrets ...string) string {
	t.Helper()
	if err == nil {
		t.Fatalf("no diagnostic to check")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r") {
		t.Fatalf("diagnostic is not single-line: %q", msg)
	}
	if len(msg) > 2*textBound+256 {
		t.Fatalf("diagnostic unbounded: %d bytes", len(msg))
	}
	for _, s := range secrets {
		if strings.Contains(msg, s) {
			t.Fatalf("diagnostic leaked synthetic secret %q: %q", s, msg)
		}
	}
	if strings.ContainsRune(msg, '\x00') {
		t.Fatalf("diagnostic contains a NUL byte: %q", msg)
	}
	return msg
}

func zhipuQuotaReason() string {
	reset := time.Now().Add(2 * time.Hour).Format("2006-01-02 15:04:05")
	return fmt.Sprintf(`额度已用尽 {"error":{"code":1308,"message":"已达到用量上限，限额将在 %s 重置"}}`, reset)
}

// claudeResultLine / claudeErrorLine / claudeErrorsLine encode the CLI's
// structured stdout error events with real JSON marshalling, so the line on
// the wire always matches what the CLI would serialize.
func claudeResultLine(reason string) string {
	line, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": reason})
	return string(line)
}

func claudeErrorLine(message string) string {
	line, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": message}})
	return string(line)
}

func claudeErrorsLine(list []string) string {
	line, _ := json.Marshal(map[string]any{"type": "result", "is_error": true, "errors": list})
	return string(line)
}

// wantQuotaWindow checks a recognized quota-window failure keeps both the
// classification and the parsed reset time.
func wantQuotaWindow(t *testing.T, err error, mustContain string) {
	t.Helper()
	check := wantFailover(t, err)
	check("quota_window", true)
	if mustContain != "" {
		msg := err.Error()
		if !strings.Contains(msg, mustContain) {
			t.Fatalf("diagnostic %q lost classification evidence %q", msg, mustContain)
		}
	}
	mf, _ := modelFailureOf(err)
	if d := time.Until(mf.RetryAt); d < time.Hour || d > 3*time.Hour {
		t.Fatalf("RetryAt = %v, want ~2h out (parsed reset time lost)", mf.RetryAt)
	}
}

// --- single-shot: structured stdout errors on non-zero exit ---

func TestClaudeCommandSingleShotResultErrorField(t *testing.T) {
	bin := fakeClaudeCLI(t, []string{
		`{"type":"system","subtype":"init"}`,
		claudeResultLine(zhipuQuotaReason()),
	}, "", 1)
	_, err := runSingleShotClaude(t, bin)
	wantQuotaWindow(t, err, "1308")
}

func TestClaudeCommandSingleShotErrorsArray(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Format("2006-01-02 15:04:05")
	bin := fakeClaudeCLI(t, []string{
		claudeErrorsLine([]string{"429 too many requests",
			"已达到用量上限 限额将在 " + reset + " 重置", "code 1308"}),
	}, "", 1)
	_, err := runSingleShotClaude(t, bin)
	wantQuotaWindow(t, err, "1308")
}

func TestClaudeCommandSingleShotTopLevelErrorMessage(t *testing.T) {
	bin := fakeClaudeCLI(t, []string{
		claudeErrorLine(zhipuQuotaReason()),
	}, "", 1)
	_, err := runSingleShotClaude(t, bin)
	wantQuotaWindow(t, err, "1308")
}

// runSessionExplicitStreamJSON drives the real session entry (toolSession.run)
// the way production does: an explicit --output-format stream-json argv, a
// live launch journal, and a successful exit. The raw multi-line stdout must
// come back verbatim: the launch capture may tap the writer chain but never
// replace the explicit tee (F6).
func TestClaudeSessionExplicitStreamJSONKeepsRawStdoutWithJournal(t *testing.T) {
	lines := []string{
		`{"type":"system","subtype":"init","session_id":"s-1"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"line one"}]}}`,
		`{"type":"result","is_error":false,"result":"review done"}`,
	}
	bin := fakeClaudeCLI(t, lines, "", 0)
	tm, _, _ := journalTeam(t)
	tm.launch = newDurableJournal(tm)
	m := tm.members["api"]
	// Keep the stand-in's stream fixtures inside its sandboxed worktree.
	m.wt = filepath.Dir(bin)
	m.argv = zhipuArgv("--output-format", "stream-json", "--verbose")
	m.argv[0] = bin
	want := strings.Join(lines, "\n") + "\n"
	_, out, err := newSession(t.Context(), tm, m, false).run(m.argv, m.wt, "", launchSwitch{})
	if err != nil {
		t.Fatalf("successful explicit stream-json run failed: %v", err)
	}
	if out != want {
		t.Fatalf("stdout = %q, want the raw multi-line stream verbatim:\n%s", out, want)
	}
}

func TestClaudeCommandSingleShotExplicitStreamJSON(t *testing.T) {
	bin := fakeClaudeCLI(t, []string{
		`{"type":"system","subtype":"init"}`,
		claudeResultLine(zhipuQuotaReason()),
	}, "", 1)
	err := runSingleShotClaudeExplicit(t, bin)
	wantQuotaWindow(t, err, "1308")
}

// --- duplex: structured stdout errors on non-zero exit ---

func TestClaudeCommandDuplexSuccessThenErrorResult(t *testing.T) {
	// An old success before the failure must not mask it (real process exit).
	bin := fakeClaudeCLI(t, []string{
		`{"type":"result","is_error":false,"result":"partial turn ok"}`,
		claudeResultLine(zhipuQuotaReason()),
	}, "", 1)
	err := runDuplexClaude(t, bin, "hello")
	wantQuotaWindow(t, err, "1308")
}

func TestClaudeCommandDuplexErrorsArray(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Format("2006-01-02 15:04:05")
	bin := fakeClaudeCLI(t, []string{
		claudeErrorsLine([]string{"429 too many requests", "限额将在 " + reset + " 重置 code 1308"}),
	}, "", 1)
	err := runDuplexClaude(t, bin, "hello")
	wantQuotaWindow(t, err, "1308")
}

func TestClaudeCommandDuplexTopLevelErrorMessage(t *testing.T) {
	bin := fakeClaudeCLI(t, []string{
		claudeErrorLine(zhipuQuotaReason()),
	}, "", 1)
	err := runDuplexClaude(t, bin, "hello")
	wantQuotaWindow(t, err, "1308")
}

// --- long errors: display bounding must not drop classification facts ---

func TestClaudeCommandLongErrorKeepsClassificationAndReset(t *testing.T) {
	// The classification facts sit BEFORE ~18KB of display filler: a
	// presentation tail cut alone would lose them; classification must run on
	// the full evidence, while the diagnostic stays bounded and single-line.
	padding := strings.Repeat("上游返回了大段诊断文本。", 900)
	longReason := zhipuQuotaReason() + padding
	line := claudeResultLine(longReason)
	duplex := fakeClaudeCLI(t, []string{line}, "", 1)
	err := runDuplexClaude(t, duplex, "hello")
	diagnosticShape(t, err)
	wantQuotaWindow(t, err, "")

	single := fakeClaudeCLI(t, []string{line}, "", 1)
	_, err = runSingleShotClaude(t, single)
	diagnosticShape(t, err)
	wantQuotaWindow(t, err, "")
}

// --- negatives: ordinary output never triggers failover ---

func TestClaudeCommandOrdinaryOutputNeverFailsOver(t *testing.T) {
	t.Run("success exit zero single shot", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"clean review"}]}}`,
			`{"type":"result","is_error":false,"result":"clean review done"}`,
		}, "", 0)
		out, err := runSingleShotClaude(t, bin)
		if err != nil {
			t.Fatalf("success run failed: %v", err)
		}
		if out != "clean review done" {
			t.Fatalf("extracted text = %q, want the result text", out)
		}
	})
	t.Run("success exit zero duplex", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"result","is_error":false,"result":"done"}`,
		}, "", 0)
		if err := runDuplexClaude(t, bin, "hello"); err != nil {
			t.Fatalf("success duplex run failed: %v", err)
		}
	})
	t.Run("assistant mentions 429 exit one", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"日志里出现了 429，我继续完成了审查"}]}}`,
			`{"type":"result","is_error":false,"result":"审查完成，日志中提到 429"}`,
		}, "", 1)
		_, err := runSingleShotClaude(t, bin)
		if err == nil {
			t.Fatalf("non-zero exit must fail the run")
		}
		wantNoFailover(t, err)
	})
	t.Run("tool_result mentions 429 exit one", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"curl: (22) 429 rate limited"}]}}`,
			`{"type":"result","is_error":false,"result":"tool loop finished, saw 429 upstream"}`,
		}, "", 1)
		_, err := runSingleShotClaude(t, bin)
		if err == nil {
			t.Fatalf("non-zero exit must fail the run")
		}
		wantNoFailover(t, err)
	})
	t.Run("duplex ordinary lines then success exit zero", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"saw 429 in a log line"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"429 from a probe"}]}}`,
			`{"type":"result","is_error":false,"result":"done"}`,
		}, "", 0)
		if err := runDuplexClaude(t, bin, "hello"); err != nil {
			t.Fatalf("ordinary output must not fail the run: %v", err)
		}
	})
}

// --- precedence: explicit stderr refusals win over stdout rate limiting ---

func TestClaudeCommandStderrRefusalKeepsPriority(t *testing.T) {
	stdout := claudeResultLine(zhipuQuotaReason())
	stderr := "Error: 401 Unauthorized: invalid api key\n"
	t.Run("single shot", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{stdout}, stderr, 1)
		_, err := runSingleShotClaude(t, bin)
		if err == nil {
			t.Fatalf("non-zero exit must fail the run")
		}
		if !strings.Contains(err.Error(), "401") {
			t.Fatalf("diagnostic %q lost the stderr refusal", err)
		}
		wantNoFailover(t, err)
	})
	t.Run("duplex", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{stdout}, stderr, 1)
		err := runDuplexClaude(t, bin, "hello")
		if err == nil {
			t.Fatalf("non-zero exit must fail the run")
		}
		if !strings.Contains(err.Error(), "401") {
			t.Fatalf("diagnostic %q lost the stderr refusal", err)
		}
		wantNoFailover(t, err)
	})
}

// --- billing and transient classes keep their existing policy ---

func TestClaudeCommandBillingAndTransientClasses(t *testing.T) {
	t.Run("billing fails over without wait", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"result","is_error":true,"result":"API Error: billing_hard_limit_reached, insufficient balance"}`,
		}, "", 1)
		err := runDuplexClaude(t, bin, "hello")
		check := wantFailover(t, err)
		check("billing", false)
	})
	t.Run("5xx transient fails over waitable duplex", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"result","is_error":true,"result":"API Error: 529 overloaded_error, upstream temporarily overloaded"}`,
		}, "", 1)
		err := runDuplexClaude(t, bin, "hello")
		check := wantFailover(t, err)
		check("transient", true)
	})
	t.Run("5xx transient single shot", func(t *testing.T) {
		bin := fakeClaudeCLI(t, []string{
			`{"type":"result","is_error":true,"result":"API Error: 529 overloaded_error"}`,
		}, "", 1)
		_, err := runSingleShotClaude(t, bin)
		check := wantFailover(t, err)
		check("transient", true)
	})
}

// --- credential redaction: known repro shapes through both entries and both
// structured sources ---
//
// Synthetic credentials only. The table keeps the existing comparison shapes
// and adds the tracked decode-layer repros (real tab, literal backslash-t, a
// re-marshalled embedded api_key object, X"token\t…, seventh-round odd
// quotes with a literal \n in front of a "Bearer" value) — not an exhaustive
// decode sweep. The 429/1308 facts and the reset time sit BEFORE the
// suspicious fragment so neither display bounding nor a decode round-trip
// can drop the classification evidence.

func TestClaudeCommandCredentialRedactionBoundedSingleLine(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Format("2006-01-02 15:04:05")
	facts := "429 已达到用量上限 限额将在 " + reset + " 重置 code 1308 "
	// Marshal a plain JSON string so the wire form re-serializes it.
	remarshalled, marshalErr := json.Marshal(`{"api_key":"SYNTHKEY0123456789abcdef"}`)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	shapes := []struct {
		name   string
		reason string
		secret string
	}{
		// Existing comparison shapes.
		{
			// JSON-serialized api_key inside the structured error field.
			name:   "serialized api key",
			reason: facts + `{"error":{"api_key":"SYNTHKEY0123456789abcdef","code":1308}}`,
			secret: "SYNTHKEY0123456789abcdef",
		},
		{
			// The embedded api_key object text produced by json.Marshal itself,
			// so the wire form is a re-serialization of it.
			name:   "remarshalled api key object",
			reason: facts + string(remarshalled),
			secret: "SYNTHKEY0123456789abcdef",
		},
		{
			// Quote concatenation: the decoded evidence carries quote-adjacent
			// credential shapes whose serialization differs from the decoded
			// text (F3-style layer mismatch).
			name:   "quote concatenation",
			reason: facts + ` "secret" \n"Bearer"SYNTH0123456789`,
			secret: "SYNTH0123456789",
		},
		{
			// Synthetic separators around a bearer-shaped token.
			name:   "synthetic separator",
			reason: facts + `Bearer=SYNTHSEP9123456789//quota`,
			secret: "SYNTHSEP9123456789",
		},
		// Decode-layer repros.
		{
			name:   "real tab separator",
			reason: facts + "Bearer\tSYNTHTAB0123456789",
			secret: "SYNTHTAB0123456789",
		},
		{
			name:   "text backslash t",
			reason: facts + `Bearer\tSYNTHBST0123456789`,
			secret: "SYNTHBST0123456789",
		},
		{
			name:   "quoted token with tab",
			reason: facts + `X"token\tSYNTHQTK0123456789"`,
			secret: "SYNTHQTK0123456789",
		},
		{
			// Seventh-round repro: a single leading quote and a literal
			// \\n token (two backslashes before n) in front of a
			// "Bearer" value.
			name:   "odd quotes before bearer value",
			reason: facts + `" "secret" \\n"Bearer"SYNTHODD0123456789`,
			secret: "SYNTHODD0123456789",
		},
		{
			// Command-level repro: an adjacent credential label ("Access
			// token") used to match the wider keyword pattern first with
			// "Bearer" consumed as its value, leaving the real credential
			// in plain text. A bare Bearer value must be protected before
			// the wider pattern runs.
			name:   "auth token label before bearer",
			reason: facts + "Access token: Bearer SYNTHNORMAL12345",
			secret: "SYNTHNORMAL12345",
		},
		{
			// Command-level repro: a literal backslash-n right after the
			// Bearer keyword and a space before the token — the decode-layer
			// write-back re-emits the two-character \n sequence with space
			// delimiters, so the plain text secretPattern must still catch
			// the token on both command entries.
			name:   "bearer literal backslash n space",
			reason: facts + `Authorization: Bearer\n SYNTHETIC123456`,
			secret: "SYNTHETIC123456",
		},
	}
	sources := []struct {
		name string
		line func(string) string
	}{
		{"result", claudeResultLine},
		{"error message", claudeErrorLine},
	}
	for _, src := range sources {
		for _, shape := range shapes {
			for _, dir := range []string{"single shot", "duplex"} {
				t.Run(src.name+"/"+shape.name+"/"+dir, func(t *testing.T) {
					bin := fakeClaudeCLI(t, []string{src.line(shape.reason)}, "", 1)
					var err error
					if dir == "single shot" {
						_, err = runSingleShotClaude(t, bin)
					} else {
						err = runDuplexClaude(t, bin, "hello")
					}
					wantQuotaWindow(t, err, "")
					msg := diagnosticShape(t, err, shape.secret)
					if !strings.Contains(msg, "[redacted]") {
						t.Fatalf("diagnostic %q did not redact the credential shape", msg)
					}
				})
			}
		}
	}
}

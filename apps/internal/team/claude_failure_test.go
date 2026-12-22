package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeClaudeStreamScript writes an executable named "claude" (so the real
// session path injects stream-json parsing) that counts invocations and
// prints the given stdout/stderr before exiting with exitCode.
func writeClaudeStreamScript(t *testing.T, dir, stdout, stderr string, exitCode int) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stdoutPath := filepath.Join(dir, "claude.stdout")
	stderrPath := filepath.Join(dir, "claude.stderr")
	countPath := filepath.Join(dir, "claude.count")
	if err := os.WriteFile(stdoutPath, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrPath, []byte(stderr), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "claude")
	argvPath := filepath.Join(dir, "claude.argv")
	body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" >> %q
echo x >> %q
cat %q
cat %q >&2
exit %d
`, argvPath, countPath, stdoutPath, stderrPath, exitCode)
	publishScript(t, script, []byte(body))
	return script
}

// claudeStreamScriptArgv returns the arguments the fake claude actually
// received on its last invocation, so tests can verify the session path's
// stream-json injection in the real command wiring.
func claudeStreamScriptArgv(t *testing.T, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "claude.argv"))
	if err != nil {
		t.Fatalf("expected recorded child argv: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func claudeStreamScriptCount(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "claude.count"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "x")
}

func claudeResultErrorLine(result string) string {
	raw, _ := json.Marshal(map[string]any{
		"type":     "result",
		"subtype":  "success",
		"is_error": true,
		"result":   result,
	})
	return string(raw) + "\n"
}

func claudeZhipu1308Result(reset time.Time) string {
	return fmt.Sprintf(`API Error: 429 {"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 %s 重置。"}`, reset.Format("2006-01-02 15:04:05"))
}

func runDirectClaudeExtracted(t *testing.T, script string, rawArgv []string) (string, error) {
	t.Helper()
	ex := newClaudeStreamExtractor()
	_, err := runModelCommandWithStdout(context.Background(), []string{script}, rawArgv, filepath.Dir(script), "", nil, ex, nil, nil, nil)
	return ex.Text(), err
}

// A claude reviewer whose stream-json result reports is_error:true with a
// Zhipu 429/1308 quota window on stdout (empty stderr) must fail over to
// reviewer_fallbacks, persist the shared cooldown with the real cause, and
// let a later run skip the cooled primary directly.
func TestReviewerClaudeStreamQuotaErrorFallsBackAndCoolsDown(t *testing.T) {
	repo, bin, _ := parallelFixture(t)
	runtimeDir := t.TempDir()
	run1Dir := filepath.Join(runtimeDir, "run1")
	run2Dir := filepath.Join(runtimeDir, "run2")
	for _, d := range []string{run1Dir, run2Dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	primaryDir := filepath.Join(bin, "claude-reviewer-primary")
	primaryScript := writeClaudeStreamScript(t, primaryDir, claudeResultErrorLine(claudeZhipu1308Result(resetAt)), "", 1)
	primaryArgv := []string{primaryScript, "-p", "--model", "glm-5.3"}

	fallbackRev1 := fakeModelIn(t, bin, "rev-fb1", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via claude reviewer fallback"}}`,
	})
	worker1 := fakeModelIn(t, bin, "worker-rev-claude-1", "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`,
	})
	lead1 := fakeModelIn(t, bin, "lead-rev-claude-1", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
	})
	models1 := protocol.Models{
		Lead:              lead1,
		Worker:            worker1,
		Reviewer:          primaryArgv,
		ReviewerFallbacks: [][]string{fallbackRev1},
		TimeoutSeconds:    30,
	}
	j1 := baseJob(repo)
	j1.Base = headSHA(t, repo)
	j1.Branch = "clickvibe/rev-claude-fb-1"
	j1.Digest = "d-rev-claude-fb-1"
	sink1 := &memSink{repo: repo}

	res1, err := Run(context.Background(), j1, models1, run1Dir, sink1)
	if err != nil {
		t.Fatalf("run1 reviewer fallback failed: %v", err)
	}
	if res1.Status != "ready" {
		t.Fatalf("run1 expected ready, got %+v", res1)
	}
	if n := claudeStreamScriptCount(t, primaryDir); n != 1 {
		t.Fatalf("run1 expected primary claude reviewer invoked once, got %d", n)
	}
	// The session path must actually inject --output-format stream-json
	// --verbose into the argv the claude CLI receives, before the configured
	// arguments — extraction of stdout structured errors only exists because
	// of this wiring.
	childArgv := claudeStreamScriptArgv(t, primaryDir)
	wantPrefix := []string{"--output-format", "stream-json", "--verbose"}
	if len(childArgv) < len(wantPrefix) || !slices.Equal(childArgv[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("claude child argv must start with injected stream flags, got %v", childArgv)
	}
	// The configured arguments must survive verbatim after the injected flags
	// (the session may prepend its own MCP wiring, but never reorder or drop
	// the caller's argv).
	gotTail := childArgv[len(wantPrefix):]
	if !slices.Equal(gotTail[len(gotTail)-len(primaryArgv)+1:], primaryArgv[1:]) {
		t.Fatalf("claude child argv must keep the configured arguments verbatim after the injected flags, got %v want suffix %v", gotTail, primaryArgv[1:])
	}
	if n := invocations(t, bin, "rev-fb1"); n != 1 {
		t.Fatalf("run1 expected fallback reviewer invoked once, got %d", n)
	}
	if !sink1.hasEvent("model_out", "1308") || !sink1.hasEvent("model_out", "429") {
		t.Fatalf("expected extracted upstream cause in model_out log, events=%v", sink1.kinds())
	}

	// Shared cooldown persisted with the real redacted cause and reset time.
	cdPath := filepath.Join(runtimeDir, "model-cooldown.json")
	raw, err := os.ReadFile(cdPath)
	if err != nil {
		t.Fatalf("expected shared cooldown file at %s: %v", cdPath, err)
	}
	entries := map[string]cooldownEntry{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("invalid cooldown JSON: %v", err)
	}
	entry, ok := entries[modelKey(primaryArgv)]
	if !ok {
		t.Fatalf("expected primary reviewer key in cooldown file, got %+v", entries)
	}
	if !entry.Waitable || !strings.Contains(entry.Reason, "429") || !strings.Contains(entry.Reason, "1308") {
		t.Fatalf("cooldown entry must keep waitable upstream cause, got %+v", entry)
	}
	if !entry.Until.Equal(resetAt.Add(cooldownBuffer)) {
		t.Fatalf("cooldown until = %v, want %v", entry.Until, resetAt.Add(cooldownBuffer))
	}

	// Run 2 shares the runtime dir and must skip the cooled claude reviewer.
	fallbackRev2 := fakeModelIn(t, bin, "rev-fb2", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via run2 fallback"}}`,
	})
	worker2 := fakeModelIn(t, bin, "worker-rev-claude-2", "echo change2 > change2.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added second change"}}`,
	})
	lead2 := fakeModelIn(t, bin, "lead-rev-claude-2", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"add second change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w2"],"summary":"please review again"}}`,
	})
	models2 := protocol.Models{
		Lead:              lead2,
		Worker:            worker2,
		Reviewer:          primaryArgv,
		ReviewerFallbacks: [][]string{fallbackRev2},
		TimeoutSeconds:    30,
	}
	j2 := baseJob(repo)
	j2.Base = headSHA(t, repo)
	j2.Branch = "clickvibe/rev-claude-fb-2"
	j2.Digest = "d-rev-claude-fb-2"
	sink2 := &memSink{repo: repo}

	res2, err := Run(context.Background(), j2, models2, run2Dir, sink2)
	if err != nil {
		t.Fatalf("run2 reviewer fallback failed: %v", err)
	}
	if res2.Status != "ready" {
		t.Fatalf("run2 expected ready, got %+v", res2)
	}
	if n := claudeStreamScriptCount(t, primaryDir); n != 1 {
		t.Fatalf("run2 must skip the cooled claude reviewer; total invocations=%d, want 1", n)
	}
	if n := invocations(t, bin, "rev-fb2"); n != 1 {
		t.Fatalf("run2 expected fallback reviewer invoked once, got %d", n)
	}
}

// With no reviewer fallback, the same claude stream-json 429/1308 failure
// must enter the automatic wait at the reset time instead of failing.
func TestReviewerClaudeStreamQuotaErrorWaitsWithoutFallback(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	primaryDir := filepath.Join(bin, "claude-reviewer-wait")
	primaryScript := writeClaudeStreamScript(t, primaryDir, claudeResultErrorLine(claudeZhipu1308Result(resetAt)), "", 1)
	primaryArgv := []string{primaryScript, "-p", "--model", "glm-5.3"}

	worker := fakeModelIn(t, bin, "worker-rev-claude-wait", "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`,
	})
	lead := fakeModelIn(t, bin, "lead-rev-claude-wait", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
	})
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       primaryArgv,
		TimeoutSeconds: 30,
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rev-claude-wait"
	j.Digest = "d-rev-claude-wait"
	sink := &memSink{repo: repo}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	diff := res.RetryAt.Sub(resetAt)
	if res.RetryAt.IsZero() || diff < -5*time.Second || diff > 5*time.Second {
		t.Fatalf("expected RetryAt near %v, got %v", resetAt, res.RetryAt)
	}
	if !strings.Contains(res.Summary, "429") || !strings.Contains(res.Summary, "1308") {
		t.Fatalf("wait summary must keep the upstream cause, got %q", res.Summary)
	}
	if !sink.hasEvent("wait", "") {
		t.Fatalf("wait event must be recorded, events=%v", sink.kinds())
	}
	if n := claudeStreamScriptCount(t, primaryDir); n != 1 {
		t.Fatalf("expected one failed primary claude reviewer round, got %d", n)
	}
}

// A provider marker (429/1308 quota window) at the START of a structured
// error whose remaining bulk exceeds the diagnostic window must still reach
// protocol.ClassifyModelFailure: classification evidence is kept separately
// from the one-line display truncation, within bounded memory.
func TestClaudeStreamFailureMarkerBeforeLongBenignSuffixClassifies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	// The benign suffix dwarfs both evidence windows, so the marker survives
	// only through the retained head evidence.
	result := claudeZhipu1308Result(resetAt) + " " + strings.Repeat("benign padding ", 3*textBound/7)
	script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), claudeResultErrorLine(result), "", 1)
	rawArgv := []string{script, "-p", "--model", "glm-5.3"}

	_, err := runDirectClaudeExtracted(t, script, rawArgv)
	if err == nil {
		t.Fatal("expected command failure")
	}
	mf, ok := modelFailureOf(err)
	if !ok || mf.Kind != protocol.ModelFailureQuotaWindow || !mf.Waitable() || !mf.ShouldFailover() {
		t.Fatalf("marker before long benign suffix must classify: ok=%v failure=%+v err=%v", ok, mf, err)
	}
	if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
		t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
	}
	// The displayed diagnostic stays one bounded line, and the upstream
	// provider cause stays visibly present at its start even though the
	// classification saw the full evidence.
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r\t") {
		t.Fatalf("displayed diagnostic must stay single-line, got %q", msg)
	}
	if len(msg) > textBound+200 {
		t.Fatalf("displayed diagnostic must stay bounded, got %d bytes", len(msg))
	}
	if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
		t.Fatalf("displayed diagnostic must visibly retain the upstream cause before a long benign suffix, got %q", msg)
	}
	if !strings.Contains(msg, "exit status 1") {
		t.Fatalf("displayed diagnostic must keep the trailing exit context, got %q", msg)
	}
}

// The extracted stdout failure enters the command diagnostic after redaction
// and tail bounding, and still classifies/parses the Zhipu reset time.
func TestClaudeStreamFailureDiagnosticsRedactedAndBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	secret := "ghp_SuperSecretToken1234567890"
	result := strings.Repeat("padding noise ", 2000) + " " + claudeZhipu1308Result(resetAt) + " token=" + secret
	script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), claudeResultErrorLine(result), "", 1)
	rawArgv := []string{script, "-p", "--model", "glm-5.3"}

	_, err := runDirectClaudeExtracted(t, script, rawArgv)
	if err == nil {
		t.Fatal("expected command failure")
	}
	mf, ok := modelFailureOf(err)
	if !ok || mf.Kind != protocol.ModelFailureQuotaWindow || !mf.Waitable() || !mf.ShouldFailover() {
		t.Fatalf("expected waitable quota window failure, got ok=%v failure=%+v err=%v", ok, mf, err)
	}
	if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
		t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
	}
	msg := err.Error()
	if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
		t.Fatalf("diagnostic must include redacted upstream reason, got %q", msg)
	}
	if strings.Contains(msg, secret) || !strings.Contains(msg, "[redacted]") {
		t.Fatalf("diagnostic must redact credential, got %q", msg)
	}
	if len(msg) > textBound+200 {
		t.Fatalf("diagnostic must stay bounded, got %d bytes", len(msg))
	}
}

// A permanent refusal or billing stop on stderr keeps precedence over a
// retryable stdout stream-json error.
func TestClaudeStreamFailureStderrPermanentPrecedence(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	stdout := claudeResultErrorLine(claudeZhipu1308Result(resetAt))

	t.Run("auth refusal wins over stdout quota window", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), stdout, "Error: 401 invalid api key\n", 1)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		_, err := runDirectClaudeExtracted(t, script, rawArgv)
		if err == nil {
			t.Fatal("expected command failure")
		}
		if _, ok := modelFailureOf(err); ok {
			t.Fatalf("auth refusal must not become a failover model failure: %v", err)
		}
		if protocol.IsTransient(err) {
			t.Fatalf("auth refusal must not be transient: %v", err)
		}
		if !strings.Contains(err.Error(), "invalid api key") {
			t.Fatalf("stderr refusal must stay in diagnostic: %q", err.Error())
		}
	})

	t.Run("billing wins over stdout quota window", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), stdout, "error: insufficient_quota: billing hard limit reached\n", 1)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		_, err := runDirectClaudeExtracted(t, script, rawArgv)
		if err == nil {
			t.Fatal("expected command failure")
		}
		mf, ok := modelFailureOf(err)
		if !ok || mf.Kind != protocol.ModelFailureBilling {
			t.Fatalf("billing must win over stdout quota window: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if !mf.ShouldFailover() || mf.Waitable() || protocol.IsTransient(err) {
			t.Fatalf("billing must fail over but never auto-wait: %+v err=%v", mf, err)
		}
		if !strings.Contains(err.Error(), "insufficient_quota") {
			t.Fatalf("stderr refusal must stay in diagnostic: %q", err.Error())
		}
	})
}

// Ordinary stream-json assistant/tool_result content mentioning 429 or rate
// limits is never classified as a model failure, and plain non-stream stdout
// is never failure evidence: only structured stream errors and stderr
// diagnostics reach the classifier.
func TestClaudeStreamOrdinaryOutputNotClassifiedAsFailure(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"The spec discusses 429 rate limit and error 1308 handling."}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"API Error: 429 rate limit; tool-blob-must-not-leak"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"Review complete; noted 429 handling."}`,
	}
	stream := strings.Join(lines, "\n") + "\n"

	t.Run("non-zero exit with only ordinary events", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), stream, "", 1)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		_, err := runDirectClaudeExtracted(t, script, rawArgv)
		if err == nil {
			t.Fatal("expected non-zero exit error")
		}
		if _, ok := modelFailureOf(err); ok {
			t.Fatalf("ordinary stream output must not become a model failure: %v", err)
		}
		if protocol.IsTransient(err) {
			t.Fatalf("ordinary stream output must not be transient: %v", err)
		}
		msg := err.Error()
		for _, forbidden := range []string{"429", "1308", "rate limit", "API Error", "tool-blob-must-not-leak"} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("ordinary stream text %q leaked into diagnostic: %q", forbidden, msg)
			}
		}
		if !strings.Contains(msg, "exit status 1") {
			t.Fatalf("expected bare exit status diagnostic, got %q", msg)
		}
	})

	t.Run("normal completion keeps ordinary result", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), stream, "", 0)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		ex := newClaudeStreamExtractor()
		_, err := runModelCommandWithStdout(context.Background(), []string{script}, rawArgv, filepath.Dir(script), "", nil, ex, nil, nil, nil)
		if err != nil {
			t.Fatalf("normal completion must succeed, got %v", err)
		}
		if got := ex.Text(); got != "Review complete; noted 429 handling." {
			t.Fatalf("expected clean result text, got %q", got)
		}
		if got := ex.FailureText(); got != "" {
			t.Fatalf("normal stream output must not produce failure text, got %q", got)
		}
	})

	t.Run("plain non-stream stdout is never classified, plain stderr still is", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		plainErr := "API Error: 429 rate_limit_error\n"
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), plainErr, "", 1)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		_, err := runDirectClaudeExtracted(t, script, rawArgv)
		if err == nil {
			t.Fatal("expected command failure")
		}
		if _, ok := modelFailureOf(err); ok {
			t.Fatalf("plain stdout text must not become a model failure: %v", err)
		}
		if protocol.IsTransient(err) {
			t.Fatalf("plain stdout text must not be transient: %v", err)
		}
		// The same CLI error line on stderr keeps the existing stderr path.
		dir2 := t.TempDir()
		script2 := writeClaudeStreamScript(t, filepath.Join(dir2, "claude"), "", plainErr, 1)
		rawArgv2 := []string{script2, "-p", "--model", "glm-5.3"}
		_, err2 := runDirectClaudeExtracted(t, script2, rawArgv2)
		if err2 == nil {
			t.Fatal("expected command failure")
		}
		if mf, ok := modelFailureOf(err2); !ok || mf.Kind != protocol.ModelFailureRateLimit {
			t.Fatalf("plain stderr error line must still classify: ok=%v failure=%+v err=%v", ok, mf, err2)
		}
	})
}

// Redaction must happen BEFORE every truncation, so a credential that a cut
// splits can never leak its kept suffix: after the cut the matching keyword
// is gone and a post-cut redactor sees only the value fragment.
func TestClaudeStreamFailureRedactsBeforeTruncation(t *testing.T) {
	t.Parallel()
	secret := "ghp_StraddledSecretValue9876543210abcdef"
	// A suffix of the value long enough that a leaked fragment is unmistakable.
	leakedSuffix := secret[len(secret)-24:]

	t.Run("stream result token survives head and tail evidence cuts", func(t *testing.T) {
		t.Parallel()
		ex := newClaudeStreamExtractor()
		// The token value sits exactly across the textBound tail boundary.
		pad := textBound - 10
		result := strings.Repeat("p", pad) + " API Error: 429 token=" + secret
		_, _ = ex.Write([]byte(claudeResultErrorLine(result)))
		got := ex.FailureText()
		if got == "" {
			t.Fatal("expected failure text")
		}
		if strings.Contains(got, leakedSuffix) {
			t.Fatalf("cut-straddling credential suffix leaked: %q", got)
		}
		if !strings.Contains(got, "[redacted]") || !strings.Contains(got, "429") {
			t.Fatalf("expected redacted rate-limit cause, got %q", got)
		}
	})

	t.Run("stream result token straddles the boundedTail drop point", func(t *testing.T) {
		t.Parallel()
		ex := newClaudeStreamExtractor()
		// The token starts well before the boundedTail head-drop boundary.
		pad := textBound + 40
		result := strings.Repeat("p", pad) + " API Error: 429 token=" + secret
		_, _ = ex.Write([]byte(claudeResultErrorLine(result)))
		got := ex.FailureText()
		if strings.Contains(got, leakedSuffix) {
			t.Fatalf("drop-point straddling credential suffix leaked: %q", got)
		}
		if !strings.Contains(got, "[redacted]") {
			t.Fatalf("expected redacted cause, got %q", got)
		}
	})

	t.Run("raw wrapper output keeps its Text() contract, no failure text", func(t *testing.T) {
		t.Parallel()
		ex := newClaudeStreamExtractor()
		// A non-JSON line longer than maxClaudeRawFallback is truncated at the
		// cap, but the kept part is verbatim normal model output — never
		// redacted, and never fed to failure classification.
		pad := maxClaudeRawFallback - 30
		line := strings.Repeat("p", pad) + " API Error: 429 token=" + secret + "\n"
		_, _ = ex.Write([]byte(line))
		got := ex.Text()
		if !strings.HasPrefix(got, strings.Repeat("p", 10)) || len(got) > maxClaudeRawFallback {
			t.Fatalf("raw wrapper Text() must stay verbatim and bounded, got %d bytes", len(got))
		}
		if got := ex.FailureText(); got != "" {
			t.Fatalf("raw wrapper output must not become failure evidence, got %q", got)
		}
	})

	t.Run("command diagnostic stays redacted across the tail cut", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
		// The token value lands across the tail of the combined cause: even
		// then the displayed diagnostic must not keep the value's suffix.
		result := strings.Repeat("q", textBound-10) + " " + claudeZhipu1308Result(resetAt) + " token=" + secret
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), claudeResultErrorLine(result), "", 1)
		rawArgv := []string{script, "-p", "--model", "glm-5.3"}
		_, err := runDirectClaudeExtracted(t, script, rawArgv)
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, leakedSuffix) {
			t.Fatalf("diagnostic leaked cut-straddling credential suffix: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") || !strings.Contains(msg, "1308") {
			t.Fatalf("expected redacted 1308 cause, got %q", msg)
		}
		if mf, ok := modelFailureOf(err); !ok || !mf.Waitable() {
			t.Fatalf("cut-straddling credential must not break classification: ok=%v failure=%+v", ok, mf)
		}
	})
}

// The real session wiring taps the extractor's stdout before it reaches the
// command runner: the launch capture wraps it first, and the progress tap
// can wrap it again. A structured stdout failure must still reach the
// diagnostic and the classifier through those wrappers. Regression: the
// taps hid the failure text, so a stream-json 429/1308 run failed with a
// bare exit status and never entered wait or failover.
func TestClaudeStreamFailureThroughStdoutTaps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), claudeResultErrorLine(claudeZhipu1308Result(resetAt)), "", 1)
	rawArgv := []string{script, "-p", "--model", "glm-5.3"}
	capture := newLaunchCapture(nil, LaunchIdent{Session: "s", Member: "m", Launch: 1, Attempt: 1})
	taps := map[string]func(io.Writer) io.Writer{
		"launch-tap": func(w io.Writer) io.Writer {
			return &tappedLaunchWriter{w: w, cap: capture, stream: "stdout"}
		},
		"progress-tap": func(w io.Writer) io.Writer {
			return &tappedWriter{w: w, tap: func() {}}
		},
		"both-taps": func(w io.Writer) io.Writer {
			return &tappedWriter{w: &tappedLaunchWriter{w: w, cap: capture, stream: "stdout"}, tap: func() {}}
		},
	}
	for name, wrap := range taps {
		t.Run(name, func(t *testing.T) {
			ex := newClaudeStreamExtractor()
			_, err := runModelCommandWithStdout(context.Background(), []string{script}, rawArgv, filepath.Dir(script), "", nil, wrap(ex), nil, nil, nil)
			if err == nil {
				t.Fatal("expected command failure")
			}
			mf, ok := modelFailureOf(err)
			if !ok || mf.Kind != protocol.ModelFailureQuotaWindow || !mf.Waitable() {
				t.Fatalf("structured failure must classify through the stdout tap: ok=%v failure=%+v err=%v", ok, mf, err)
			}
			if msg := err.Error(); !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") || !strings.Contains(msg, "exit status 1") {
				t.Fatalf("display must keep the cause and exit context, got %q", msg)
			}
		})
	}
}

// Without a structured stdout failure the stderr-only diagnostic keeps the
// same full textBound budget it had before the structured path existed;
// the smaller textBound/4 slice is reserved for the structured display.
func TestStderrOnlyDiagnosticKeepsFullTextBound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := "LASTERRMARKER"
	stderr := strings.Repeat("x", textBound) + "\n" + marker
	script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), "", stderr, 1)
	rawArgv := []string{script, "-p", "--model", "glm-5.3"}
	_, err := runModelCommandWithStdout(context.Background(), []string{script}, rawArgv, filepath.Dir(script), "", nil, newClaudeStreamExtractor(), nil, nil, nil)
	if err == nil {
		t.Fatal("expected command failure")
	}
	msg := err.Error()
	if !strings.HasSuffix(msg, marker) {
		t.Fatalf("stderr diagnostic must keep the tail, got %q", msg)
	}
	if len(msg) <= textBound {
		t.Fatalf("stderr-only diagnostic lost the full textBound budget (got %d bytes)", len(msg))
	}
}

// A tab-separated Bearer credential must be redacted on BOTH failure paths
// while redaction still happens before any diagnostic truncation.
// Regression: the secret pattern only matched ASCII-space separators, so a
// tab between "Bearer" and the token survived redactSecrets; flattenLine
// then normalized the tab into a space but never re-redacted, leaking the
// credential in the final one-line diagnostic.
func TestTabSeparatedBearerRedactedInDiagnostics(t *testing.T) {
	t.Parallel()
	secret := "sk-abc123SECRET456"
	tabBearer := func() string { return "Authorization: Bearer\t" + secret }
	t.Run("stderr-only", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), "", "auth error: "+tabBearer()+"\n", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := flattenLine(err.Error())
		if strings.Contains(msg, secret) {
			t.Fatalf("tab-separated Bearer token leaked via stderr path: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Fatalf("stderr diagnostic must show the redacted cause, got %q", msg)
		}
	})
	t.Run("claude-structured-stdout", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
		line := claudeResultErrorLine(claudeZhipu1308Result(resetAt) + " " + tabBearer())
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := flattenLine(err.Error())
		if strings.Contains(msg, secret) {
			t.Fatalf("tab-separated Bearer token leaked via structured stdout path: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") || !strings.Contains(msg, "1308") {
			t.Fatalf("structured diagnostic must keep the redacted real cause, got %q", msg)
		}
		if mf, ok := modelFailureOf(err); !ok || !mf.Waitable() {
			t.Fatalf("redaction must not break classification: ok=%v failure=%+v", ok, mf)
		}
	})
}

// Nested structured JSON error fields (objects/arrays/strings) must be decoded
// before the shared sanitizer sees them, so JSON-escaped whitespace such as
// \t or \u0009 between "Bearer" and a synthetic token cannot bypass redaction
// and leak through the command diagnostic. Regression: claudeRawJSONText
// compacted nested objects with json.Compact, preserving JSON escapes, so the
// shared separator regex saw a literal backslash+t instead of whitespace.
func TestNestedClaudeStructuredErrorRedactsEscapedWhitespace(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	reason := claudeZhipu1308Result(resetAt)

	assertRedactedFailure := func(t *testing.T, line string, secrets ...string) {
		t.Helper()
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		for _, secret := range secrets {
			if strings.Contains(msg, secret) {
				t.Fatalf("escaped-whitespace credential leaked into diagnostic: %q", msg)
			}
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Fatalf("diagnostic must show the redacted cause, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("diagnostic must keep the visible provider reason, got %q", msg)
		}
		if strings.ContainsAny(msg, "\n\r\t") {
			t.Fatalf("displayed diagnostic must stay single-line, got %q", msg)
		}
		if len(msg) > textBound+200 {
			t.Fatalf("diagnostic must stay bounded, got %d bytes", len(msg))
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() || mf.Kind != protocol.ModelFailureQuotaWindow {
			t.Fatalf("escaped-whitespace redaction must keep classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("top-level error nested message escaped tab", func(t *testing.T) {
		t.Parallel()
		secret := "sk-nestedTopLevelSECRET111"
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": reason + " Authorization: Bearer\t" + secret,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRedactedFailure(t, string(raw)+"\n", secret)
	})

	t.Run("nested array objects escaped unicode tab and newline", func(t *testing.T) {
		t.Parallel()
		secretTab := "sk-arrayUnicodeTabSECRET222"
		secretNL := "sk-arrayNewlineSECRET333"
		reasonJSON, err := json.Marshal(reason)
		if err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"error","error":{"errors":[{"message":%s},{"message":"Authorization: Bearer\u0009%s"},{"message":"token\n%s"}]}}`+"\n", reasonJSON, secretTab, secretNL)
		assertRedactedFailure(t, line, secretTab, secretNL)
	})

	t.Run("result event nested error object escaped tab", func(t *testing.T) {
		t.Parallel()
		secret := "sk-resultNestedErrorSECRET444"
		raw, err := json.Marshal(map[string]any{
			"type":     "result",
			"is_error": true,
			"result":   reason,
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": "Authorization: Bearer\t" + secret,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRedactedFailure(t, string(raw)+"\n", secret)
	})

	t.Run("result string with serialized JSON escaped tab", func(t *testing.T) {
		t.Parallel()
		secret := "sk-resultEmbeddedJSONSECRET555"
		inner, err := json.Marshal(map[string]any{
			"code":    "1308",
			"message": "Authorization: Bearer\t" + secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		line := claudeResultErrorLine(reason + " " + string(inner))
		assertRedactedFailure(t, line, secret)
	})
}

// TestNestedClaudeStructuredErrorRedactsSerializedJSONString is the review
// finding F3 reproducer: an upstream error body carries a JSON object text
// that was itself serialized once as a JSON string, so after the stream line
// is decoded the diagnostic text still contains backslash-escaped quotes
// (\"api_key\":\"...\"). The separator before the credential value is then not
// plain punctuation, and a separator-class patch alone would be an
// escape-specific fix: the structured error text must be normalized (JSON
// string fragments decoded) before the shared redactor runs, for both
// structured entrypoints (is_error result string, top-level error object).
func TestNestedClaudeStructuredErrorRedactsSerializedJSONString(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	reason := claudeZhipu1308Result(resetAt)
	// The exact serialized reproducer: object text marshaled once as a JSON
	// string, so real backslash-escaped quotes survive into the decoded text.
	objectText := `{"api_key":"SYNTHETICcredential987"}`
	encoded, err := json.Marshal(objectText)
	if err != nil {
		t.Fatal(err)
	}
	resultText := reason + " API Error: 429 " + string(encoded)

	assertRedacted := func(t *testing.T, line string) {
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, "SYNTHETICcredential987") {
			t.Fatalf("serialized-JSON api_key leaked into diagnostic: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Fatalf("diagnostic must show the redacted api_key, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("diagnostic must keep the visible provider reason, got %q", msg)
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() {
			t.Fatalf("serialized-JSON normalization must keep classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("is_error result string", func(t *testing.T) {
		t.Parallel()
		assertRedacted(t, claudeResultErrorLine(resultText))
	})

	t.Run("top-level error message string", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": resultText,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRedacted(t, string(raw)+"\n")
	})
}

// TestDeeplyNestedSerializedCredentialRedacts is the revision reproducer for
// the fixed 3-pass cap: a payload serialized as a JSON string four or more
// times left partially normalized text (escapes still present) at the point
// where redactSecrets ran, so the api_key separator stayed escaped and the
// value leaked into the diagnostic. Both structured entrypoints are covered;
// normalization now runs to a fixpoint (every changing pass strictly reduces
// the escapes inside quoted fragments), so any depth resolves before
// redaction.
func TestDeeplyNestedSerializedCredentialRedacts(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	reason := claudeZhipu1308Result(resetAt)
	payload := `{"api_key":"SYNTHETICcredential987"}`
	for pass := 0; pass < 4; pass++ {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		payload = string(encoded)
	}
	resultText := reason + " API Error: 429 " + payload

	assertRedacted := func(t *testing.T, line string) {
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, "SYNTHETICcredential987") {
			t.Fatalf("4x-serialized api_key leaked into diagnostic: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Fatalf("diagnostic must show the redacted api_key, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("diagnostic must keep the visible provider reason, got %q", msg)
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() {
			t.Fatalf("deep normalization must keep classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("is_error result string", func(t *testing.T) {
		t.Parallel()
		assertRedacted(t, claudeResultErrorLine(resultText))
	})

	t.Run("top-level error message string", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": resultText,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRedacted(t, string(raw)+"\n")
	})
}

// TestAmbiguousEncodedFragmentFailsClosed covers ambiguous escaped fragments:
// an unclosed quoted region (or a quoted token with invalid escapes) may hide
// the credential separator and, via its quote pairing, swallow a later valid
// encoded credential. Such text used to pass verbatim to redactSecrets, whose
// separator pattern cannot match escaped quotes, so the value leaked. The
// ambiguous bytes now fail closed behind [unresolved-encoded-text] while the
// provider evidence before them (429/1308, reset time) still reaches the user
// and the classifier.
func TestAmbiguousEncodedFragmentFailsClosed(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	reason := claudeZhipu1308Result(resetAt)
	serialized, err := json.Marshal(`{"api_key":"SYNTHETICambiguous123"}`)
	if err != nil {
		t.Fatal(err)
	}

	assertFailClosed := func(t *testing.T, line string) {
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, "SYNTHETICambiguous123") {
			t.Fatalf("credential behind ambiguous encoded fragment leaked: %q", msg)
		}
		if !strings.Contains(msg, claudeUnresolvedEncoding) {
			t.Fatalf("ambiguous fragment must fail closed, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("evidence before the ambiguous fragment must survive, got %q", msg)
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() {
			t.Fatalf("fail-closed display must keep classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("unclosed quoted region swallows serialized credential", func(t *testing.T) {
		t.Parallel()
		// The opening quote never closes (the trailing \" is an escape), so
		// the whole encoded tail — credential included — is one unresolved
		// region whose escaped quotes defeat the redactor's separator.
		text := reason + " stream broke \"mid-line \\ " + `\"api_key\": \"SYNTHETICambiguous123\"`
		assertFailClosed(t, claudeResultErrorLine(text))
	})

	t.Run("malformed escaped token adjacent to serialized credential", func(t *testing.T) {
		t.Parallel()
		// A closed token with invalid escapes is itself ambiguous; the whole
		// remainder after it — including the valid serialized credential — is
		// potentially credential-bearing (the broken pairing may have dropped
		// a label) and is discarded behind the placeholder.
		text := reason + ` 429 corrupt "bad \uZZ escape" token ` + string(serialized)
		assertFailClosed(t, claudeResultErrorLine(text))
	})
}

// TestClaudeDecodeJSONStringsPreservesPlainQuoting pins the normalization
// contract at the function level: unescaped quoted tokens are not rewritten
// (quotes stay, provider wording intact) even when another fragment in the
// same text decodes, while escaped serialized fragments decode so the shared
// redactor sees real separators.
func TestClaudeDecodeJSONStringsPreservesPlainQuoting(t *testing.T) {
	t.Parallel()
	serialized, err := json.Marshal(`{"api_key":"SYNTHETICplain999"}`)
	if err != nil {
		t.Fatal(err)
	}
	in := `429 quota "usage cap reached" then ` + string(serialized)
	out := redactSecrets(claudeDecodeJSONStrings(in))
	if !strings.Contains(out, `"usage cap reached"`) {
		t.Fatalf("plain quoted evidence must keep its quotes, got %q", out)
	}
	if strings.Contains(out, "SYNTHETICplain999") {
		t.Fatalf("serialized credential must decode and redact, got %q", out)
	}
	if !strings.Contains(out, "[redacted]") {
		t.Fatalf("redaction must match after normalization, got %q", out)
	}
}

// TestBoundaryMalformedEscapeDropsCredentialRemainder reproduces the boundary
// of fail-closed handling: in `API Error: 429 "\q {\"api_key\":"SECRET"}"` the
// invalid \q escape makes the scanner close the token at the RAW quote before
// the credential, so the label lands inside the ambiguous token while the
// value survives as plain bytes in the remainder — the redactor can no longer
// match it. Both command-level entrypoints (is_error result string and
// top-level error message) must discard the whole remainder after the
// ambiguity behind the placeholder, keep the provider evidence before it, and
// preserve waitable classification.
func TestBoundaryMalformedEscapeDropsCredentialRemainder(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	// The literal boundary payload (raw quote closes the malformed token right
	// before the credential value):
	boundary := `"\q {\"api_key\":"` + "SYNTHETICboundary987" + `"}"`
	full := claudeZhipu1308Result(resetAt) + " " + boundary

	assertBoundary := func(t *testing.T, line string) {
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, "SYNTHETICboundary987") {
			t.Fatalf("credential remainder after malformed escaped token leaked: %q", msg)
		}
		if !strings.Contains(msg, claudeUnresolvedEncoding) {
			t.Fatalf("boundary remainder must fail closed, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("provider evidence before the boundary must survive, got %q", msg)
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() {
			t.Fatalf("boundary display must keep classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("is_error result string", func(t *testing.T) {
		t.Parallel()
		assertBoundary(t, claudeResultErrorLine(full))
	})

	t.Run("top-level error message string", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": full,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertBoundary(t, string(raw)+"\n")
	})
}

// TestClaudeDecodeGluePreservesKeywordBoundary covers the open finding: the
// quote-removing decode of an embedded serialized JSON string previously
// wrote its output bare, fusing it with adjacent word characters outside the
// quotes (`my"tok\u0065n"=secret` becoming `mytoken=secret`). A fused
// boundary that lands on a credential keyword destroys the \b word boundary
// the shared redaction pattern matches on, so redaction degraded below the
// original (quoted) representation and the value leaked. Decoded output is
// now written back delimited on both sides, in both structured inputs, and
// the visible 429/1308 reset evidence survives.
func TestClaudeDecodeGluePreservesKeywordBoundary(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	reason := claudeZhipu1308Result(resetAt)
	// The decoded result text carries a quoted fragment whose escape-encoded
	// keyword ("tok\u0065n") fuses with the preceding "my" when written bare.
	encoded, err := json.Marshal(reason + ` upstream my"tok\u0065n"=SYNTHETICglue987 API Error: 429`)
	if err != nil {
		t.Fatal(err)
	}
	assertGlueRedacted := func(t *testing.T, line string) {
		t.Helper()
		dir := t.TempDir()
		script := writeClaudeStreamScript(t, filepath.Join(dir, "claude"), line, "", 1)
		_, err := runDirectClaudeExtracted(t, script, []string{script, "-p", "--model", "glm-5.3"})
		if err == nil {
			t.Fatal("expected command failure")
		}
		msg := err.Error()
		if strings.Contains(msg, "SYNTHETICglue987") {
			t.Fatalf("decode-glue fused keyword leaked the credential: %q", msg)
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Fatalf("fused keyword must still redact after decode, got %q", msg)
		}
		if !strings.Contains(msg, "429") || !strings.Contains(msg, "1308") {
			t.Fatalf("provider evidence must survive normalization, got %q", msg)
		}
		mf, ok := modelFailureOf(err)
		if !ok || !mf.Waitable() || !mf.ShouldFailover() {
			t.Fatalf("decode-glue shape must keep rate-limit classification: ok=%v failure=%+v err=%v", ok, mf, err)
		}
		if diff := mf.RetryAt.Sub(resetAt); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("expected RetryAt near %v, got %v", resetAt, mf.RetryAt)
		}
	}

	t.Run("is_error result string", func(t *testing.T) {
		t.Parallel()
		assertGlueRedacted(t, claudeResultErrorLine(string(encoded)))
	})

	t.Run("top-level error message string", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "rate_limit_error",
				"message": string(encoded),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertGlueRedacted(t, string(raw)+"\n")
	})
}

package team

// Reviewer real-chain tests for #695: a Claude CLI that reports the upstream
// failure only on stdout as structured stream-json (429 / 1308 with a quota
// reset time), exits non-zero and keeps stderr empty. These tests exercise
// the full Team Run path — actual failover to the next reviewer candidate,
// the shared model-cooldown.json state, the follow-up candidate selection
// skipping the cooled model, the no-fallback wait result with its retry
// time, the redaction and bounding of the switch diagnostics and cooldown
// reasons, and the controls where plain stdout text must never trigger any
// of it.
//
// Both one-way invocation shapes are covered: the explicit
// `--output-format stream-json` reviewer argv (where the one-shot extractor
// must still recognise structured errors) and the default argv whose
// automatic stream rewrite carries the extractor. The duplex path runs
// through the real official-CLI layout detection (the @anthropic-ai /
// claude-code symlink), reusing the same fixture shape as
// TestClaudeDuplexArgvSelection.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// syntheticReviewerCredential is a fake credential embedded in the stdout
// error payloads below: it is credential-shaped on purpose so the shared
// redaction paths (protocol credentials pattern and team secretPattern) both
// have something real to catch in diagnostics, switch logs and cooldown
// reasons.
const syntheticReviewerCredential = "sk-live-CvSynthetic0123456789"

// reviewer429ResultText builds the structured upstream reason a Zhipu-backed
// Claude CLI reports on stdout: a 429 with the 1308 quota-window code, the
// Chinese reset wording and the wall-clock reset time. filler precedes the
// classification facts so a presentation-oriented head/tail clip before
// classification is exposed by the long-message case.
func reviewer429ResultText(reset time.Time, filler string) string {
	msg := filler + "已达到 5 小时的使用上限。您的限额将在 " +
		reset.Format("2006-01-02 15:04:05") + " 重置。"
	inner, err := json.Marshal(map[string]any{
		"error":  map[string]any{"code": "1308", "message": msg},
		"detail": "Bearer " + syntheticReviewerCredential,
		"auth":   map[string]any{"api_key": "CvSyn-1234567890abcdef"},
	})
	if err != nil {
		panic(err)
	}
	return "API Error: 429 " + string(inner)
}

// claudeStdoutScript writes an executable fake model CLI that consumes stdin,
// prints the given NDJSON lines on stdout, keeps stderr empty and exits with
// exitCode. Every invocation appends to bin/<name>.count.
func claudeStdoutScript(t *testing.T, bin, name string, stdoutLines []string, exitCode int) []string {
	t.Helper()
	path := filepath.Join(bin, name)
	count := filepath.Join(bin, name+".count")
	var body strings.Builder
	for _, l := range stdoutLines {
		body.WriteString(l)
		body.WriteString("\n")
	}
	script := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
echo x >> %q
cat <<'CV_STDOUT_EOF'
%sCV_STDOUT_EOF
exit %d
`, count, body.String(), exitCode)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

// claudeStdoutErrorResult is the error-result payload variant.
func claudeStdoutErrorResult(reset time.Time, filler string) string {
	return fmt.Sprintf(
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":%s}`,
		claudeJSONString(reviewer429ResultText(reset, filler)))
}

// claudeStdoutTopLevelError is the top-level type:"error" payload variant.
func claudeStdoutTopLevelError(reset time.Time, filler string) string {
	return fmt.Sprintf(
		`{"type":"error","error":{"message":%s}}`,
		claudeJSONString(reviewer429ResultText(reset, filler)))
}

func claudeJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// claudeNativeLayout materialises the official Claude Code CLI layout inside
// the fixture bin (rooted in the run's sandbox-writable cache) so the raw
// reviewer argv `claude -p ...` resolves through the duplex path. The cli.js
// target is the fake CLI script; bin/claude is the production-style symlink
// into the npm package directory.
func claudeNativeLayout(t *testing.T, bin string, stdoutTemplate string) {
	t.Helper()
	pkg := filepath.Join(bin, "node_modules", "@anthropic-ai", "claude-code")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(pkg, "cli.js")
	count := filepath.Join(pkg, "claude.count")
	script := fmt.Sprintf(`#!/bin/sh
line=$(head -n 1)
u=$(printf '%%s\n' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
echo x >> %q
cat <<CV_STDOUT_EOF
%s
CV_STDOUT_EOF
exit 1
`, count, stdoutTemplate)
	if err := os.WriteFile(target, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func claudeNativeCount(t *testing.T, bin string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bin, "node_modules", "@anthropic-ai", "claude-code", "claude.count"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "x")
}

// reviewerChainModels assembles the standard chain: a lead that assigns one
// worker, waits for the change and invites review; a worker that lands one
// file and reports done; a failing primary reviewer; an approving fallback
// reviewer.
func reviewerChainModels(t *testing.T, bin string, primary []string, fallback []string) p.Models {
	t.Helper()
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`,
	})
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`,
	})
	m := p.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       primary,
		TimeoutSeconds: 30,
	}
	if fallback != nil {
		fb = append([]string{}, fallback...)
		m.ReviewerFallbacks = [][]string{fb}
	}
	return m
}

func runReviewerJob(t *testing.T, repo, dir string, models p.Models) (p.Result, error, *memSink) {
	t.Helper()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/claude-rev-failure"
	j.Digest = "d-claude-rev"
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), j, models, dir, sink)
	return res, err, sink
}

func readCooldownFile(t *testing.T, dir string) map[string]cooldownEntry {
	t.Helper()
	// The shared cooldown store lives one level above the run's team dir so
	// sibling runs in the same runtime directory share one model-cooldown.json.
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "model-cooldown.json"))
	if err != nil {
		t.Fatalf("expected model-cooldown.json next to %s: %v", dir, err)
	}
	entries := map[string]cooldownEntry{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("invalid cooldown JSON: %v", err)
	}
	return entries
}

// reset shortly in the future keeps every wait/cooldown window inside the
// test timeout while staying clearly after now.
func reviewerResetAt() time.Time {
	return time.Now().Add(2 * time.Hour).Truncate(time.Second)
}

// Explicit --output-format stream-json keeps the one-way path: the extractor
// must still recognise the stdout-only structured 429/1308 error so the
// reviewer actually fails over to the fallback candidate and the primary
// enters the shared cooldown.
func TestClaudeReviewerStdoutOnly429ExplicitStreamJSONFailover(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := append(
		claudeStdoutScript(t, bin, "claude", []string{claudeStdoutErrorResult(reset, strings.Repeat("铺垫。", 200))}, 1),
		"-p", "--output-format", "stream-json", "--model", "glm-5.3")
	models := reviewerChainModels(t, bin, primary, nil)
	models.Worker = fakeModelIn(t, bin, "worker", "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`})
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
	models.ReviewerFallbacks = [][]string{fb}

	res, err, _ := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 1 {
		t.Fatalf("fallback reviewer invoked %d times, want exactly 1", n)
	}
	entries := readCooldownFile(t, dir)
	if _, ok := entries[modelKey(primary)]; !ok {
		t.Fatalf("expected the primary reviewer in the shared cooldown file, got %+v", entries)
	}
}

// The default one-way argv gets the automatic stream rewrite; structured
// stdout errors must be recognised there too, with the same failover and
// shared-cooldown behaviour.
func TestClaudeReviewerStdoutOnly429AutoStreamFailover(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := append(
		claudeStdoutScript(t, bin, "claude", []string{claudeStdoutErrorResult(reset, "")}, 1),
		"-p", "--model", "glm-5.3")
	models := reviewerChainModels(t, bin, primary, nil)
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
	models.ReviewerFallbacks = [][]string{fb}

	res, err, _ := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 1 {
		t.Fatalf("fallback reviewer invoked %d times, want exactly 1", n)
	}
	entries := readCooldownFile(t, dir)
	if _, ok := entries[modelKey(primary)]; !ok {
		t.Fatalf("expected the primary reviewer in the shared cooldown file, got %+v", entries)
	}
}

// Through the real duplex path (official CLI layout), a top-level
// type:"error" stdout event after a successful turn must still be recognised
// as the upstream failure and drive the actual failover.
func TestClaudeReviewerDuplexStdoutTopLevelErrorFailover(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	dir := t.TempDir()
	bin := newFixtureDirIn(t, dir)
	reset := reviewerResetAt()
	claudeNativeLayout(t, bin, fmt.Sprintf(`{"type":"user","uuid":"$u","isReplay":true,"message":{"role":"user","content":"review"}}
{"type":"assistant"}
{"type":"error","error":{"message":%s}}
{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["$u"],"result":"request failed"}`,
		claudeJSONString(reviewer429ResultText(reset, ""))))
	primary := []string{"claude", "-p", "--model", "glm-5.3"}
	models := reviewerChainModels(t, bin, primary, nil)
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
	models.ReviewerFallbacks = [][]string{fb}

	res, err, _ := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}
	if n := claudeNativeCount(t, bin); n != 1 {
		t.Fatalf("primary duplex reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 1 {
		t.Fatalf("fallback reviewer invoked %d times, want exactly 1", n)
	}
}

// Through the real duplex path, an error result (is_error:true) after an
// earlier success result must not be masked: the reviewer fails over and the
// shared cooldown records the primary.
func TestClaudeReviewerDuplexStdoutErrorResultAfterSuccess(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	dir := t.TempDir()
	bin := newFixtureDirIn(t, dir)
	reset := reviewerResetAt()
	claudeNativeLayout(t, bin, fmt.Sprintf(`{"type":"user","uuid":"$u","isReplay":true,"message":{"role":"user","content":"review"}}
{"type":"assistant","message":{"content":[{"type":"text","text":"reading files"}]}}
{"type":"result","subtype":"success","is_error":false,"user_message_uuids":["$u"]}
{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["$u"],"result":%s}`,
		claudeJSONString(reviewer429ResultText(reset, ""))))
	primary := []string{"claude", "-p", "--model", "glm-5.3"}
	models := reviewerChainModels(t, bin, primary, nil)
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
	models.ReviewerFallbacks = [][]string{fb}

	res, err, _ := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}
	if n := claudeNativeCount(t, bin); n != 1 {
		t.Fatalf("primary duplex reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 1 {
		t.Fatalf("fallback reviewer invoked %d times, want exactly 1", n)
	}
	entries := readCooldownFile(t, dir)
	if _, ok := entries[modelKey(primary)]; !ok {
		t.Fatalf("expected the primary reviewer in the shared cooldown file, got %+v", entries)
	}
}

// Without any fallback candidate, a stdout-only 429/1308 from the reviewer
// becomes a Team wait result whose retry time is the quota reset time.
func TestClaudeReviewerStdoutOnly429WaitWithoutFallback(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := append(
		claudeStdoutScript(t, bin, "claude", []string{claudeStdoutErrorResult(reset, strings.Repeat("铺垫。", 200))}, 1),
		"-p", "--output-format", "stream-json", "--model", "glm-5.3")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`})
	models := p.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       primary,
		TimeoutSeconds: 30,
	}

	res, err, _ := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	if res.RetryAt.IsZero() {
		t.Fatalf("expected a retry time, got %+v", res)
	}
	if d := res.RetryAt.Sub(reset); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("expected RetryAt near the quota reset %v, got %v", reset, res.RetryAt)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 0 {
		t.Fatalf("no fallback was configured, yet review-fb ran %d times", n)
	}
}

// The shared cooldown survives across runs: the second run in the same
// runtime directory must skip the cooled primary reviewer without invoking
// it and go straight to the fresh fallback.
func TestClaudeReviewerStdoutCooldownSharedAcrossRuns(t *testing.T) {
	repo, bin, _ := parallelFixture(t)
	runtimeDir := t.TempDir()
	run1 := filepath.Join(runtimeDir, "run1")
	run2 := filepath.Join(runtimeDir, "run2")
	for _, d := range []string{run1, run2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reset := reviewerResetAt()
	primary := append(
		claudeStdoutScript(t, bin, "claude", []string{claudeStdoutErrorResult(reset, "")}, 1),
		"-p", "--output-format", "stream-json", "--model", "glm-5.3")

	fb1 := fakeModelIn(t, bin, "review-fb1", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via fallback 1"}}`})
	m1 := reviewerChainModels(t, bin, primary, nil)
	m1.ReviewerFallbacks = [][]string{fb1}
	res1, err, _ := runReviewerJob(t, repo, run1, m1)
	if err != nil {
		t.Fatalf("run1 failed: %v", err)
	}
	if res1.Status != "ready" {
		t.Fatalf("run1 expected ready, got %+v", res1)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("run1 primary reviewer invoked %d times, want 1", n)
	}
	entries := readCooldownFile(t, run1)
	if _, ok := entries[modelKey(primary)]; !ok {
		t.Fatalf("run1 expected the primary reviewer in the shared cooldown file, got %+v", entries)
	}

	// Run 2 shares runtimeDir (and thus model-cooldown.json) but gets a fresh
	// fallback reviewer; the cooled primary must not be invoked again.
	fb2 := fakeModelIn(t, bin, "review-fb2", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via fallback 2"}}`})
	m2 := reviewerChainModels(t, bin, primary, nil)
	m2.ReviewerFallbacks = [][]string{fb2}
	res2, err, _ := runReviewerJob(t, repo, run2, m2)
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	if res2.Status != "ready" {
		t.Fatalf("run2 expected ready, got %+v", res2)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("run2 must skip the cooled primary reviewer; total invocations=%d, want 1", n)
	}
	if n := invocations(t, bin, "review-fb2"); n != 1 {
		t.Fatalf("run2 expected the fresh fallback reviewer invoked once, got %d", n)
	}
}

// Diagnostics stay redacted and bounded: the synthetic credentials from the
// stdout error never reach the cooldown reason or the switch note events,
// the reasons stay single-line bounded, and the classification facts (the
// quota reset time) survive the bound.
func TestClaudeReviewerStdoutDiagnosticsRedactedAndBounded(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := append(
		claudeStdoutScript(t, bin, "claude", []string{claudeStdoutErrorResult(reset, strings.Repeat("铺垫。", 300))}, 1),
		"-p", "--output-format", "stream-json", "--model", "glm-5.3")
	models := reviewerChainModels(t, bin, primary, nil)
	fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
	models.ReviewerFallbacks = [][]string{fb}

	res, err, sink := runReviewerJob(t, repo, dir, models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}

	entries := readCooldownFile(t, dir)
	entry, ok := entries[modelKey(primary)]
	if !ok {
		t.Fatalf("expected the primary reviewer in the shared cooldown file, got %+v", entries)
	}
	if reason := entry.Reason; reason != "" {
		if strings.Contains(reason, syntheticReviewerCredential) || strings.Contains(reason, "CvSyn-1234567890abcdef") {
			t.Fatalf("cooldown reason leaked the synthetic credential: %q", reason)
		}
		if r := []rune(reason); len(r) > 500 {
			t.Fatalf("cooldown reason is unbounded (%d runes): %q", len(r), reason)
		}
		if !strings.Contains(reason, reset.Format("2006-01-02 15:04:05")) {
			t.Fatalf("cooldown reason lost the quota reset time: %q", reason)
		}
		if strings.ContainsAny(reason, "\n\r") {
			t.Fatalf("cooldown reason must stay single-line: %q", reason)
		}
	}
	for _, ev := range eventsOfKind(t, sink, "note") {
		if strings.Contains(ev.Text, syntheticReviewerCredential) || strings.Contains(ev.Text, "CvSyn-1234567890abcdef") {
			t.Fatalf("switch note leaked the synthetic credential: %q", ev.Text)
		}
		if r := []rune(ev.Text); len(r) > 1000 {
			t.Fatalf("switch note is unbounded (%d runes): %q", len(r), ev.Text)
		}
	}
}

// Controls: plain stdout content never triggers failover, cooldown or wait.
func TestClaudeReviewerStdoutPlainTextDoesNotMisfire(t *testing.T) {
	t.Run("plain result mentioning 429", func(t *testing.T) {
		repo, bin, dir := parallelFixture(t)
		stdout := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"the earlier tool output mentioned 429 but the request succeeded"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"result":"done; note 429 appeared in a tool result above"}`,
		}
		primary := append(claudeStdoutScript(t, bin, "claude", stdout, 1),
			"-p", "--output-format", "stream-json", "--model", "glm-5.3")
		models := reviewerChainModels(t, bin, primary, nil)
		fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
			`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
		models.ReviewerFallbacks = [][]string{fb}

		res, err, _ := runReviewerJob(t, repo, dir, models)
		if err == nil {
			t.Fatalf("a non-zero exit without a structured error must not succeed: %+v", res)
		}
		if res.Status == "wait" {
			t.Fatalf("plain 429 mentions must never produce a wait: %+v", res)
		}
		if n := invocations(t, bin, "review-fb"); n != 0 {
			t.Fatalf("plain text must not trigger failover; fallback ran %d times", n)
		}
		if _, statErr := os.Stat(filepath.Join(filepath.Dir(dir), "model-cooldown.json")); statErr == nil {
			t.Fatalf("plain text must not enter the shared cooldown")
		}
	})

	t.Run("stderr 401 refusal outranks stdout 429", func(t *testing.T) {
		repo, bin, dir := parallelFixture(t)
		reset := reviewerResetAt()
		count := filepath.Join(bin, "claude.count")
		script := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
echo x >> %q
echo 'claude: HTTP 401 unauthorized' >&2
cat <<'CV_STDOUT_EOF'
%s
CV_STDOUT_EOF
exit 1
`, count, claudeStdoutErrorResult(reset, ""))
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		primary := append([]string{filepath.Join(bin, "claude")}, "-p", "--output-format", "stream-json", "--model", "glm-5.3")
		models := reviewerChainModels(t, bin, primary, nil)
		fb := fakeModelIn(t, bin, "review-fb", `test -f change.txt || exit 15`, []string{
			`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`})
		models.ReviewerFallbacks = [][]string{fb}

		res, err, _ := runReviewerJob(t, repo, dir, models)
		if err == nil {
			t.Fatalf("a permanent stderr refusal must fail the run: %+v", res)
		}
		if res.Status == "wait" {
			t.Fatalf("a 401 refusal is never waitable: %+v", res)
		}
		if n := invocations(t, bin, "review-fb"); n != 0 {
			t.Fatalf("a permanent refusal must not fail over; fallback ran %d times", n)
		}
		if _, statErr := os.Stat(filepath.Join(filepath.Dir(dir), "model-cooldown.json")); statErr == nil {
			t.Fatalf("a permanent refusal must not enter the shared cooldown")
		}
	})
}

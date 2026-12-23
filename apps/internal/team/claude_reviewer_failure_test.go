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
	"github.com/ai-daming/clickvibe/apps/internal/usage"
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
{"type":"user","uuid":"$u","isReplay":true,"message":{"role":"user","content":"review"}}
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

// claudeApprovingScript writes a fake Claude CLI (basename must be "claude"
// so the launch is captured as one) that posts cv_approve over the member's
// MCP endpoint and ends stdout with a successful stream-json result carrying
// real usage — the shape a captured fallback launch needs for its usage
// facts. The Claude adapter passes the endpoint by file rather than by env:
// the URL is extracted from the `--mcp-config` JSON the same way as in
// launch_test.go's fixture CLIs and claude_tmp_darwin_test.go's probe.
func claudeApprovingScript(t *testing.T, bin string) []string {
	t.Helper()
	path := filepath.Join(bin, "claude")
	script := `#!/bin/sh
cat >/dev/null
while [ "$#" -gt 1 ]; do
    if [ "$1" = "--mcp-config" ]; then
        CLICKVIBE_MCP=$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$2")
        break
    fi
    shift
done
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
cat <<'CV_STDOUT_EOF'
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"approved"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"approved","usage":{"input_tokens":3,"output_tokens":1}}
CV_STDOUT_EOF
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

// reviewerChainModels assembles the standard chain: a lead that assigns one
// worker, waits for the change and invites review; a worker that lands one
// file and reports done; a failing primary reviewer; an approving fallback
// reviewer. tag distinguishes the per-run lead/worker/fallback identities of
// sequential runs sharing one fixture bin (their .lines counters persist).
func reviewerChainModels(t *testing.T, bin string, primary []string, tag string) p.Models {
	t.Helper()
	lead := fakeModelIn(t, bin, "lead"+tag, "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
	})
	worker := fakeModelIn(t, bin, "worker"+tag, "echo change > change.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added change"}}`,
	})
	fb := fakeModelIn(t, bin, "review-fb"+tag, `test -f change.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`,
	})
	return p.Models{
		Lead:              lead,
		Worker:            worker,
		Reviewer:          primary,
		ReviewerFallbacks: [][]string{fb},
		TimeoutSeconds:    30,
	}
}

func runReviewerJob(t *testing.T, repo, dir, tag string, models p.Models) (p.Result, error, *memSink) {
	t.Helper()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/claude-rev-" + tag
	j.Digest = "d-claude-rev-" + tag
	sink := &memSink{repo: repo}
	sink.artifactRoot = t.TempDir()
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

// requireCooldownEntry fetches the primary's cooldown entry and checks its
// real semantics: waitable, bounded to the quota reset plus the shared
// buffer, and carrying a non-empty reason.
func requireCooldownEntry(t *testing.T, dir string, key string, reset time.Time) cooldownEntry {
	t.Helper()
	entry, ok := readCooldownFile(t, dir)[key]
	if !ok {
		t.Fatalf("expected the primary reviewer in the shared cooldown file, got %+v", readCooldownFile(t, dir))
	}
	if !entry.Waitable {
		t.Fatalf("cooldown entry must be waitable: %+v", entry)
	}
	if !entry.Until.Equal(reset.Add(cooldownBuffer)) {
		t.Fatalf("cooldown Until = %v, want the reset %v plus the shared buffer (%v)", entry.Until, reset, cooldownBuffer)
	}
	if entry.Reason == "" {
		t.Fatalf("cooldown entry must carry a non-empty reason: %+v", entry)
	}
	return entry
}

// switchedUsageFacts returns every archived per-request usage fact that
// cites a candidate switch. The switch record carrying PreviousProvider,
// PreviousModel and SwitchReason lives in the fallback launch's usage.json
// (team.go's launchSwitch → native evidence → usage facts), not in the note
// — the note only names the failure classification.
func switchedUsageFacts(t *testing.T, sink *memSink) []usage.Fact {
	t.Helper()
	var out []usage.Fact
	for _, e := range eventsOfKind(t, sink, p.JournalKind) {
		var js p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil {
			continue
		}
		for _, en := range js.Files {
			if en.Rel != p.JournalUsageName {
				continue
			}
			body, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			var ju p.JournalUsage
			if err := json.Unmarshal(body, &ju); err != nil {
				t.Fatalf("decode archived usage.json: %v", err)
			}
			for _, f := range ju.Facts {
				if f.SwitchReason != "" {
					out = append(out, f)
				}
			}
		}
	}
	return out
}

// reset shortly in the future keeps every wait/cooldown window inside the
// test timeout while staying clearly after now.
func reviewerResetAt() time.Time {
	return time.Now().Add(2 * time.Hour).Truncate(time.Second)
}

// reviewer429Primary builds the stdout-only failing primary reviewer argv for
// the one-way invocation shapes.
func reviewer429Primary(t *testing.T, bin string, reset time.Time, filler string, explicitStreamJSON bool) []string {
	stdout := []string{claudeStdoutErrorResult(reset, filler)}
	var args []string
	if explicitStreamJSON {
		args = []string{"-p", "--output-format", "stream-json"}
	} else {
		args = []string{"-p"}
	}
	return append(claudeStdoutScript(t, bin, "claude", stdout, 1), append(args, "--model", "glm-5.3")...)
}

// Explicit --output-format stream-json keeps the one-way path: the extractor
// must still recognise the stdout-only structured 429/1308 error so the
// reviewer actually fails over to the fallback candidate and the primary
// enters the shared cooldown.
func TestClaudeReviewerStdoutOnly429ExplicitStreamJSONFailover(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := reviewer429Primary(t, bin, reset, strings.Repeat("铺垫。", 200), true)
	models := reviewerChainModels(t, bin, primary, "")

	res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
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
	requireCooldownEntry(t, dir, modelKey(primary), reset)
}

// The default one-way argv gets the automatic stream rewrite; structured
// stdout errors must be recognised there too, with the same failover and
// shared-cooldown behaviour. The fallback is a captured Claude launch whose
// archived usage facts must cite the switch (previous model and reason).
func TestClaudeReviewerStdoutOnly429AutoStreamFailover(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := reviewer429Primary(t, bin, reset, "", false)
	fbBin := newFixtureDirIn(t, dir)
	models := reviewerChainModels(t, bin, primary, "")
	models.ReviewerFallbacks = [][]string{claudeApprovingScript(t, fbBin)}

	res, err, sink := runReviewerJob(t, repo, dir, "dir", models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	requireCooldownEntry(t, dir, modelKey(primary), reset)
	switches := switchedUsageFacts(t, sink)
	found := false
	for _, f := range switches {
		if f.PreviousModel == "glm-5.3" && strings.HasPrefix(f.SwitchReason, "quota_window") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no archived usage fact cites the switch to glm-5.3 with a quota_window reason: %+v", switches)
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
	claudeNativeLayout(t, bin, fmt.Sprintf(`{"type":"assistant"}
{"type":"error","error":{"message":%s}}
{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["$u"],"result":"request failed"}`,
		claudeJSONString(reviewer429ResultText(reset, ""))))
	primary := []string{"claude", "-p", "--model", "glm-5.3"}
	models := reviewerChainModels(t, bin, primary, "")

	res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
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
	requireCooldownEntry(t, dir, modelKey(primary), reset)
}

// Through the real duplex path, an error result (is_error:true) after an
// earlier success result must not be masked: the reviewer fails over and the
// shared cooldown records the primary.
func TestClaudeReviewerDuplexStdoutErrorResultAfterSuccess(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	dir := t.TempDir()
	bin := newFixtureDirIn(t, dir)
	reset := reviewerResetAt()
	claudeNativeLayout(t, bin, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"reading files"}]}}
{"type":"result","subtype":"success","is_error":false,"user_message_uuids":["$u"]}
{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["$u"],"result":%s}`,
		claudeJSONString(reviewer429ResultText(reset, ""))))
	primary := []string{"claude", "-p", "--model", "glm-5.3"}
	models := reviewerChainModels(t, bin, primary, "")

	res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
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
	requireCooldownEntry(t, dir, modelKey(primary), reset)
}

// Without any fallback candidate, a stdout-only 429/1308 from the reviewer
// becomes a Team wait result whose retry time is exactly the quota reset
// time (the classified RetryAt travels unbuffered; only the cooldown adds
// the buffer). A single candidate never enters the shared cooldown store
// (team.go: useCooldown = len(candidates) > 1), so no model-cooldown.json
// appears — the wait travels through the classified retry time instead.
func TestClaudeReviewerStdoutOnly429WaitWithoutFallback(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	reset := reviewerResetAt()
	primary := reviewer429Primary(t, bin, reset, strings.Repeat("铺垫。", 200), true)
	models := reviewerChainModels(t, bin, primary, "")
	models.ReviewerFallbacks = nil

	res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	if !res.RetryAt.Equal(reset) {
		t.Fatalf("RetryAt = %v, want exactly the quota reset %v", res.RetryAt, reset)
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(dir), "model-cooldown.json")); statErr == nil {
		t.Fatalf("a single candidate never writes the shared cooldown file")
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	if n := invocations(t, bin, "review-fb"); n != 0 {
		t.Fatalf("no fallback was configured, yet review-fb ran %d times", n)
	}
}

// With every candidate waitable in the same quota window, the Team still
// ends in a wait whose retry time is the earliest reset, and each candidate
// carries its own entry in the shared cooldown file (the contrast to the
// single-candidate case above, where no store is written at all).
func TestClaudeReviewerStdout429AllCandidatesWaitable(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	primaryReset := reviewerResetAt()
	fbReset := primaryReset.Add(30 * time.Minute)
	primary := reviewer429Primary(t, bin, primaryReset, "", true)
	models := reviewerChainModels(t, bin, primary, "")
	// The fallback must itself look like a claude argv (basename "claude")
	// so the automatic stream rewrite carries the extractor there too.
	fbBin := filepath.Join(bin, "fb")
	if err := os.MkdirAll(fbBin, 0o755); err != nil {
		t.Fatal(err)
	}
	fb := claudeStdoutScript(t, fbBin, "claude",
		[]string{claudeStdoutErrorResult(fbReset, "")}, 1)
	fb = append(fb, "-p", "--model", "glm-air")
	models.ReviewerFallbacks = [][]string{fb}

	res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	if !res.RetryAt.Equal(primaryReset) {
		t.Fatalf("RetryAt = %v, want exactly the earliest reset %v", res.RetryAt, primaryReset)
	}
	entries := readCooldownFile(t, dir)
	entry, ok := entries[modelKey(primary)]
	if !ok || !entry.Waitable || !entry.Until.Equal(primaryReset.Add(cooldownBuffer)) || entry.Reason == "" {
		t.Fatalf("primary reviewer cooldown entry wrong: %+v", entries)
	}
	entry, ok = entries[modelKey(fb)]
	if !ok || !entry.Waitable || !entry.Until.Equal(fbReset.Add(cooldownBuffer)) || entry.Reason == "" {
		t.Fatalf("fallback reviewer cooldown entry wrong: %+v", entries)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("primary reviewer invoked %d times, want exactly 1", n)
	}
	if n := scriptCount(t, fbBin, "claude"); n != 1 {
		t.Fatalf("fallback reviewer invoked %d times, want exactly 1", n)
	}
}

// The shared cooldown survives across runs: the second run in the same
// runtime directory must skip the cooled primary reviewer without invoking
// it and go straight to the fresh fallback. The fixture bin is pinned as
// both runs' GOCACHE (the same pattern as TestWorkerFallbackAndShared-
// Cooldown) so the fake models' writable state exists regardless of an
// ambient GOCACHE, and each run gets fresh lead/worker identities because
// their .lines counters persist across runs in a shared bin.
func TestClaudeReviewerStdoutCooldownSharedAcrossRuns(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("GOCACHE", bin)
	repo := initRepoIn(t, t.TempDir())
	runtimeDir := t.TempDir()
	run1 := filepath.Join(runtimeDir, "run1")
	run2 := filepath.Join(runtimeDir, "run2")
	for _, d := range []string{run1, run2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reset := reviewerResetAt()
	primary := reviewer429Primary(t, bin, reset, "", true)
	key := modelKey(primary)

	m1 := reviewerChainModels(t, bin, primary, "1")
	res1, err, _ := runReviewerJob(t, repo, run1, "run1", m1)
	if err != nil {
		t.Fatalf("run1 failed: %v", err)
	}
	if res1.Status != "ready" {
		t.Fatalf("run1 expected ready, got %+v", res1)
	}
	if n := scriptCount(t, bin, "claude"); n != 1 {
		t.Fatalf("run1 primary reviewer invoked %d times, want 1", n)
	}
	requireCooldownEntry(t, run1, key, reset)

	// Run 2 shares runtimeDir (and thus model-cooldown.json) and the same
	// primary candidate key; the cooled primary must not be invoked again.
	m2 := reviewerChainModels(t, bin, primary, "2")
	res2, err, _ := runReviewerJob(t, repo, run2, "run2", m2)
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
	primary := reviewer429Primary(t, bin, reset, strings.Repeat("铺垫。", 300), true)
	models := reviewerChainModels(t, bin, primary, "")

	res, err, sink := runReviewerJob(t, repo, dir, "dir", models)
	if err != nil {
		t.Fatalf("expected reviewer failover success, got: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %+v", res)
	}

	entry := requireCooldownEntry(t, dir, modelKey(primary), reset)
	reason := entry.Reason
	if strings.Contains(reason, syntheticReviewerCredential) || strings.Contains(reason, "CvSyn-1234567890abcdef") {
		t.Fatalf("cooldown reason leaked the synthetic credential: %q", reason)
	}
	if r := []rune(reason); len(r) > 500 {
		t.Fatalf("cooldown reason is unbounded (%d runes): %q", len(r), reason)
	}
	if strings.ContainsAny(reason, "\n\r") {
		t.Fatalf("cooldown reason must stay single-line: %q", reason)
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
		models := reviewerChainModels(t, bin, primary, "")

		res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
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
		models := reviewerChainModels(t, bin, primary, "")

		res, err, _ := runReviewerJob(t, repo, dir, "dir", models)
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

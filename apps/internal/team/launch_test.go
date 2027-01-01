package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// loggedModel is fakeModelIn plus curl diagnostics, for pinning down which
// scripted action a looping stand-in actually sent.
func loggedModel(t *testing.T, bin, name string, lines []string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	data := filepath.Join(bin, name+".lines")
	os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n"
cat > "$d.in-$n.md"
params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then
  echo "n=$n url=$CLICKVIBE_MCP" >> "$d.curllog"
  code=$(curl -sS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" -o "$d.resp-$n" -w '%%{http_code}') || echo "n=$n rc=$?" >> "$d.curllog"
  echo "n=$n http=$code" >> "$d.curllog"
fi
echo "Completed the tool request"
`, data, data)
	script := filepath.Join(bin, name)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// parallelUnlessStandin marks a launch-fixture test parallel only when the
// host uses the real sandbox tool: a nested-sandbox stand-in replaces the
// package-level fsboxToolPath and must stay isolated with the serial tests.
func parallelUnlessStandin(t *testing.T) {
	t.Helper()
	if !useSandboxStandinIfNestedDenied(t) {
		t.Parallel()
	}
}

// launchFixture is parallelFixture without t.Parallel: these tests flip the
// package-level fsboxToolPath, which must not race concurrently running
// tests that expect the real sandbox tool.
func launchFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	bin, dir = newFixtureDir(t)
	return initRepoIn(t, t.TempDir()), bin, dir
}

// withoutNamespaceSandbox lets launch and journal tests run where bwrap's
// unprivileged namespaces are unavailable. On a macOS host whose nested
// sandbox is denied, the launches still prove every isolated git executable
// through EvalSymlinks, so the provable git fixture must ride along with the
// stand-in (the same pairing UseIfNestedDenied installs) or every private
// git command fails the proof before git starts.
func withoutNamespaceSandbox(t *testing.T) {
	t.Helper()
	sandboxtest.SetStandin(t, &fsboxToolPath)
	sandboxtest.ProvideProvableGit(t)
}

// useSandboxStandinIfNestedDenied replaces a package global for a serial test.
func useSandboxStandinIfNestedDenied(t *testing.T) bool {
	t.Helper()
	return sandboxtest.UseIfNestedDenied(t, &fsboxToolPath)
}

// teamBehaviorFixture keeps tests parallel with the real sandbox wherever
// it can start and serializes them when using the process-global stand-in.
func teamBehaviorFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	if useSandboxStandinIfNestedDenied(t) {
		return launchFixture(t)
	}
	return parallelFixture(t)
}

// withLaunchJournalForTest is the test-only journal injection point: a
// run's capture has no switch, so production offers no replacement path —
// tests that must observe per-launch records through a recorder attach it
// here. Every other test exercises the production durable journal.
func withLaunchJournalForTest(j LaunchJournal) RunOption {
	return func(t *team) {
		if j == nil {
			attachLaunchJournal(t)
			return
		}
		t.launch = j
	}
}

// launchRecorder is a test LaunchJournal: it snapshots what SpoolNative
// could still read at harvest time and keeps every finished record.
type launchRecorder struct {
	mu      sync.Mutex
	begun   []LaunchIdent
	spool   []spoolCall
	records []LaunchRecord
}

type spoolCall struct {
	ident      LaunchIdent
	dir        string
	argv       []string
	rawLen     int
	fileExists bool // the native file the fake CLI wrote was readable at harvest time
	err        error
}

func (r *launchRecorder) SpoolBegin(id LaunchIdent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begun = append(r.begun, id)
	return nil
}

func (r *launchRecorder) SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte, sw ...launchSwitch) error {
	call := spoolCall{ident: id, dir: stateDir, argv: argv, rawLen: len(rawStdout)}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions", "native.jsonl")); err == nil {
		call.fileExists = true
	}
	r.mu.Lock()
	r.spool = append(r.spool, call)
	r.mu.Unlock()
	return call.err
}

func (r *launchRecorder) Record(rec LaunchRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
}

func (r *launchRecorder) forMember(id string) []LaunchRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []LaunchRecord
	for _, rec := range r.records {
		if rec.Ident.Member == id {
			out = append(out, rec)
		}
	}
	return out
}

// piFakeModel is a stand-in for the pi CLI: it records its own stdin (the
// launch input), writes a native session file into its private CLI state
// directory, and emits one scripted MCP action per turn.
// The stand-in's file name must be pi: the private CLI state (and with it
// PI_CODING_AGENT_DIR and the journal roots) keys on the argv base name.
func piFakeModel(t *testing.T, bin, name, pre string, lines []string) []string {
	t.Helper()
	sub := filepath.Join(bin, name)
	os.MkdirAll(sub, 0o755)
	data := filepath.Join(sub, "pi.lines")
	os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n"
cat > "$d.in-$n.md"
if [ -n "$PI_CODING_AGENT_DIR" ]; then
  mkdir -p "$PI_CODING_AGENT_DIR/sessions"
  echo "native turn $n" > "$PI_CODING_AGENT_DIR/sessions/native.jsonl"
fi
%s
params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo "raw stdout from turn $n"\necho "FINAL pi turn $n"
`, data, pre, data)
	script := filepath.Join(sub, "pi")
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func TestLaunchJournalRecordsRealLaunches(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write launch journal evidence"}],"spec":"add a file"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := piFakeModel(t, bin, "dev", "echo hello > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"delivered the journal evidence"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	})
	jr := &launchRecorder{}
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = base
	j.Digest = "job-digest-1"
	j.Branch = "clickvibe/abc123"
	res, err := Run(context.Background(), j, models, dir, sink, withLaunchJournalForTest(jr))
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v status=%+v ", err, res)
	}
	leadRecs, devRecs := jr.forMember("lead"), jr.forMember("dev")
	if len(leadRecs) < 2 || len(devRecs) < 1 {
		t.Fatalf("lead and worker launches must be journaled: lead=%d dev=%d", len(leadRecs), len(devRecs))
	}
	for _, recs := range [][]LaunchRecord{leadRecs, devRecs} {
		for i, rec := range recs {
			if rec.Ident.Launch != i+1 || rec.Ident.Attempt != 1 {
				t.Fatalf("record %d identity %+v: per-member launches must be 1-based and consecutive, first attempt", i, rec.Ident)
			}
			if rec.Ident.Session == "" || rec.CLI == "" || rec.Ident.Member == "" {
				t.Fatalf("record %d missing identity: %+v", i, rec.Ident)
			}
			if rec.StartedAt.IsZero() || rec.EndedAt.Before(rec.StartedAt) {
				t.Fatalf("record %d bad timing: %v..%v", i, rec.StartedAt, rec.EndedAt)
			}
			if rec.Outcome != LaunchOK || rec.Cause != "" {
				t.Fatalf("record %d outcome=%s cause=%q", i, rec.Outcome, rec.Cause)
			}
			if !strings.Contains(rec.RawStdout, "Completed the tool request") && !strings.Contains(rec.RawStdout, "raw stdout from turn") {
				t.Fatalf("record %d raw stdout missing: %q", i, truncateForTest(rec.RawStdout))
			}
			if rec.Input == "" {
				t.Fatalf("record %d input not captured", i)
			}
			if rec.RawStderr != "" {
				t.Fatalf("record %d unexpected raw stderr: %q", i, rec.RawStderr)
			}
		}
	}
	if devRecs[0].CLI != "pi" || devRecs[0].Ident.Deleg != 1 || devRecs[0].Role != "worker" {
		t.Fatalf("dev record must be the pi stand-in's delegated worker launch: %+v", devRecs[0])
	}
	if len(devRecs[0].Roots) != 1 || devRecs[0].Roots[0] != "sessions" {
		t.Fatalf("dev roots must be pi sessions: %v", devRecs[0].Roots)
	}
	if !strings.Contains(devRecs[0].Input, "write launch journal evidence") {
		t.Fatalf("worker input must be the original prompt: %q", truncateForTest(devRecs[0].Input))
	}
	if !strings.Contains(devRecs[len(devRecs)-1].FinalText, "FINAL pi turn") {
		t.Fatalf("worker final text must be what the CLI handed back: %q", truncateForTest(devRecs[len(devRecs)-1].FinalText))
	}
	if leadRecs[0].Role != "lead" || !strings.Contains(leadRecs[0].Input, "add feature") {
		t.Fatalf("lead launch must carry role and issue context: %+v", leadRecs[0])
	}
	// SpoolNative saw the native session file before the private directory
	// was removed, exactly once per launch with offered roots.
	revCount := 0
	for _, rec := range jr.records {
		if rec.Role == "reviewer" {
			revCount++
		}
	}
	jr.mu.Lock()
	defer jr.mu.Unlock()
	spooled := 0
	for _, call := range jr.spool {
		spooled++
		if call.ident.Member != "dev" {
			t.Fatalf("only the pi stand-in has a private CLI dir to spool: %+v", call.ident)
		}
		if !call.fileExists {
			t.Fatalf("spool for %s/%d: native file already gone or never written (dir %s)", call.ident.Member, call.ident.Launch, call.dir)
		}
		if call.rawLen == 0 {
			t.Fatalf("spool for %s/%d: raw stdout missing from the native capture", call.ident.Member, call.ident.Launch)
		}
	}
	if spooled != len(devRecs) {
		t.Fatalf("every pi launch must spool once: spool=%d devRecords=%d", spooled, len(devRecs))
	}
	// Only launches whose CLI offers native roots spool; every launch records.
	if len(jr.spool) != len(devRecs) || len(jr.records) != len(leadRecs)+len(devRecs)+revCount {
		t.Fatalf("spool/record coverage: spool=%d records=%d lead=%d dev=%d reviewer=%d", len(jr.spool), len(jr.records), len(leadRecs), len(devRecs), revCount)
	}
}

func TestLaunchJournalFallbackAttemptIdentity(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	lead := append(failingModelScript(t, bin, "lead-bill", "error: insufficient_quota", 1), "--provider", "openai")
	leadFB := piFakeModel(t, bin, "lead-fb", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"recovered"}}`,
	})
	// A lead model that hangs: the round timeout kills the whole group.
	jr := &launchRecorder{}
	models := p.Models{
		Lead:           lead,
		LeadFallbacks:  [][]string{leadFB},
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-fb"
	j.Digest = "d-ljournal-fb"
	if _, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, withLaunchJournalForTest(jr)); err != nil {
		t.Fatalf("expected billing failover success: %v", err)
	}
	recs := jr.forMember("lead")
	if len(recs) != 2 {
		t.Fatalf("want exactly the two fallback attempts recorded, got %+v", recs)
	}
	if recs[0].Outcome != LaunchFailover || !strings.Contains(recs[0].Cause, "insufficient_quota") {
		t.Fatalf("first attempt must be a failover with its real cause: %+v", recs[0])
	}
	if recs[0].Ident.Attempt != 1 || recs[1].Ident.Attempt != 2 || recs[1].Outcome != LaunchOK {
		t.Fatalf("attempts must be ordered and the fallback succeed: %+v %+v", recs[0].Ident, recs[1])
	}
	if recs[0].RawStderr == "" || !strings.Contains(recs[0].RawStderr, "insufficient_quota") {
		t.Fatalf("failed attempt must keep the raw stderr before bounding: %q", recs[0].RawStderr)
	}

}

func TestLaunchJournalTimeoutOutcome(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	hang := failingTimeoutScript(t, bin, "lead-hang")
	jr := &launchRecorder{}
	models := p.Models{
		Lead:           hang,
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 1,
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-to"
	j.Digest = "d-ljournal-to"
	_, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, withLaunchJournalForTest(jr))
	if err == nil {
		t.Fatalf("expected the hung lead round to fail the run")
	}
	recs := jr.forMember("lead")
	if len(recs) == 0 || recs[len(recs)-1].Outcome != LaunchTimeout {
		t.Fatalf("hung round must record a timeout outcome, got %+v", recs)
	}
	if recs[len(recs)-1].Cause == "" {
		t.Fatalf("timeout record must carry its cause")
	}
}

// failingTimeoutScript hangs until the watchdog/round timeout kills it.
func failingTimeoutScript(t *testing.T, bin, name string) []string {
	t.Helper()
	path := filepath.Join(bin, name)
	sh := "#!/bin/sh\nsleep 30\n"
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

func TestLaunchJournalConcurrentMembersAreDistinct(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	barrier := filepath.Join(dir, "barrier")
	lead := loggedModel(t, bin, "lead", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"a"},{"id":"w2","task":"b"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	w1 := idModel(t, bin, "w1", barrier, 2)
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	})
	jr := &launchRecorder{}
	models := p.Models{Lead: lead, Worker: w1, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-conc"
	j.Digest = "d-ljournal-conc"
	if _, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, withLaunchJournalForTest(jr)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	jr.mu.Lock()
	defer jr.mu.Unlock()
	seen := map[LaunchIdent]bool{}
	for _, rec := range jr.records {
		key := rec.Ident
		if seen[key] {
			t.Fatalf("duplicate launch identity %+v: concurrent sessions must never share one", key)
		}
		seen[key] = true
		if rec.Ident.Member == "w1" || rec.Ident.Member == "w2" {
			if rec.Ident.Deleg != 1 {
				t.Fatalf("%s launches must carry the delegation round, got %+v", rec.Ident.Member, rec.Ident)
			}
		}
	}
}

// configuredCLIArgs returns the production-style configured argv tail for
// one CLI, with the legacy persistence-disable flag in the position a real
// configuration carries it: codex exec option before the stdin prompt "-",
// claude -p option after --model, pi option before -p.
func configuredCLIArgs(cli string, legacy bool) []string {
	switch cli {
	case "codex":
		args := []string{"exec", "--skip-git-repo-check", "--sandbox", "read-only"}
		if legacy {
			args = append(args, "--ephemeral")
		}
		return append(args, "-")
	case "claude":
		args := []string{"-p", "--model", "glm-5.3-flash"}
		if legacy {
			args = append(args, "--no-session-persistence")
		}
		return args
	case "pi":
		args := []string{"--provider", "zai-coding-cn", "--model", "glm-5.3-flash"}
		if legacy {
			args = append(args, "--no-session")
		}
		return append(args, "-p")
	}
	return nil
}

// captureCLINativeRel is the allowlisted native session path the stand-in
// writes into its private CLI state directory for cli.
func captureCLINativeRel(cli string) string {
	switch cli {
	case "codex":
		return "sessions/2026/rollout-cap.jsonl"
	case "claude":
		return "projects/-tmp-proj/uuid-cap.jsonl"
	case "pi":
		return "sessions/cap/turn.jsonl"
	}
	return ""
}

// captureCLIRaw is the exact stdout body the stand-in emits for cli. Claude
// runs with the production adapter's injected stream-json output; codex and
// pi print plain text.
func captureCLIRaw(cli string) string {
	if cli == "claude" {
		return `{"type":"assistant","message":{"content":[{"type":"text","text":"raw stdout turn 1 from claude"}]}}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"result":"FINAL claude turn 1"}` + "\n"
	}
	return "raw stdout turn 1 from " + cli + "\nCompleted the tool request\n"
}

func TestLaunchJournalLegacyDisableFlagStrippedAndRecorded(t *testing.T) {
	withoutNamespaceSandbox(t)
	// A legacy configuration still carries --no-session: the launch strips
	// it before exec, the CLI stand-in therefore runs with persistence on,
	// and the removal stays observable without skipping capture. No journal
	// option is passed: the production durable journal does the capture, and
	// the raw stream and the native session are read back from the permanent
	// original store after the private CLI directory is cleaned up.
	repo, bin, dir := launchFixture(t)
	lead := append(captureCLIFixture(t, bin, "pi", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
	}), configuredCLIArgs("pi", true)...)
	sink := &memSink{repo: repo}
	adir := t.TempDir()
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-nosess"
	j.Digest = "d-ljournal-nosess"
	sink.artifactRoot = adir
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("a legacy no-session configuration must keep working: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("stripped lead must complete normally: %+v", res)
	}
	if !sink.hasEvent("note", "removed from the launch argv") || !sink.hasEvent("note", "--no-session") {
		t.Fatalf("the stripped legacy flag must leave an observable note: %+v", sink.kinds())
	}
	for _, e := range sink.events {
		if e.Kind == "note" && strings.Contains(e.Text, "runs without persisted native sessions") {
			t.Fatalf("a stripped launch must not degrade to metadata-only capture: %+v", e.Text)
		}
	}
	nativeDir := captureNativeDir(t, bin, "pi")
	if want := filepath.Join(dir, "sessions", fmt.Sprintf("%x", "lead"), "g1"); nativeDir != want {
		t.Fatalf("native source %q must be the persistent lead session dir %q", nativeDir, want)
	}
	if _, err := os.Stat(nativeDir); err != nil {
		t.Fatalf("the persistent lead session directory must remain available for reuse within the claim: %v", err)
	}
	verifyDurableCapture(t, adir, dir, sink, durableCaptureWant{
		cli:       "pi",
		nativeDir: nativeDir,
		nativeRel: captureCLINativeRel("pi"),
		raw:       captureCLIRaw("pi"),
		native:    "native turn 1 from pi\n",
	})
}

func captureNativeDir(t *testing.T, bin, cli string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, cli+"-fixture", "lines.native-dir"))
	if err != nil {
		t.Fatalf("the stand-in must have recorded its private CLI state dir: %v", err)
	}
	return strings.TrimSpace(string(b))
}

// captureCLIFixture builds a stand-in named exactly cli (codex, claude or
// pi): it records each invocation's effective argv one argument per line,
// reads its prompt from stdin, writes one native session file into the
// private CLI state directory the launch configured (CODEX_HOME,
// CLAUDE_CONFIG_DIR or PI_CODING_AGENT_DIR), emits raw stdout and calls the
// real ephemeral MCP endpoint through the same channel the production
// adapter injects for that CLI (codex -c mcp_servers.clickvibe.url=...,
// claude --mcp-config JSON, pi CLICKVIBE_MCP env). The name is the adapter
// key: the private CLI state and the journal roots key on the argv base
// name.
func captureCLIFixture(t *testing.T, bin, cli string, lines []string) []string {
	t.Helper()
	sub := filepath.Join(bin, cli+"-fixture")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(sub, "lines")
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nativeRel := captureCLINativeRel(cli)
	stateVar := map[string]string{
		"codex":  "CODEX_HOME",
		"claude": "CLAUDE_CONFIG_DIR",
		"pi":     "PI_CODING_AGENT_DIR",
	}[cli]
	if nativeRel == "" || stateVar == "" {
		t.Fatalf("unsupported fixture CLI %q", cli)
	}
	var sh strings.Builder
	fmt.Fprintf(&sh, "#!/bin/sh\nd=%q\n", data)
	sh.WriteString(`n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n"
printf '%s\n' "$0" > "$d.argv-$n"
for a in "$@"; do printf '%s\n' "$a"; done >> "$d.argv-$n"
cat > "$d.in-$n.md"
url="${CLICKVIBE_MCP:-}"
outfmt=""
while [ $# -gt 0 ]; do
  case "$1" in
    --mcp-config)
      if [ $# -ge 2 ]; then
        url=$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$2" | head -1)
        shift 2
      else shift; fi ;;
    -c)
      if [ $# -ge 2 ]; then
        case "$2" in
          mcp_servers.clickvibe.url=*) u=${2#mcp_servers.clickvibe.url=}; url=$(echo "$u" | tr -d '"') ;;
        esac
        shift 2
      else shift; fi ;;
    --output-format)
      if [ $# -ge 2 ]; then outfmt="$2"; shift 2; else shift; fi ;;
    *) shift ;;
  esac
done
`)
	fmt.Fprintf(&sh, "dir=\"${%s:-}\"\n", stateVar)
	sh.WriteString("echo \"$dir\" > \"$d.native-dir\"\n")
	sh.WriteString("[ -n \"$dir\" ] || exit 41\n")
	fmt.Fprintf(&sh, "mkdir -p \"$dir/%s\"\n", path.Dir(nativeRel))
	fmt.Fprintf(&sh, "echo \"native turn $n from %s\" > \"$dir/%s\"\n", cli, nativeRel)
	fmt.Fprintf(&sh, "echo \"$dir/%s\" > \"$d.native-path\"\n", nativeRel)
	sh.WriteString("[ -n \"$url\" ] || exit 42\n")
	call := fmt.Sprintf(`params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$url" >/dev/null || exit 23
fi
`, data)
	if cli == "claude" {
		sh.WriteString("if [ \"$outfmt\" = stream-json ]; then\n")
		sh.WriteString("  echo '{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"raw stdout turn '\"$n\"' from claude\"}]}}'\n")
		sh.WriteString(call)
		sh.WriteString("  echo '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"FINAL claude turn '\"$n\"'\"}'\n")
		sh.WriteString("else\n")
		sh.WriteString("  echo \"raw stdout turn $n from claude\"\n")
		sh.WriteString(call)
		sh.WriteString("  echo \"Completed the tool request\"\n")
		sh.WriteString("fi\n")
	} else {
		fmt.Fprintf(&sh, "echo \"raw stdout turn $n from %s\"\n", cli)
		sh.WriteString(call)
		sh.WriteString("echo \"Completed the tool request\"\n")
	}
	script := filepath.Join(sub, cli)
	if err := os.WriteFile(script, []byte(sh.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

type durableCaptureWant struct {
	cli       string
	nativeDir string
	nativeRel string
	raw       string
	native    string
}

// verifyDurableCapture checks one finished production run's durable
// evidence (#705 acceptance): the journal summary names the CLI, an ok
// outcome and no disabled-by-flag gap; every recorded file — the raw
// stdout body, the native session file and the metadata — reads back
// byte-exact from the permanent original store, and the archived metadata
// keeps the private CLI state dir out (#642: it is a claim-scoped local
// recovery fact, never an archived original); the private CLI state
// directory the CLI wrote into is gone (cleaned up after the native files
// were spooled), and no confirmed spool remains in the claim, so only the
// archive still holds the evidence.
func verifyDurableCapture(t *testing.T, adir, claimDir string, sink *memSink, want durableCaptureWant) {
	t.Helper()
	var summaryText string
	found := false
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind != p.JournalKind || e.Agent != "lead" {
			continue
		}
		// #642 evidence records (tool, lifecycle, check) share the
		// journal event kind but name their own producer kind; only a
		// launch summary has no producer kind.
		var parsed p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &parsed) == nil && parsed.Kind != "" {
			continue
		}
		if found {
			sink.mu.Unlock()
			t.Fatalf("one lead launch expected, got several summaries")
		}
		summaryText = e.Text
		found = true
	}
	sink.mu.Unlock()
	if !found {
		t.Fatalf("no journal summary for the lead launch: %+v", sink.kinds())
	}
	var js p.JournalSummary
	if err := json.Unmarshal([]byte(summaryText), &js); err != nil {
		t.Fatalf("journal summary: %v", err)
	}
	if js.CLI != want.cli || js.Outcome != LaunchOK || js.Member != "lead" || js.Role != "lead" || js.Launch != 1 || js.Attempt != 1 {
		t.Fatalf("summary must name the CLI and a completed lead launch: %+v", js)
	}
	for _, g := range js.Gaps {
		if strings.Contains(g, "disabled-by-flag") {
			t.Fatalf("a sanitized launch must not record a disabled-by-flag gap: %v", js.Gaps)
		}
	}
	bodies := map[string][]byte{}
	for _, en := range js.Files {
		got, _ := readPublishedOriginal(t, adir, en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read back %d bytes, recorded %d", en.Rel, len(got), en.Size)
		}
		bodies[en.Rel] = got
	}
	rawBody, ok := bodies["bodies/stdout.raw"]
	if !ok {
		t.Fatalf("raw stdout body missing from archive files: %+v", js.Files)
	}
	if string(rawBody) != want.raw {
		t.Fatalf("raw stdout body must read back byte-exact from the archive, got %q want %q", rawBody, want.raw)
	}
	nativeRel := nativeSpoolPrefix + "/" + want.nativeRel
	nativeBody, ok := bodies[nativeRel]
	if !ok {
		t.Fatalf("native session %s missing from archive files: %+v", nativeRel, js.Files)
	}
	if string(nativeBody) != want.native {
		t.Fatalf("native session body must read back byte-exact from the archive, got %q want %q", nativeBody, want.native)
	}
	metaBody, ok := bodies[p.JournalMetaName]
	if !ok {
		t.Fatalf("metadata body missing from archive files: %+v", js.Files)
	}
	var meta p.JournalSummary
	if err := json.Unmarshal(metaBody, &meta); err != nil {
		t.Fatalf("archived metadata: %v", err)
	}
	if meta.NativeSource != "" {
		t.Fatalf("archived metadata must not carry the claim-scoped native source %q", meta.NativeSource)
	}
	if meta.CLI != want.cli || meta.Outcome != LaunchOK {
		t.Fatalf("archived metadata must name the CLI and completed launch: %+v", meta)
	}
	for _, g := range meta.Gaps {
		if strings.Contains(g, "disabled-by-flag") {
			t.Fatalf("archived metadata must not record a disabled-by-flag gap: %v", meta.Gaps)
		}
	}
	// Persistent member session directories under claim/sessions remain
	// available for reuse within the claim (cleaned up when claimDir is
	// removed); ephemeral cli-* directories are removed right after spool.
	if strings.HasPrefix(want.nativeDir, filepath.Join(claimDir, "sessions")+string(filepath.Separator)) {
		if _, err := os.Stat(want.nativeDir); err != nil {
			t.Fatalf("the persistent member session directory must remain available within the claim: %v", err)
		}
	} else if _, err := os.Stat(want.nativeDir); !os.IsNotExist(err) {
		t.Fatalf("the private CLI state directory must be cleaned up after the spool: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(claimDir, p.JournalRoot)); err == nil {
		if len(entries) != 0 {
			t.Fatalf("confirmed spools must be removed from the claim: %v", entries)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("claim journal root unreadable: %v", err)
	}
}

// Production-path CLI stand-in coverage (#705 acceptance): for codex,
// claude and pi, with no extra configuration and with a legacy
// persistence-disable configuration, an actual Run always durably captures
// the launch — the effective argv the CLI received keeps the configured
// arguments (and adapter-injected MCP/stream flags) with no disable flag,
// the native session the CLI wrote into its private state directory and
// the raw stdout stream read back byte-exact from the permanent original
// store after the private directory was cleaned up. No journal option is
// involved anywhere: the production durable journal captures. These are
// stand-in CLIs over the real launch pipeline — the real codex, claude and
// pi executables are not exercised here.
func TestLaunchJournalProductionCaptureCodexClaudePi(t *testing.T) {
	withoutNamespaceSandbox(t)
	useClaudeCaptureScratch(t)
	line := `{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`
	cases := []struct {
		cli  string
		flag string // legacy persistence-disable flag, "" = default config
	}{
		{"codex", ""},
		{"codex", "--ephemeral"},
		{"claude", ""},
		{"claude", "--no-session-persistence"},
		{"pi", ""},
		{"pi", "--no-session"},
	}
	for _, tc := range cases {
		name := tc.cli
		legacy := tc.flag != ""
		if legacy {
			name += "-legacy"
		}
		t.Run(name, func(t *testing.T) {
			repo, bin, dir := launchFixture(t)
			// Configure the actual executable path even when TMPDIR uses /var.
			bin, err := filepath.EvalSymlinks(bin)
			if err != nil {
				t.Fatal(err)
			}
			lead := append(captureCLIFixture(t, bin, tc.cli, []string{line}), configuredCLIArgs(tc.cli, legacy)...)
			sink := &memSink{repo: repo}
			adir := t.TempDir()
			models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/prodcap-" + name
			j.Digest = "d-prodcap-" + name
			sink.artifactRoot = adir
			res, err := Run(context.Background(), j, models, dir, sink)
			if err != nil || res.Status != "no_changes" {
				t.Fatalf("%s run must complete: %v %+v", name, err, res)
			}
			// The effective argv the stand-in actually received through the
			// real exec plumbing: configured args remain (minus a stripped
			// legacy flag), the adapter-injected MCP/stream flags are there,
			// and no persistence-disable flag reaches the CLI.
			argvRaw, err := os.ReadFile(filepath.Join(bin, tc.cli+"-fixture", "lines.argv-1"))
			if err != nil {
				t.Fatalf("the stand-in must have been launched through the real pipeline: %v", err)
			}
			gotArgs := strings.Split(strings.TrimSuffix(string(argvRaw), "\n"), "\n")
			if len(gotArgs) == 0 || gotArgs[0] != lead[0] {
				t.Fatalf("effective argv must start with the configured executable: %v", gotArgs)
			}
			wantTail := configuredCLIArgs(tc.cli, false)
			if len(gotArgs) <= len(wantTail) || !slices.Equal(gotArgs[len(gotArgs)-len(wantTail):], wantTail) {
				t.Fatalf("%s effective argv = %v, want configured tail %v", tc.cli, gotArgs, wantTail)
			}
			for _, a := range gotArgs[1:] {
				if flag := nativeDisableFlag(tc.cli, a); flag != "" {
					t.Fatalf("persistence-disable flag %s reached the CLI argv: %v", flag, gotArgs)
				}
			}
			switch tc.cli {
			case "codex":
				injected := false
				for _, a := range gotArgs[1:] {
					if strings.HasPrefix(a, "mcp_servers.clickvibe.url=") {
						injected = true
						break
					}
				}
				if !injected {
					t.Fatalf("codex argv must carry the adapter's MCP config: %v", gotArgs)
				}
			case "claude":
				if i := slices.Index(gotArgs, "--output-format"); i < 0 || i+1 >= len(gotArgs) || gotArgs[i+1] != "stream-json" {
					t.Fatalf("claude -p argv must get stream-json from the adapter: %v", gotArgs)
				}
				if !slices.Contains(gotArgs, "--verbose") || !slices.Contains(gotArgs, "--mcp-config") {
					t.Fatalf("claude argv must carry the adapter's verbose and MCP config: %v", gotArgs)
				}
			case "pi":
				if !slices.Contains(gotArgs, "-e") {
					t.Fatalf("pi argv must carry the adapter's extension flag: %v", gotArgs)
				}
			}
			if legacy {
				if !sink.hasEvent("note", "removed from the launch argv") || !sink.hasEvent("note", tc.flag) {
					t.Fatalf("the stripped legacy flag must leave an observable note: %+v", sink.kinds())
				}
				for _, e := range sink.events {
					if e.Kind == "note" && strings.Contains(e.Text, "runs without persisted native sessions") {
						t.Fatalf("a stripped launch must not degrade to metadata-only capture: %+v", e.Text)
					}
				}
			} else if sink.hasEvent("note", "removed from the launch argv") {
				t.Fatalf("a default configuration must not emit a legacy-flag removal note: %+v", sink.kinds())
			}
			// The native source is the Lead's persistent session directory under
			// the claim; it is spooled into the archive and retained for reuse
			// within the claim.
			nativeDir := captureNativeDir(t, bin, tc.cli)
			if want := filepath.Join(dir, "sessions", fmt.Sprintf("%x", "lead"), "g1"); nativeDir != want {
				t.Fatalf("native source %q must be the persistent lead session dir %q", nativeDir, want)
			}
			nativePathRaw, err := os.ReadFile(filepath.Join(bin, tc.cli+"-fixture", "lines.native-path"))
			if err != nil {
				t.Fatalf("the stand-in must have written its native session: %v", err)
			}
			nativePath := strings.TrimSpace(string(nativePathRaw))
			if nativePath != filepath.Join(nativeDir, filepath.FromSlash(captureCLINativeRel(tc.cli))) {
				t.Fatalf("native session path %q must be inside the private state dir %q", nativePath, nativeDir)
			}
			verifyDurableCapture(t, adir, dir, sink, durableCaptureWant{
				cli:       tc.cli,
				nativeDir: nativeDir,
				nativeRel: captureCLINativeRel(tc.cli),
				raw:       captureCLIRaw(tc.cli),
				native:    "native turn 1 from " + tc.cli + "\n",
			})
		})
	}
}

func TestCLIJournalRootsAndOutcomeClassification(t *testing.T) {
	if got := CLIJournalRoots([]string{"/x/codex"}); len(got) != 2 || got[0] != "sessions" || got[1] != "history.jsonl" {
		t.Fatalf("codex roots: %v", got)
	}
	if got := CLIJournalRoots([]string{"/x/claude"}); len(got) != 1 || got[0] != "projects" {
		t.Fatalf("claude roots: %v", got)
	}
	if got := CLIJournalRoots([]string{"/x/pi"}); len(got) != 1 || got[0] != "sessions" {
		t.Fatalf("pi roots: %v", got)
	}
	if got := CLIJournalRoots([]string{"/x/other"}); got != nil {
		t.Fatalf("unknown CLI must report no guessed roots: %v", got)
	}
	if got := CLIJournalRoots(nil); got != nil {
		t.Fatalf("empty argv: %v", got)
	}
	if sessionlessFlag([]string{"pi", "--no-session"}) != "--no-session" {
		t.Fatalf("pi --no-session must be detected")
	}
	if sessionlessFlag([]string{"codex", "--ephemeral"}) != "--ephemeral" {
		t.Fatalf("codex --ephemeral must be detected")
	}
	if sessionlessFlag([]string{"claude", "--no-session"}) != "" {
		t.Fatalf("claude has no known disable flag")
	}
	clean, removed := sanitizeSessionlessArgs([]string{"pi", "--no-session", "-p"})
	if len(removed) != 1 || removed[0] != "--no-session" || len(clean) != 2 {
		t.Fatalf("pi --no-session must be stripped: %v %v", clean, removed)
	}
	clean, removed = sanitizeSessionlessArgs([]string{"codex", "exec", "--ephemeral=true", "-"})
	if len(removed) != 1 || removed[0] != "--ephemeral" {
		t.Fatalf("codex --ephemeral=true must be stripped as --ephemeral: %v %v", clean, removed)
	}
	clean, removed = sanitizeSessionlessArgs([]string{"codex", "exec", "--ephemeral=false", "-"})
	if len(removed) != 0 || len(clean) != 4 {
		t.Fatalf("an explicit false value must be kept: %v %v", clean, removed)
	}
	clean, removed = sanitizeSessionlessArgs([]string{"claude", "-p", "--no-session-persistence", "--"})
	if len(removed) != 1 || len(clean) != 3 {
		t.Fatalf("claude flag before terminator stripped: %v %v", clean, removed)
	}
	clean, removed = sanitizeSessionlessArgs([]string{"pi", "-p", "--", "--no-session"})
	if len(removed) != 0 || len(clean) != 4 {
		t.Fatalf("flags after the terminator must be kept: %v %v", clean, removed)
	}
	clean, removed = sanitizeSessionlessArgs([]string{"other", "--no-session"})
	if len(removed) != 0 || len(clean) != 2 {
		t.Fatalf("an unknown CLI must keep its argv: %v %v", clean, removed)
	}
	orig := []string{"pi", "--no-session", "-p"}
	clean, removed = sanitizeSessionlessArgs(orig)
	if orig[1] != "--no-session" || len(removed) != 1 {
		t.Fatalf("the configured argv must never be mutated: %v", orig)
	}
	if o, _ := classifyLaunchOutcome(nil, false, "", false, false); o != LaunchOK {
		t.Fatalf("plain success: %s", o)
	}
	if o, _ := classifyLaunchOutcome(fmt.Errorf("boom"), false, "", true, false); o != LaunchError {
		t.Fatalf("plain error: %s", o)
	}
	if o, _ := classifyLaunchOutcome(nil, false, "", false, true); o != LaunchCancelled {
		t.Fatalf("cancelled: %s", o)
	}
}

// With no journal option at all, Run still attaches the production durable
// journal (#705): the same fixture succeeds, the exec plumbing keeps its
// contracts, and the lead launch is captured.
func TestRunWithoutJournalOptionKeepsBaselineBehaviour(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	lead := loggedModel(t, bin, "lead", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"quiet"}}`,
	})
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-nil"
	j.Digest = "d-ljournal-nil"
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil || res.Status != "no_changes" {
		t.Fatalf("baseline run must be unchanged: %v %+v", err, res)
	}
	if !sink.hasEvent(p.JournalKind, "") {
		t.Fatalf("the production default must still durably capture the launch: %+v", sink.kinds())
	}
}

func truncateForTest(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

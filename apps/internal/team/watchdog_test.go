package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// hangOrWorkWorker runs one script for all workers: the member id decides
// whether the session goes silently dead or does a quick real edit.
func hangOrWorkWorker(t *testing.T, bin string) []string {
	t.Helper()
	script := filepath.Join(bin, "worker")
	sh := `#!/bin/sh
id=$(sed -n '1s/^Agent: //p')
if [ "$id" = "hung" ]; then
  sleep 30
  exit 9
fi
echo ok > q.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"fast"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo done
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// toolRunningWorker keeps a tool call in flight for a long stretch before
// finishing, so the test can prove the watchdog spares real work.
func toolRunningWorker(t *testing.T, bin string) []string {
	t.Helper()
	script := filepath.Join(bin, "worker")
	sh := fmt.Sprintf(`#!/bin/sh
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_exec","arguments":{"command":"sleep %d; echo built"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo ok > q.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"tool ran to the end"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo done
`, 2)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// TestWatchdogKillsSilentMember: a member whose model session goes silent
// is terminated by the no-progress watchdog well inside the round timeout.
// The failure reaches the Lead as a note, the team keeps working and the
// other member's delivered result is integrated and published normally.
// The terminated session's process group was recorded for crash recovery.
func TestWatchdogKillsSilentMember(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/watchdog-hang"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"hung","task":"hang"},{"id":"quick","task":"be quick"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := hangOrWorkWorker(t, bin)
	reviewer := fakeModelIn(t, bin, "review", `echo reviewer-start >&2; test -f q.txt || exit 15`, []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	// The healthy reviewer's startup under parallel suite load can take
	// longer than a one-second bound; the silent hung worker still dies well
	// inside the round timeout.
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, NoProgressSeconds: 3}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("the healthy member's result must still publish, got %q (%s)", res.Status, res.Summary)
	}
	if n := countEvents(sink, "watchdog", "watchdog: no progress"); n != 1 {
		t.Fatalf("expected a single unambiguous termination marker, got %d", n)
	}
	if !sink.hasEvent("note", "watchdog: no progress") {
		t.Fatalf("the watchdog failure must reach the Lead: %v", sink.kinds())
	}
	if got := countEvents(sink, "failure", "watchdog: no progress"); got != 1 {
		t.Fatalf("one watchdog termination recorded, got %d", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, p.SessionsFile))
	if err != nil || len(p.ParseSessionRecords(data)) == 0 {
		t.Fatalf("the session process group must be recorded for crash recovery: %v", err)
	}
}

// TestWatchdogSparesInFlightTool: a member running a long command through a
// tool is working. With the no-progress bound far below the tool run, the
// watchdog must not fire while the tool is in flight and the round must
// complete normally.
func TestWatchdogSparesInFlightTool(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/watchdog-tool"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"builder","task":"run the long check"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := toolRunningWorker(t, bin)
	reviewer := fakeModelIn(t, bin, "review", `test -f q.txt || exit 15`, []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 40, NoProgressSeconds: 1,
		ShellFallback: worker}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("a member working inside a tool must finish its round, got %q (%s)", res.Status, res.Summary)
	}
	if got := countEvents(sink, "failure", "watchdog"); got != 0 {
		t.Fatalf("an in-flight tool must never be watchdog-killed, failures=%d", got)
	}
	if got := countEvents(sink, "tool_result", "built"); got == 0 {
		t.Fatalf("the long tool call must have run to its end")
	}
}

// TestWatchdogIdleTracking: the tracker counts only eventless time; an
// in-flight tool call keeps the session busy and refreshes the clock on
// both ends.
func TestWatchdogIdleTracking(t *testing.T) {
	prog := newProgressTracker()
	base := time.Now()
	idle, busy := prog.idle(base.Add(10 * time.Second))
	if busy || idle < 10*time.Second {
		t.Fatalf("idle before any event: %v %v", idle, busy)
	}
	prog.begin()
	_, busy = prog.idle(base.Add(20 * time.Second))
	if !busy {
		t.Fatal("an in-flight tool call must mark the session busy")
	}
	prog.end()
	idle, _ = prog.idle(time.Now().Add(10 * time.Second))
	if idle >= 15*time.Second {
		t.Fatalf("the tool's end must refresh the clock (would be ~20s unrefreshed): %v", idle)
	}
}

// TestSessionRecordRoundTrip: the recorded line survives parsing with the
// group id and start marker intact, and malformed lines are skipped.
func TestSessionRecordRoundTrip(t *testing.T) {
	data := []byte(p.FormatSessionRecord(4321, "Fri Dec 19 10:00:00 2026") +
		"garbage\npgid\npgid x y\npgid 0 fine\n" +
		p.FormatSessionRecord(99, "Sat Dec 20 01:02:03 2027"))
	recs := p.ParseSessionRecords(data)
	if len(recs) != 2 || recs[0].Pgid != 4321 || recs[0].Started != "Fri Dec 19 10:00:00 2026" || recs[1].Pgid != 99 {
		t.Fatalf("round trip: %+v", recs)
	}
	if !strings.HasPrefix(p.FormatSessionRecord(7, "x"), "pgid 7 x") {
		t.Fatal("record format")
	}
}

// TestProcessStartMatchesSameProcess: the start marker of a live process is
// stable across reads, which is what lets the sweep tell a stray session
// from a reused pid.
func TestProcessStartMatchesSameProcess(t *testing.T) {
	if !useProcessStartFixtureIfDenied(t) {
		t.Parallel()
	}
	cmd := startTestSleeper(t)
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()
	pid := cmd.Process.Pid
	first, err := p.ProcessStart(pid)
	if err != nil || first == "" {
		t.Fatalf("ProcessStart: %q %v", first, err)
	}
	second, err := p.ProcessStart(pid)
	if err != nil || second != first {
		t.Fatalf("the start marker must be stable: %q vs %q (%v)", first, second, err)
	}
	if _, err := p.ProcessStart(2147483647); err == nil {
		t.Fatalf("a non-existent process must yield an error")
	}
}

// TestSessionRecordAppendOnly: records accumulate without bound — a
// truncation could drop a still-alive group after a long, spawn-heavy run —
// and an append-only record can never let a read failure overwrite the
// old entries.
func TestSessionRecordAppendOnly(t *testing.T) {
	t.Parallel()
	tr := &team{dir: t.TempDir(), sink: &memSink{}}
	for i := 0; i < 150; i++ {
		tr.recordSession(os.Getpid())
	}
	data, err := os.ReadFile(filepath.Join(tr.dir, p.SessionsFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(p.ParseSessionRecords(data)); got != 150 {
		t.Fatalf("no recorded group may ever be truncated away: got %d records", got)
	}
}

// TestRecordSessionFailureIsReported: a start marker that cannot be read
// and a record file that cannot be written are each reported as a bounded,
// redacted note — never silently dropped — while the caller returns
// normally, so one member's recording failure never blocks the others.
func TestRecordSessionFailureIsReported(t *testing.T) {
	t.Parallel()
	// A process group whose leader is already reaped: ProcessStart fails.
	cmd := startTestSleeper(t)
	pid := cmd.Process.Pid
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	tr := &team{dir: t.TempDir(), sink: &memSink{}}
	tr.recordSession(pid)
	if !tr.sink.(*memSink).hasEvent("note", "record session group") {
		t.Fatalf("an unreadable start must be reported, got %v", tr.sink.(*memSink).kinds())
	}
	// A record path that cannot be opened: the session file is a directory.
	tr2 := &team{dir: t.TempDir(), sink: &memSink{}}
	if err := os.MkdirAll(filepath.Join(tr2.dir, p.SessionsFile), 0o700); err != nil {
		t.Fatal(err)
	}
	tr2.recordSession(os.Getpid())
	if !tr2.sink.(*memSink).hasEvent("note", "record session group") {
		t.Fatalf("a failed record write must be reported, got %v", tr2.sink.(*memSink).kinds())
	}
}

// TestRecordSessionFailureRedactsClaimDir: the report names the failure
// without the claim directory — the raw path carries the claim name, the
// credential the Runner authenticates with, so only a bounded placeholder
// reaches the log.
func TestRecordSessionFailureRedactsClaimDir(t *testing.T) {
	t.Parallel()
	tr := &team{dir: t.TempDir(), sink: &memSink{}}
	if err := os.MkdirAll(filepath.Join(tr.dir, p.SessionsFile), 0o700); err != nil {
		t.Fatal(err)
	}
	tr.recordSession(os.Getpid())
	s := tr.sink.(*memSink)
	if !s.hasEvent("note", "record session group") {
		t.Fatalf("the failed record must be reported, got %v", s.kinds())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if strings.Contains(e.Text, tr.dir) {
			t.Fatalf("the note must not carry the raw claim directory: %s", e.Text)
		}
	}
}

// TestRunCheckRecordsProcessGroup: a project check is a subprocess of the
// claim like any model session — its process group is recorded for the
// crash sweep, so a crash mid-check cannot leave the check running.
func TestRunCheckRecordsProcessGroup(t *testing.T) {
	t.Parallel()
	tr := &team{dir: t.TempDir(), models: p.Models{TimeoutSeconds: 15}, sink: &memSink{}}
	wt := t.TempDir()
	out, err := tr.runCheck(context.Background(), []string{"sh", "-c", "echo checked"}, wt)
	if err != nil || strings.TrimSpace(out) != "checked" {
		t.Fatalf("runCheck: %q %v", out, err)
	}
	data, rerr := os.ReadFile(filepath.Join(tr.dir, p.SessionsFile))
	if rerr != nil {
		t.Fatalf("the check's process group must be recorded: %v", rerr)
	}
	recs := p.ParseSessionRecords(data)
	if len(recs) == 0 {
		t.Fatal("the recorded check group is missing")
	}
	alive := false
	for _, rec := range recs {
		if probeTestGroup(t, rec.Pgid) == nil {
			if st, e := p.ProcessStart(rec.Pgid); e == nil && st == rec.Started {
				alive = true
			}
		}
	}
	if alive {
		t.Fatal("the check already exited; the record exists for crash recovery only")
	}
}

// findAWK resolves a working POSIX awk interpreter for the silent-CPU load
// fixture. /usr/bin/awk can be a broken alternatives symlink on some hosts,
// so every candidate is actually executed once; only the verified absolute
// path is authorized into the generated claude script, and the script uses it
// for nothing beyond the load program.
func findAWK(t *testing.T) string {
	t.Helper()
	// sandboxRuntimeInterpreterPath mirrors the closed sandbox root: the
	// Linux boundary binds exactly /usr, /bin, /sbin and /lib* (never /etc,
	// /usr/local or Homebrew prefixes, see fsbox_linux.go) and the macOS
	// profile grants the Apple-shipped /usr/bin plus the synthetic /bin and
	// /sbin (fsbox_darwin.go). A fully resolved regular file under these
	// roots is present inside the sandbox; anything else is not.
	sandboxRuntimeInterpreterPath := func(p string) bool {
		if p == "/usr/local" || containsPath("/usr/local", p) {
			return false
		}
		for _, root := range []string{"/usr", "/bin", "/sbin"} {
			if p == root || containsPath(root, p) {
				return true
			}
		}
		return false
	}
	candidates := []string{"awk", "gawk", "mawk"}
	for _, name := range candidates {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		// The sandbox closes the filesystem, so the interpreter must be
		// resolved to its real file and that file must sit inside the bound
		// system runtime. On Debian/Ubuntu, LookPath can return
		// /usr/bin/awk, a alternatives symlink running through
		// /etc/alternatives: the chain executes on the host, but /etc is not
		// mounted inside the sandbox, so the same path dangles there and
		// exec fails with ENOENT ("/usr/bin/awk: not found", the claude run
		// then exits 45). Resolution happens once here, on the host, where
		// the full chain is visible.
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !sandboxRuntimeInterpreterPath(real) {
			continue
		}
		// Probe the resolved real path with a bounded duration: a wedged
		// candidate must not hang the fixture. The probe command vector
		// (path + program argument) matches how the interpreter is actually
		// invoked by the load below, so the verified path is probed exactly
		// as it will be run — and it is the exact literal the generated
		// script embeds, so the probe covers the sandbox-visible spelling.
		probe, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = exec.CommandContext(probe, real, "BEGIN{exit 0}").Run()
		cancel()
		if err == nil {
			return real
		}
	}
	t.Fatalf("no working awk interpreter for the silent-CPU load fixture (tried %v); /usr/bin/awk may be a broken alternatives symlink", candidates)
	return ""
}

// TestFindAWKReturnsSandboxVisibleRealFile pins the sandbox-visibility
// invariant findAWK must hold: the returned interpreter is the fully
// resolved real file (no remaining symlink chain), it sits inside the closed
// system runtime the sandbox binds, and the exact literal probes
// successfully — the shape the hosted-CI failure violated when the fixture
// embedded the host-visible /usr/bin/awk alternatives symlink whose chain
// left the bound runtime through /etc.
func TestFindAWKReturnsSandboxVisibleRealFile(t *testing.T) {
	got := findAWK(t)
	real, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("returned path does not resolve on the host: %v", err)
	}
	if real != got {
		t.Fatalf("returned path %q still carries a symlink chain (resolves to %q); the sandbox would see the chain, not the file", got, real)
	}
	if got == "/usr/local" || containsPath("/usr/local", got) {
		t.Fatalf("returned path %q is under /usr/local, which the sandbox never mounts", got)
	}
	inRuntime := false
	for _, root := range []string{"/usr", "/bin", "/sbin"} {
		if got == root || containsPath(root, got) {
			inRuntime = true
		}
	}
	if !inRuntime {
		t.Fatalf("returned path %q is outside the bound system runtime /usr, /bin, /sbin; it would dangle inside the sandbox", got)
	}
	probe, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(probe, got, "BEGIN{exit 0}").Run(); err != nil {
		t.Fatalf("resolved interpreter %q does not run as invoked: %v", got, err)
	}
}

// fakeClaudeReviewer creates an executable named "claude" that simulates
// production `claude -p` reviewer behavior: verifies whether stream-json was
// injected, runs built-in work longer than NoProgressSeconds, calls cv_approve
// via the --mcp-config endpoint, and emits either stream-json or plain text.
func fakeClaudeReviewer(t *testing.T, bin string, mode string) string {
	t.Helper()
	script := filepath.Join(bin, "claude")
	awkPath := ""
	if mode == "silent_cpu" {
		awkPath = findAWK(t)
	}
	sh := fmt.Sprintf(`#!/bin/sh
mode=%q
mcp_cfg=""
got_stream=0
got_verbose=0
got_explicit_text=0
while [ $# -gt 0 ]; do
  case "$1" in
    --mcp-config) mcp_cfg="$2"; shift 2 ;;
    --output-format)
      if [ "$2" = "stream-json" ]; then got_stream=1; fi
      if [ "$2" = "text" ]; then got_explicit_text=1; fi
      shift 2
      ;;
    --verbose) got_verbose=1; shift ;;
    *) shift ;;
  esac
done
url=$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$mcp_cfg")
[ -n "$url" ] || exit 41
if [ "$mode" = "stream" ]; then
  [ "$got_stream" = "1" ] && [ "$got_verbose" = "1" ] || exit 42
  printf '{"type":"system","subtype":"init"}\n'
  for i in 1 2 3 4; do
    sleep 0.4
    printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%%s","name":"Read"}]}}\n' "$i"
    printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t%%s","content":"RAW_STREAM_TOOL_BLOB_%%s"}]}}\n' "$i" "$i"
  done
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"claude review ok"}}}' "$url" >/dev/null || exit 43
  printf '{"type":"result","subtype":"success","is_error":false,"result":"Clean claude review output"}\n'
  exit 0
fi
if [ "$mode" = "silent_cpu" ]; then
  [ "$got_stream" = "0" ] && [ "$got_explicit_text" = "1" ] || exit 44
  # Silent built-in work (no stdout, no MCP calls) of continuous CPU well above
  # the 1s NoProgressSeconds boundary. Continuous CPU keeps nonzero growth in
  # every watchdog tick's process-tree sample even under CPU contention;
  # splitting it with sleeps would leave silent windows where the idle
  # boundary can pass and trigger a false kill. The loop count is sized from
  # measured wall times of this exact program, not estimates: 60M iterations
  # take ~2.4s under gawk and ~1.6s under mawk on the development host, so the
  # margin above 1s stays over 0.5s on the slowest verified interpreter.
  # awk_path is the verified awk interpreter resolved by the test; the checksum
  # proves the load really executed — a missing, broken or miscomputing
  # interpreter exits nonzero and fails the claude run (exit 45).
  "%s" -v n=60000000 'BEGIN { s=0; for (j=0; j<n; j++) s += j; if (s != n*(n-1)/2) exit 46; }' </dev/null >/dev/null || exit 45
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"silent cpu ok"}}}' "$url" >/dev/null || exit 47
  printf 'Plain text claude output\n'
  exit 0
fi
exit 49
`, mode, awkPath)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// TestWatchdogSparesStreamingClaudeBuiltinTools: using a production-style
// `claude -p` reviewer config (without manually setting --output-format),
// ClickVibe enables stream-json automatically, keeps the watchdog alive across
// built-in tool loops longer than NoProgressSeconds, and extracts clean final
// text without leaking raw stream-json into model_out.
func TestWatchdogSparesStreamingClaudeBuiltinTools(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/watchdog-claude-stream"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"write file"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo ok > q.txt`, []string{`{"name":"cv_done","arguments":{"summary":"done"}}`})
	claudeBin := fakeClaudeReviewer(t, bin, "stream")
	reviewer := []string{claudeBin, "-p", "--model", "glm-5.3", "--no-session-persistence", "--setting-sources", "user", "--tools", "Read,Grep,Glob,Bash,Edit,Write,Skill", "--allowedTools", "Read,Grep,Glob,Bash,Edit,Write,Skill"}
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, NoProgressSeconds: 1}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %q (%s)", res.Status, res.Summary)
	}
	if got := countEvents(sink, "watchdog", "watchdog"); got != 0 {
		t.Fatalf("active streaming claude reviewer must not be watchdog-killed, got %d", got)
	}
	if !sink.hasEvent("model_out", "Clean claude review output") {
		t.Fatalf("expected extracted clean text in model_out, events=%v", sink.kinds())
	}
	if sink.hasEvent("model_out", "RAW_STREAM_TOOL_BLOB_") {
		t.Fatal("raw stream-json tool_result leaked into model_out")
	}
}

// TestWatchdogSparesSilentActiveProcessTree: when a caller explicitly passes
// `--output-format text` (so ClickVibe respects the flag and does not inject
// stream-json), an actively working non-streaming CLI running silent built-in
// commands longer than NoProgressSeconds is still spared via process-tree
// activity probing.
func TestWatchdogSparesSilentActiveProcessTree(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/watchdog-claude-silent-cpu"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"write file"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo ok > q.txt`, []string{`{"name":"cv_done","arguments":{"summary":"done"}}`})
	claudeBin := fakeClaudeReviewer(t, bin, "silent_cpu")
	reviewer := []string{claudeBin, "-p", "--output-format", "text", "--model", "glm-5.3"}
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, NoProgressSeconds: 1}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v (sink events=%v)", err, sink.kinds())
	}
	if res.Status != "ready" {
		t.Fatalf("expected ready, got %q (%s); sink events=%v", res.Status, res.Summary, sink.kinds())
	}
	if got := countEvents(sink, "watchdog", "watchdog"); got != 0 {
		t.Fatalf("active silent process tree must not be watchdog-killed, got %d", got)
	}
	if !sink.hasEvent("model_out", "Plain text claude output") {
		t.Fatalf("expected plain text model_out preserved, events=%v", sink.kinds())
	}
}

// TestWatchdogSparesSubThresholdGrowingTree: a process tree accumulating
// real but small CPU per tick (e.g. starved by CPU contention) is genuine
// work and must not be terminated while it keeps advancing, however slow;
// once its growth stops it is killed like any hung tree. Every probe sample
// is handshaken, so the test pins the key ordering by construction — the
// watchdog cannot evaluate the kill while a probe is in flight, and every
// growth sample lands as progress — instead of relying on scheduler
// punctuality inside fixed absolute sleeps.
func TestWatchdogSparesSubThresholdGrowingTree(t *testing.T) {
	t.Parallel()
	tr := &team{guard: guard{noProgress: 400 * time.Millisecond}}
	cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	prog := newProgressTracker()
	prog.setPGID(100)
	var growing atomic.Bool
	growing.Store(true)
	// Cumulative CPU time, monotone like a real process: when growth stops
	// the total freezes instead of rewinding below the last sample.
	var cpu atomic.Int64
	cpu.Store(int64(100 * time.Millisecond))
	sampleStarted := make(chan struct{})
	sampleDone := make(chan struct{})
	probe := func(int) (map[int]time.Duration, error) {
		if growing.Load() {
			// 20ms of new CPU per observed tick: real work, small enough
			// that any fixed per-tick gate would have to accumulate it.
			cpu.Add(int64(20 * time.Millisecond))
		}
		sampleStarted <- struct{}{}
		<-sampleDone
		return map[int]time.Duration{100: time.Duration(cpu.Load())}, nil
	}
	var killed atomic.Bool
	stopWatch := tr.watchRoundWithProbe(cctx, func() { killed.Store(true); cancel() }, prog, probe)
	// Handshake three samples: the first only establishes the baseline, the
	// next two observe growth. Each growth sample resets the idle window,
	// so the watchdog cannot fire during this phase.
	for i := 0; i < 3; i++ {
		<-sampleStarted
		sampleDone <- struct{}{}
	}
	if killed.Load() {
		t.Fatal("growing tree must not be watchdog-killed")
	}
	// From here on samples report the frozen cumulative total (zero delta),
	// so no further progress lands and the no-progress window closes.
	growing.Store(false)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		for {
			select {
			case <-sampleStarted:
				sampleDone <- struct{}{}
			case <-quit:
				return
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !killed.Load() {
		if time.Now().After(deadline) {
			stopWatch()
			t.Fatal("watchdog did not terminate the tree after its growth stopped")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cause := stopWatch()
	if !strings.Contains(cause, "watchdog: no progress") {
		t.Fatalf("expected watchdog kill once growth stops, got %q", cause)
	}
}

// TestWatchdogProbeErrorDegradesSafelyAndKillsHung: if process-tree probing
// returns errors, the watchdog degrades safely without panic and still
// terminates a genuinely hung process group at NoProgressSeconds.
func TestWatchdogProbeErrorDegradesSafelyAndKillsHung(t *testing.T) {
	t.Parallel()
	tr := &team{guard: guard{noProgress: 400 * time.Millisecond}}
	cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	prog := newProgressTracker()
	stopWatch := tr.watchRoundWithProbe(cctx, cancel, prog, func(int) (map[int]time.Duration, error) {
		return nil, errors.New("simulated probe error")
	})
	var pgid int
	_, err := runCommandNotify(cctx, []string{"sh", "-c", "sleep 30"}, t.TempDir(), "", nil, func(pid int) {
		pgid = pid
		prog.setPGID(pid)
	}, prog.touch)
	cause := stopWatch()
	if err == nil {
		t.Fatal("expected hung process to be terminated")
	}
	if !strings.Contains(cause, "watchdog: no progress") {
		t.Fatalf("expected watchdog cause, got %q", cause)
	}
	if pgid <= 0 {
		t.Fatal("expected spawned pgid")
	}
	// cmd.Wait reaps only the group leader (sh); on Linux its SIGKILLed
	// child (sleep) may briefly remain in the group until the subreaper
	// reaps it. Wait briefly for the whole process group to disappear; a
	// surviving sleep 30 would stay alive far beyond this bound.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if testGroupGone(probeTestGroup(t, pgid)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d must be terminated after watchdog kill", pgid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWatchdogDoesNotCountLaunchOverhead: the no-progress bound describes a
// silent member session, not the launch preparation before the model process
// exists. A launch that is still preparing when the bound elapses must not be
// cancelled — there is no process group to terminate — and the idle clock
// restarts when the process actually starts, while a process that goes silent
// after starting is still terminated at the bound, counted from its start.
func TestWatchdogDoesNotCountLaunchOverhead(t *testing.T) {
	t.Parallel()
	tr := &team{guard: guard{noProgress: 400 * time.Millisecond}}

	// Phase 1: launch preparation outlasts the bound while no process
	// exists, then the member process starts and finishes quickly.
	cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	prog := newProgressTracker()
	stopWatch := tr.watchRoundWithProbe(cctx, cancel, prog, sampleProcessTree)
	time.Sleep(700 * time.Millisecond)
	if err := cctx.Err(); err != nil {
		stopWatch()
		t.Fatalf("the watchdog must not fire before the member process starts: %v", err)
	}
	_, err := runCommandNotify(cctx, []string{"sh", "-c", "sleep 0.3"}, t.TempDir(), "", nil, func(pid int) {
		prog.setPGID(pid)
	}, prog.touch)
	if err != nil {
		stopWatch()
		t.Fatalf("a launch inside a still-live round must complete uncancelled: %v", err)
	}
	if cause := stopWatch(); cause != "" {
		t.Fatalf("a member that starts and finishes inside the bound is not a watchdog event: %q", cause)
	}

	// Phase 2: a process that starts after the same launch overhead and then
	// goes silent is terminated at the bound counted from its actual start.
	cctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	prog2 := newProgressTracker()
	stopWatch2 := tr.watchRoundWithProbe(cctx2, cancel2, prog2, sampleProcessTree)
	time.Sleep(700 * time.Millisecond)
	start := time.Now()
	_, err = runCommandNotify(cctx2, []string{"sh", "-c", "sleep 30"}, t.TempDir(), "", nil, func(pid int) {
		prog2.setPGID(pid)
	}, prog2.touch)
	elapsed := time.Since(start)
	cause := stopWatch2()
	if err == nil || !strings.Contains(cause, "watchdog: no progress") {
		t.Fatalf("a silent member process must still be terminated at the bound, err=%v cause=%q", err, cause)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the silent bound must count from the process start, not the round start: killed after %v", elapsed)
	}
}

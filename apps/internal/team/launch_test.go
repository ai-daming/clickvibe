package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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

// launchFixture is parallelFixture without t.Parallel: these tests flip the
// package-level fsboxToolPath, which must not race concurrently running
// tests that expect the real sandbox tool.
func launchFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	bin, dir = newFixtureDir(t)
	return initRepoIn(t, t.TempDir()), bin, dir
}

// withoutNamespaceSandbox swaps the filesystem-box tool for a pass-through
// stand-in: this host's kernel refuses bwrap's unprivileged namespaces
// (known baseline restriction), and the launch journal hooks must still be
// verified against the real Team entry — the fake CLIs run unsandboxed,
// every other behaviour (isolation argv, writable dirs, contracts) is
// unchanged.
var (
	standinOnce  sync.Once
	standinPath  string
	standinError error
)

// passthroughBox returns the shared pass-through stand-in. It lives outside
// any test's TempDir: parallel tests flip the package-level fsboxToolPath,
// so the stand-in must survive every test's cleanup.
func passthroughBox(t *testing.T) string {
	t.Helper()
	standinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "bwrap-standin-*")
		if err != nil {
			standinError = err
			return
		}
		pass := filepath.Join(dir, "bwrap")
		sh := "#!/bin/sh\nwhile [ \"$1\" != \"--\" ]; do shift; done\nshift\nexec \"$@\"\n"
		if err := os.WriteFile(pass, []byte(sh), 0o755); err != nil {
			standinError = err
		}
		standinPath = pass
	})
	if standinError != nil {
		t.Fatal(standinError)
	}
	return standinPath
}

func withoutNamespaceSandbox(t *testing.T) {
	t.Helper()
	old := fsboxToolPath
	fsboxToolPath = passthroughBox(t)
	t.Cleanup(func() { fsboxToolPath = old })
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

func (r *launchRecorder) SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte) error {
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
	res, err := Run(context.Background(), j, models, dir, sink, WithLaunchJournal(jr))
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
	if _, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, WithLaunchJournal(jr)); err != nil {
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
	_, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, WithLaunchJournal(jr))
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
	if _, err := Run(context.Background(), j, models, dir, &memSink{repo: repo}, WithLaunchJournal(jr)); err != nil {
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

func TestLaunchJournalLegacyDisableFlagStrippedAndRecorded(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	// A legacy configuration still carries --no-session: the launch strips
	// it before exec, the CLI stand-in therefore runs with persistence on,
	// and the removal stays observable without skipping capture.
	leadRaw := piFakeModel(t, bin, "leadpi", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
	})
	lead := append(append([]string{}, leadRaw...), "--no-session")
	sink := &memSink{repo: repo}
	jr := &launchRecorder{}
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-nosess"
	j.Digest = "d-ljournal-nosess"
	if _, err := Run(context.Background(), j, models, dir, sink, WithLaunchJournal(jr)); err != nil {
		t.Fatalf("a legacy no-session configuration must keep working: %v", err)
	}
	if !sink.hasEvent("note", "removed from the launch argv") || !sink.hasEvent("note", "--no-session") {
		t.Fatalf("the stripped legacy flag must leave an observable note: %+v", sink.kinds())
	}
	for _, e := range sink.events {
		if e.Kind == "note" && strings.Contains(e.Text, "runs without persisted native sessions") {
			t.Fatalf("a stripped launch must not degrade to metadata-only capture: %+v", e.Text)
		}
	}
	recs := jr.forMember("lead")
	if len(recs) != 1 || recs[0].Outcome != LaunchOK {
		t.Fatalf("stripped lead must still complete and record: %+v", recs)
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

// without a journal the run behaves exactly as before: the same fixture
// succeeds and the exec plumbing keeps its contracts.
func TestNoJournalKeepsBaselineBehaviour(t *testing.T) {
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
	res, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
	if err != nil || res.Status != "no_changes" {
		t.Fatalf("baseline run must be unchanged: %v %+v", err, res)
	}
}

func truncateForTest(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

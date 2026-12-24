package team

// #642 lifecycle-tools wave: every cv_* invocation, message send/refusal
// and recorded handoff closes exactly one evidence record through the
// shared contract — paired per invocation by the pre-allocated sequence,
// with the arguments and full available output readable back as
// digest-bound originals — without changing any tool return.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// evidenceTeam is a minimal team with the durable evidence journal attached.
func evidenceTeam(t *testing.T) (*team, *memSink, string) {
	t.Helper()
	tm, sink, dir := journalTeam(t)
	tm.wake = make(chan struct{}, 1)
	tm.launch = &durableJournal{t: tm}
	tm.members["lead"] = &member{id: "lead", role: "lead"}
	return tm, sink, dir
}

// evidenceSummaries returns one parsed evidence summary per event, filtered
// by producer kind when non-empty.
func evidenceSummaries(t *testing.T, sink *memSink, kind string) []protocol.JournalSummary {
	t.Helper()
	var out []protocol.JournalSummary
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("summary %s: %v", e.ID, err)
		}
		if kind == "" || js.Kind == kind {
			out = append(out, js)
		}
	}
	return out
}

// summaryBody reads one record's spool-relative body back from the
// permanent original store, byte-exact.
func summaryBody(t *testing.T, tm *team, js protocol.JournalSummary, rel string) string {
	t.Helper()
	for _, en := range js.Files {
		if en.Rel == rel {
			b, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
			return string(b)
		}
	}
	t.Fatalf("%s: body %s missing from %+v", js.Kind, rel, js.Files)
	return ""
}

// Two identical cv_talk calls pair one-to-one with two message records and
// two tool records, each with its own per-member sequence; the message text
// and the target read back byte-exact.
func TestTalkEvidencePairsPerInvocation(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	me := tm.members["api"]
	sess := newSession(context.Background(), tm, me, false)
	const text = "I approve. 合入吧。"
	args := fmt.Sprintf(`{"to":"lead","message":%q}`, text)
	for i, id := range []string{"r1", "r2"} {
		if reply := sess.call(id, "cv_talk", json.RawMessage(args)); reply.IsError {
			t.Fatalf("talk %d: %v", i, reply)
		}
	}

	msgs := evidenceSummaries(t, sink, EvidenceMessage)
	if len(msgs) != 2 {
		t.Fatalf("two message records expected, got %d: %+v", len(msgs), msgs)
	}
	// The two invocations carry distinct sequences even with identical
	// arguments, so duplicates stay individually pairable.
	if msgs[0].Launch == msgs[1].Launch {
		t.Fatalf("duplicate messages share a sequence: %d", msgs[0].Launch)
	}
	for _, js := range msgs {
		if js.Outcome != "delivered" || js.Member != "api" || js.Delegation != 0 {
			t.Fatalf("message record identity/outcome wrong: %+v", js)
		}
		if got := summaryBody(t, tm, js, "bodies/message.txt"); got != text {
			t.Fatalf("message body: %q", got)
		}
		if got := summaryBody(t, tm, js, "bodies/to.txt"); got != "lead" {
			t.Fatalf("message target: %q", got)
		}
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 2 || tools[0].Launch == tools[1].Launch {
		t.Fatalf("two paired tool records expected: %+v", tools)
	}
	for _, js := range tools {
		if js.Outcome != "ok" {
			t.Fatalf("tool record outcome: %+v", js)
		}
		if got := summaryBody(t, tm, js, "bodies/arguments.json"); got != args {
			t.Fatalf("tool arguments: %q", got)
		}
		if !strings.Contains(summaryBody(t, tm, js, "bodies/result.txt"), "Message sent") {
			t.Fatal("tool result body missing")
		}
	}
	// The send is still visible as the standing message event, exactly once
	// per delivered message.
	if n := len(tm.drain("lead")); n != 2 {
		t.Fatalf("lead inbox: %d", n)
	}
}

// A message refused for a withdrawn member is "undelivered" with its
// cause — never a delivered record, never a silent loss.
func TestUndeliveredMessageEvidence(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	tm.members["lead"].stopped = true // withdrawn: its inbox stays closed
	me := tm.members["api"]
	sess := newSession(context.Background(), tm, me, false)
	if reply := sess.call("r1", "cv_talk", json.RawMessage(`{"to":"lead","message":"anyone there?"}`)); !reply.IsError {
		t.Fatal("the send must be refused")
	}
	msgs := evidenceSummaries(t, sink, EvidenceMessage)
	if len(msgs) != 1 || msgs[0].Outcome != "undelivered" {
		t.Fatalf("one undelivered record expected: %+v", msgs)
	}
	if !strings.Contains(msgs[0].Cause, "stopped") {
		t.Fatalf("cause must name the withdrawal: %q", msgs[0].Cause)
	}
	if got := summaryBody(t, tm, msgs[0], "bodies/message.txt"); got != "anyone there?" {
		t.Fatalf("undelivered text: %q", got)
	}
	if n := len(tm.inbox["lead"]); n != 0 {
		t.Fatalf("a withdrawn member's inbox must stay closed: %d", n)
	}
}

// A member's drained cv_inbox closes one received record per message, each
// with its own sequence, with sender and text readable back.
func TestReceivedMessageEvidence(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	me := tm.members["api"]
	tm.inbox["api"] = []msg{{From: "lead", Text: "first"}, {From: "lead", Text: "first"}} // duplicate texts
	sess := newSession(context.Background(), tm, me, false)
	if reply := sess.call("r1", "cv_inbox", nil); reply.IsError {
		t.Fatalf("inbox: %s", reply.Content[0]["text"])
	}
	msgs := evidenceSummaries(t, sink, EvidenceMessage)
	if len(msgs) != 2 || msgs[0].Launch == msgs[1].Launch {
		t.Fatalf("two paired received records expected: %+v", msgs)
	}
	for _, js := range msgs {
		if js.Outcome != "received" {
			t.Fatalf("outcome: %+v", js)
		}
		if got := summaryBody(t, tm, js, "bodies/from.txt"); got != "lead" {
			t.Fatalf("from: %q", got)
		}
		if got := summaryBody(t, tm, js, "bodies/message.txt"); got != "first" {
			t.Fatalf("text: %q", got)
		}
	}
}

// Recorded handoffs close lifecycle records: a review invitation's whole
// roster, a withdrawal request and a wait each keep their action and
// arguments readable, each under its own sequence.
func TestHandoffLifecycleEvidence(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	lead := tm.members["lead"]

	calls := []struct {
		name, args string
		outcome    string
	}{
		{"cv_review", `{"summary":"re-review","reviewers":[{"id":"rev-a","kind":"specialist"},{"id":"rev-b"}]}`, "review"},
		{"cv_stop", `{"to":"api","summary":"not needed any more"}`, "withdraw"},
		{"cv_wait", `{}`, "wait"},
		{"cv_assign", `{"assignments":[{"id":"api","task":"redo it"}]}`, "handoff"},
	}
	seqs := map[int]bool{}
	for i, c := range calls {
		// Each handoff lives in its own session: one recorded handoff per
		// turn is the standing contract.
		sess := newSession(context.Background(), tm, lead, false)
		if reply := sess.call(fmt.Sprintf("h%d", i), c.name, json.RawMessage(c.args)); reply.IsError {
			t.Fatalf("%s: %s", c.name, reply.Content[0]["text"])
		}
	}
	life := evidenceSummaries(t, sink, EvidenceLifecycle)
	if len(life) != len(calls) {
		t.Fatalf("%d lifecycle records expected, got %d", len(calls), len(life))
	}
	for i, js := range life {
		if js.Outcome != calls[i].outcome {
			t.Fatalf("%s: outcome %q, want %q", calls[i].name, js.Outcome, calls[i].outcome)
		}
		if js.Member != "lead" || js.Role != "lead" {
			t.Fatalf("record must carry the dispatch identity: %+v", js)
		}
		if seqs[js.Launch] {
			t.Fatalf("sequence %d reused", js.Launch)
		}
		seqs[js.Launch] = true
		if js.StartedAt == "" || js.EndedAt == "" {
			t.Fatal("record must name its start and end")
		}
		if _, err := time.Parse(time.RFC3339Nano, js.EndedAt); err != nil {
			t.Fatalf("end time: %v", err)
		}
		body := summaryBody(t, tm, js, "bodies/handoff.json")
		switch calls[i].name {
		case "cv_review":
			for _, want := range []string{"rev-a", "specialist", "rev-b"} {
				if !strings.Contains(body, want) {
					t.Fatalf("roster incomplete in %q", body)
				}
			}
		case "cv_stop":
			if !strings.Contains(body, "api") || !strings.Contains(body, "not needed any more") {
				t.Fatalf("withdrawal request incomplete in %q", body)
			}
		case "cv_assign":
			if !strings.Contains(body, "redo it") {
				t.Fatalf("assignment incomplete in %q", body)
			}
		}
	}
}

// A credentials-bearing cv_exec invocation keeps the full redacted output as
// the evidence body while the reply stays bounded; a secret never reaches
// the archive — in the stdout stream, the pre-exec report or the arguments.
func TestExecToolEvidenceFullRedactedOutput(t *testing.T) {
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir // the command runs in the claim directory in this test
	me.deleg = 2
	secret := "hv-9fX2kQ77"
	t.Setenv("CV_LIFECYCLE_TEST_SECRET", secret) // its value is redacted everywhere
	sess := newSession(context.Background(), tm, me, false)
	cmd := fmt.Sprintf(`{"command":"printf 'head-%%s-tail' %s; echo"}`, secret)
	if reply := sess.call("x1", "cv_exec", json.RawMessage(cmd)); reply.IsError {
		t.Fatalf("exec: %s", reply.Content[0]["text"])
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 {
		t.Fatalf("one tool record expected: %+v", tools)
	}
	js := tools[0]
	if js.Outcome != "ok" || js.Delegation != 2 {
		t.Fatalf("record identity/outcome wrong: %+v", js)
	}
	if args := summaryBody(t, tm, js, "bodies/arguments.json"); strings.Contains(args, secret) {
		t.Fatalf("arguments body carries the secret: %q", args)
	}
	out := summaryBody(t, tm, js, "bodies/stdout.raw")
	if !strings.Contains(out, "head-") || !strings.Contains(out, "-tail") {
		t.Fatalf("full output not captured: %q", out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("output body carries the secret: %q", out)
	}
	// The pre-exec report carries the identity, the real workdir label and a
	// clean structured exit, written before the command ran.
	rep := checkEvidenceReport(t, []byte(summaryBody(t, tm, js, "bodies/report.json")))
	if rep.Status != "complete" || rep.Outcome != "passed" || rep.Member != "api" || rep.Delegation != 2 {
		t.Fatalf("report identity/outcome wrong: %+v", rep)
	}
	if rep.ExitCode == nil || *rep.ExitCode != 0 || rep.Started == nil || !*rep.Started {
		t.Fatalf("report exit facts wrong: %+v", rep)
	}
	if rep.Workdir == "" || rep.Command == "" || rep.DurationMS == nil {
		t.Fatalf("report workdir/command/duration wrong: %+v", rep)
	}
	if strings.Contains(rep.Command, secret) {
		t.Fatalf("report command carries the secret: %q", rep.Command)
	}
}

// A failing cv_exec archives both streams whole — stdout and stderr — and
// the structured report keeps the observed exit code; the command's return
// contract (error, bounded reply) is unchanged.
func TestExecToolEvidenceFailureDualStreams(t *testing.T) {
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir
	me.deleg = 1
	sess := newSession(context.Background(), tm, me, false)
	secret := "hv-Fail7kQz"
	t.Setenv("CV_LIFECYCLE_TEST_SECRET", secret) // its value is redacted everywhere
	if reply := sess.call("x1", "cv_exec", json.RawMessage(
		fmt.Sprintf(`{"command":"echo OUT-LINE; echo %s >&2; exit 3"}`, secret))); !reply.IsError {
		t.Fatal("failing command must stay a failed tool call")
	}
	js := evidenceSummaries(t, sink, EvidenceTool)[0]
	if js.Outcome != "error" {
		t.Fatalf("tool record outcome %q, want error", js.Outcome)
	}
	if out := summaryBody(t, tm, js, "bodies/stdout.raw"); !strings.Contains(out, "OUT-LINE") {
		t.Fatalf("stdout not captured: %q", out)
	}
	if errOut := summaryBody(t, tm, js, "bodies/stderr.raw"); !strings.Contains(errOut, "[redacted]") || strings.Contains(errOut, secret) {
		t.Fatalf("stderr not captured redacted: %q", errOut)
	}
	rep := checkEvidenceReport(t, []byte(summaryBody(t, tm, js, "bodies/report.json")))
	if rep.Outcome != "failed" || rep.ExitCode == nil || *rep.ExitCode != 3 {
		t.Fatalf("report exit facts wrong: %+v", rep)
	}
	if rep.StderrBytes <= 0 || rep.StdoutBytes <= 0 {
		t.Fatalf("report stream sizes wrong: %+v", rep)
	}
	if rep.Cause == "" {
		t.Fatal("a failed command must name its cause")
	}
}

// A command cut by its context timeout keeps everything it produced before
// the cut: the streamed stdout survives in the archive, the report names
// the interruption and its gap, and the record is never marked successful.
func TestExecToolEvidenceInterruptKeepsCapturedStreams(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir
	me.deleg = 1
	// The interruption must not race the fixture: a 400ms deadline once
	// covered session setup, so under load the echo never ran before the
	// cut and there was no stdout to archive. Instead the command signals
	// when its output is on the pipe (marker file) and only then do we
	// cancel. The far-off deadline is a hang guard, not the trigger, and
	// the sentinel poll is bounded so a missing marker fails fast instead
	// of blocking.
	mark := filepath.Join(tm.dir, "echo-done") // writable sandbox root
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(mark); err == nil {
				cancel()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		cancel()
	}()
	sess := newSession(ctx, tm, me, false)
	if reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(
		`{"command":%q}`, fmt.Sprintf("echo BEFORE-CUT; touch %q; sleep 30", mark)))); !reply.IsError {
		t.Fatal("an interrupted command must not succeed")
	}
	js := evidenceSummaries(t, sink, EvidenceTool)[0]
	if js.Outcome == "ok" {
		t.Fatal("interrupted record must not be ok")
	}
	if out := summaryBody(t, tm, js, "bodies/stdout.raw"); !strings.Contains(out, "BEFORE-CUT") {
		t.Fatalf("output captured before the cut not archived: %q", out)
	}
	rep := checkEvidenceReport(t, []byte(summaryBody(t, tm, js, "bodies/report.json")))
	if rep.Outcome == "passed" || rep.Outcome == "failed" {
		t.Fatalf("report must name the interruption, got %q", rep.Outcome)
	}
	found := false
	for _, g := range append(rep.Gaps, js.Gaps...) {
		if strings.Contains(g, "did not finish") {
			found = true
		}
	}
	if !found {
		t.Fatalf("interruption gap not named: %v / %v", rep.Gaps, js.Gaps)
	}
}

// The pre-exec report carries the worktree's identity, directory and
// version — commit and dirty state, read while the member's workspace is
// still alive — before the command runs.
func TestExecToolEvidencePreExecVersion(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "t"},
		{"commit", "--allow-empty", "-m", "base"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	me.wt = repo
	// An untracked file exists before the command runs: the pre-exec dirty
	// state must say so, not clean.
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess := newSession(context.Background(), tm, me, false)
	if reply := sess.call("x1", "cv_exec", json.RawMessage(`{"command":"echo done"}`)); reply.IsError {
		t.Fatalf("exec: %s", reply.Content[0]["text"])
	}
	js := evidenceSummaries(t, sink, EvidenceTool)[0]
	rep := checkEvidenceReport(t, []byte(summaryBody(t, tm, js, "bodies/report.json")))
	if want := headSHA(t, repo); rep.Commit != want {
		t.Fatalf("pre-exec commit %q, want %q", rep.Commit, want)
	}
	if rep.Dirty == nil || !*rep.Dirty {
		t.Fatalf("pre-exec dirty state wrong: %+v", rep.Dirty)
	}
	if rep.Member != "api" || rep.Role != "worker" || rep.Delegation != 0 {
		t.Fatalf("report identity wrong: %+v", rep)
	}
}

// An over-long output keeps its middle checkable in the archived stream:
// the streamed stdout.raw holds the full output, the bounded reply keeps
// only head and tail.
func TestExecToolEvidenceLongOutputMiddleCheckable(t *testing.T) {
	t.Parallel()
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir
	sess := newSession(context.Background(), tm, me, false)
	cmd := `i=0; while [ $i -lt 2000 ]; do echo LINE-$i-AAAA; i=$((i+1)); done`
	if reply := sess.call("x1", "cv_exec", json.RawMessage(
		fmt.Sprintf(`{"command":%q}`, cmd))); reply.IsError {
		t.Fatalf("exec: %s", reply.Content[0]["text"])
	}
	js := evidenceSummaries(t, sink, EvidenceTool)[0]
	out := summaryBody(t, tm, js, "bodies/stdout.raw")
	if !strings.Contains(out, "LINE-0-AAAA") || !strings.Contains(out, "LINE-1999-AAAA") ||
		!strings.Contains(out, "LINE-999-AAAA") {
		t.Fatalf("streamed output lost its middle: %d bytes", len(out))
	}
}

// An over-long output keeps its head and its tail in the evidence body, so
// the middle stays checkable, and the cut is named as a gap.
func TestEvidenceBodyKeepsHeadAndTail(t *testing.T) {
	restoreSegmentSize(t, 4096)
	big := strings.Repeat("a", evidenceBodyCap) + "MIDDLE-MARKER" + strings.Repeat("b", evidenceBodyCap)
	tt := &team{}
	body, cut := tt.evidenceBody(big)
	if !cut {
		t.Fatal("over-cap body must be cut")
	}
	if len(body) > 2*evidenceBodyCap+64 {
		t.Fatalf("body exceeds the cap: %d", len(body))
	}
	if !strings.HasPrefix(body, strings.Repeat("a", 64)) || !strings.HasSuffix(body, strings.Repeat("b", 64)) {
		t.Fatal("head and tail must survive the cut")
	}
	if !strings.Contains(body, "[middle truncated]") {
		t.Fatal("the cut must be named in the body")
	}
}

// A lifecycle or message body never carries the claim-scoped absolute path:
// its directory name is the claim credential.
func TestEvidenceBodyScrubsClaimPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tt := &team{dir: dir}
	body, _ := tt.evidenceBody("worked in " + filepath.Join(dir, "wt", "api") + " on the fix")
	if strings.Contains(body, dir) {
		t.Fatalf("claim path leaked into body: %s", body)
	}
	if !strings.Contains(body, "[claim]") {
		t.Fatalf("scrubbed label missing: %s", body)
	}
}

// The body boundary reuses the check archive's exact rules: the claim path,
// its realpath, the standalone claim key and credential environment values
// are all replaced — also inside a JSON-encoded string, where an encoder may
// escape each slash as \/ or a unicode escape.
func TestEvidenceBodyScrubsClaimKeyRealpathAndJSONEscapes(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	key := strings.Repeat("ab", 24) // 48-hex claim key, like production
	real := filepath.Join(tmp, "real", key)
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "real"), filepath.Join(tmp, "link")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "link", key)
	realpath, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if realpath == dir {
		t.Fatalf("fixture must give two distinct spellings: %s", dir)
	}
	tt := &team{dir: dir, job: protocol.Job{Claim: key}}
	for _, s := range []string{
		"key " + key + " in " + filepath.Join(dir, "wt", "api"),
		"real " + realpath,
		`json {"path":"` + filepath.Join(dir, "wt") + `","k":"` + key + `"}`,
		`escaped {"path":"` + strings.ReplaceAll(filepath.Join(dir, "wt"), "/", `\/`) + `"}`,
		`unicode {"path":"` + strings.ReplaceAll(filepath.Join(dir, "wt"), "/", `\u002f`) + `"}`,
	} {
		body, _ := tt.evidenceBody(s)
		for _, secret := range []string{dir, realpath, key} {
			if strings.Contains(body, secret) {
				t.Fatalf("secret %q survived in body %q", secret, body)
			}
		}
		if !strings.Contains(body, "[claim]") {
			t.Fatalf("scrubbed label missing in %q", body)
		}
	}
}

// ---- #642 lifecycle states (dispatch, queue, running, withdrawal, review) ----

// lifecycleOutcomes collects, per member, the ordered outcome words of that
// member's lifecycle records.
func lifecycleOutcomes(t *testing.T, sink *recSink, memberID string) []string {
	t.Helper()
	var out []string
	for _, js := range evidenceSummaries(t, &sink.memSink, EvidenceLifecycle) {
		if js.Member == memberID {
			out = append(out, js.Outcome)
		}
	}
	return out
}

// TestLifecycleStatesDispatchQueueRunningDone: with one capacity slot two
// workers are dispatched together — one runs at once, the other names its
// queued state first — and each closes its timeline with running and done,
// the done record carrying the commits and base it produced.
func TestLifecycleStatesDispatchQueueRunningDone(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"first"},{"id":"w2","task":"second"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"states checked"}}`,
	})
	// One line per worker session: w1 reads the first, w2 (queued behind the
	// single slot) reads the second.
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"did it too"}}`,
	})
	adir := t.TempDir()
	sink := &recSink{memSink: memSink{repo: repo, artifactRoot: adir}}
	j := baseJob(repo)
	j.Base = base
	j.Digest = "states-digest-1"
	j.Branch = "clickvibe/lifecycle-states"
	runOK(t, t.Context(), j, protocol.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, MaxWorkers: 1}, dir, sink)

	for _, id := range []string{"w1", "w2"} {
		out := lifecycleOutcomes(t, sink, id)
		if len(out) < 3 || out[0] != "dispatched" || out[len(out)-1] != "done" {
			t.Fatalf("%s timeline must start dispatched and end done: %v", id, out)
		}
		if !slices.Contains(out, "running") {
			t.Fatalf("%s never recorded running: %v", id, out)
		}
	}
	// Exactly one of the two actually waited behind the single slot.
	var queued int
	for _, js := range evidenceSummaries(t, &sink.memSink, EvidenceLifecycle) {
		if js.Outcome == "queued" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("exactly one queued record expected, got %d", queued)
	}
	// The done record keeps the summary, commits and base readable.
	var done protocol.JournalSummary
	for _, js := range evidenceSummaries(t, &sink.memSink, EvidenceLifecycle) {
		if js.Outcome == "done" {
			done = js
			break
		}
	}
	tm := &team{sink: &memSink{artifactRoot: adir}}
	if got := summaryBody(t, tm, done, "bodies/commits.txt"); got == "" {
		t.Fatal("done record must carry the commits")
	}
	// The normal end also snapshots the workspace while it was still alive:
	// the actual cwd, the HEAD that ended the round and the dirty state —
	// for every worker, no project checks and no native tool calls needed.
	// By now the run has joined the workers and cleaned the worktrees, so
	// reading these back proves the evidence survives the cleanup.
	cwd := summaryBody(t, tm, done, "bodies/cwd.txt")
	if !strings.Contains(filepath.Base(filepath.Dir(cwd)), "wt") || !strings.Contains(filepath.Base(cwd), "w") {
		t.Fatalf("cwd body must be the member worktree under the run dir: %q", cwd)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Fatalf("worktree %s should already be cleaned up: %v", cwd, err)
	}
	if head := summaryBody(t, tm, done, "bodies/head.txt"); head != summaryBody(t, tm, done, "bodies/commits.txt") {
		t.Fatalf("end HEAD must be the delivered commit: head %q commits %q", head, summaryBody(t, tm, done, "bodies/commits.txt"))
	}
	if dirty := summaryBody(t, tm, done, "bodies/dirty.txt"); dirty != "clean" {
		t.Fatalf("a fully committed end must record a clean tree, got %q", dirty)
	}
}

// TestLifecycleWithdrawalWhileRunning: a worker cancelled mid-session is
// recorded as withdrawn while running, its session end is failed with the
// cause — never a done, never a silent disappearance.
func TestLifecycleWithdrawalWhileRunning(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"slow","task":"long work"}]}}`,
		`{"name":"cv_stop","arguments":{"to":"slow","summary":"withdraw the slow worker"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"withdrawal checked"}}`,
	})
	// The worker's every turn starts with a sleep; its first turn pings the
	// lead, waking it so the stop turn runs, while the second turn's sleep
	// keeps the session live: the withdrawal lands while running and the
	// cv_done line is never reached.
	worker := fakeModelIn(t, bin, "worker", `if [ "$n" = 1 ]; then sleep 1; else sleep 15; fi`, []string{
		`{"name":"cv_talk","arguments":{"to":"lead","message":"still working"}}`,
		`{"name":"cv_done","arguments":{"summary":"unreachable"}}`,
	})
	adir := t.TempDir()
	sink := &recSink{memSink: memSink{repo: repo, artifactRoot: adir}}
	j := baseJob(repo)
	j.Base = base
	j.Digest = "withdraw-digest-1"
	j.Branch = "clickvibe/lifecycle-withdraw"
	runOK(t, t.Context(), j, protocol.Models{Lead: lead, Worker: worker, TimeoutSeconds: 60}, dir, sink)

	out := lifecycleOutcomes(t, sink, "slow")
	if !slices.Contains(out, "withdrawn") {
		t.Fatalf("withdrawal effect missing: %v", out)
	}
	if slices.Contains(out, "done") {
		t.Fatalf("a withdrawn run must not end done: %v", out)
	}
	var wd protocol.JournalSummary
	for _, js := range evidenceSummaries(t, &sink.memSink, EvidenceLifecycle) {
		if js.Outcome == "withdrawn" {
			wd = js
		}
	}
	if !strings.Contains(wd.Cause, "stopped while running") {
		t.Fatalf("cause must name the running withdrawal: %q", wd.Cause)
	}
	tm := &team{sink: &memSink{artifactRoot: adir}}
	if got := summaryBody(t, tm, wd, "bodies/summary.txt"); got != "withdraw the slow worker" {
		t.Fatalf("withdrawal summary: %q", got)
	}
}

// TestLifecycleReviewInvitationRounds: an invited reviewer's invitation is
// one lifecycle record per round — round number, kind and scope readable —
// and a re-invitation of the same reviewer closes a second record bound to
// the next round.
func TestLifecycleReviewInvitationRounds(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"formal security pass","reviewers":[{"id":"sec","kind":"specialist","specialist":"secdef","scope":"security"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"re-invite for the follow-up","reviewers":[{"id":"sec","kind":"specialist","specialist":"secdef","scope":"security"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"rounds checked"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sec := fakeModelIn(t, bin, "sec", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"security ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"still ok"}}`,
	})
	adir := t.TempDir()
	sink := &recSink{memSink: memSink{repo: repo, artifactRoot: adir}}
	j := baseJob(repo)
	j.Base = base
	j.Digest = "invite-digest-1"
	j.Branch = "clickvibe/lifecycle-invite"
	runOK(t, t.Context(), j, protocol.Models{
		Lead: lead, Worker: worker, Reviewer: sec, TimeoutSeconds: 30,
		Specialists: []protocol.Specialist{{ID: "secdef", Name: "Security", Model: sec}},
	}, dir, sink)

	var invited []protocol.JournalSummary
	for _, js := range evidenceSummaries(t, &sink.memSink, EvidenceLifecycle) {
		if js.Outcome == "invited" && js.Member == "sec" {
			invited = append(invited, js)
		}
	}
	if len(invited) != 2 || invited[0].Launch == invited[1].Launch {
		t.Fatalf("two paired invitation records expected: %+v; kinds: %v; rounds: %+v", invited, sink.kinds(), rounds(sink))
	}
	// Each invitation binds the recorded invite round it opened (the recorded
	// history interleaves conclusions, so the rounds are read from there).
	var inviteRounds []int
	for _, r := range rounds(sink) {
		if r.Decision == protocol.DecisionInvite {
			inviteRounds = append(inviteRounds, r.Round)
		}
	}
	if len(inviteRounds) != 2 {
		t.Fatalf("two recorded invitations expected: %+v", rounds(sink))
	}
	tm := &team{sink: &memSink{artifactRoot: adir}}
	for i, js := range invited {
		if got := summaryBody(t, tm, js, "bodies/round.txt"); got != fmt.Sprintf("%d", inviteRounds[i]) {
			t.Fatalf("invitation %d round: %q, want %d", i, got, inviteRounds[i])
		}
		if got := summaryBody(t, tm, js, "bodies/kind.txt"); got != "specialist" {
			t.Fatalf("invitation %d kind: %q", i, got)
		}
		if got := summaryBody(t, tm, js, "bodies/scope.txt"); got != "security" {
			t.Fatalf("invitation %d scope: %q", i, got)
		}
	}
}

// claimFixture48 gives a run a real 48-hex claim directory, the production
// shape: the directory's name is the claim credential itself. (The run's
// filesystem isolation refuses a claim dir reached through a symlink, so the
// realpath spelling is covered by the evidenceBody unit test above.)
func claimFixture48(t *testing.T) (repo, bin, dir, key string) {
	t.Helper()
	t.Parallel()
	repo = initRepoIn(t, t.TempDir())
	dir = filepath.Join(t.TempDir(), strings.Repeat("ab", 24))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The fake bin must live in the run team's own resolved cache — the
	// claim dir's dir/gocache fallback when GOCACHE is not inherited, as in
	// managed CI — so the member sandbox whitelists the fixture's runtime
	// state. A fixture rooted in a different team's fallback is read-only
	// inside the sandbox and kills the first launch.
	bin = newFixtureDirIn(t, dir)
	return repo, bin, dir, filepath.Base(dir)
}

// A real lifecycle through a real 48-hex claim directory never archives the
// claim path, its realpath or the standalone claim key — in summaries,
// lifecycle bodies, tool arguments or any other outbound record — while the
// ordinary content around them is preserved exactly.
func TestLifecycleArchiveKeepsClaimCredentialOut(t *testing.T) {
	repo, bin, dir, key := claimFixture48(t)
	realpath := dir
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"first"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"archive boundary checked"}}`,
	})
	summary := "did it in " + filepath.Join(dir, "wt", "api") + " key " + key + " real " + realpath
	sumJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":` + string(sumJSON) + `}}`,
	})
	j := baseJob(repo)
	j.Base = base
	j.Digest = "claim-boundary-digest"
	j.Branch = "clickvibe/claim-boundary"
	j.Claim = key
	adir := t.TempDir()
	sink := &recSink{memSink: memSink{repo: repo, artifactRoot: adir}}
	runOK(t, t.Context(), j, protocol.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, MaxWorkers: 1}, dir, sink)

	// The lifecycle archive's evidence records are the outbound set this
	// boundary governs: every evidence-producer summary event (lifecycle,
	// message, tool, check, scene) plus the published bodies it references.
	// The launch producer's model_in/model_out originals keep their full
	// contents by design — they are the model's actual prompt and output,
	// and the member works inside the claim directory — so they are not
	// lifecycle evidence bodies.
	sink.mu.Lock()
	var out strings.Builder
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("summary: %v", err)
		}
		fmt.Fprintf(&out, "%s\n", e.Text)
		if js.Kind == "" {
			continue // CLI launch summary: metadata only, no bodies
		}
		for _, en := range js.Files {
			b, _ := readPublishedOriginal(t, adir, en.Digest)
			out.Write(b)
			out.WriteString("\n")
		}
	}
	sink.mu.Unlock()
	all := out.String()
	for _, secret := range []string{dir, realpath, key, filepath.ToSlash(dir)} {
		if strings.Contains(all, secret) {
			t.Fatalf("claim credential %q leaked into the lifecycle archive", secret)
		}
	}
	if !strings.Contains(all, "[claim]") || !strings.Contains(all, "did it") {
		t.Fatalf("ordinary content must survive the boundary scrub")
	}
	// The lifecycle timeline itself still closes normally.
	for _, id := range []string{"w1"} {
		out := lifecycleOutcomes(t, sink, id)
		if len(out) < 3 || out[0] != "dispatched" || out[len(out)-1] != "done" {
			t.Fatalf("%s timeline must start dispatched and end done: %v", id, out)
		}
	}
}

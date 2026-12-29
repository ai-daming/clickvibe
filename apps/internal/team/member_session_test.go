package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/google/uuid"
)

const memberTestThread = "e0537309-e209-4685-ac0d-36b5152cb170"

func prepareMemberTest(t *testing.T, tm *team, m *member, argv ...string) *toolSession {
	t.Helper()
	s := newSession(t.Context(), tm, m, false)
	t.Cleanup(func() { s.finishInput(true) })
	var err error
	s.native, err = s.prepareMemberSession(argv, tm.dir)
	if err != nil || s.native == nil {
		t.Fatalf("prepare %v: generation %v, error %v", argv, s.native, err)
	}
	return s
}

func writeMemberTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func memberTestTranscript(t *testing.T, g *memberSession, id string) string {
	t.Helper()
	var rel, body string
	switch g.cli {
	case nativeCLIClaude:
		rel = filepath.Join("projects", "checkout", id+".jsonl")
		body = `{"type":"assistant","message":{"model":"claude-test"}}`
	case nativeCLIPi:
		rel = "2026-12-28T12-31-18-400Z_" + id + ".jsonl"
		body = `{"type":"model_change","provider":"test","modelId":"pi-test"}`
	case nativeCLICodex:
		rel = filepath.Join("sessions", "2026", "12", "28", "rollout-2026-12-28T12-31-18-"+id+".jsonl")
		body = fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q}}`, id) + "\n" +
			`{"type":"turn_context","payload":{"model":"codex-test"}}`
	}
	path := filepath.Join(g.dir, rel)
	writeMemberTestFile(t, path, body+"\n")
	return path
}

func TestMemberSessionClaudeTransport(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, mode := range []string{"one-shot", "duplex"} {
		t.Run(mode, func(t *testing.T) {
			tm, _, _ := journalTeam(t)
			m := tm.members["api"]
			argv := []string{"claude", "-p"}
			if mode == "one-shot" {
				argv = append(argv, "--output-format", "stream-json")
			}
			first := prepareMemberTest(t, tm, m, argv...)
			id := first.native.id
			if parsed, err := uuid.Parse(id); err != nil || parsed.Version() != 4 {
				t.Fatalf("invalid Claude session ID %q", id)
			}
			checkArgv := func(s *toolSession, flag string) {
				t.Helper()
				args, stream := claudeStreamArgv(s.native.args(isolatedMemberArgs(argv)))
				if !stream {
					t.Fatal("stream-json not enabled")
				}
				if mode == "duplex" {
					args = claudeDuplexInputArgv(args)
				}
				at := slices.Index(args, flag)
				if at < 0 || args[at+1] != id {
					t.Fatalf("missing explicit %s %s in %v", flag, id, args)
				}
			}
			checkArgv(first, "--session-id")
			native := memberTestTranscript(t, first.native, id)
			first.completeMemberSession("", "", errors.New("network timeout"))
			retry := prepareMemberTest(t, tm, m, argv...)
			checkArgv(retry, "--resume")
			full := "# Role\n\nWorker\n# Project\n\nProject\n# Issue\n\nIssue text\n# Shared context\n\nSpec"
			if in := retry.memberSessionInput(full, nil, full); !strings.Contains(in, full) {
				t.Fatalf("a failed bootstrap must retry with full context: %q", in)
			}
			retry.nativeFacts = memberSessionFacts{base: "old-base", comments: map[string]string{"1": "original decision"}}
			retry.completeMemberSession("", "", nil)
			resumed := prepareMemberTest(t, tm, m, argv...)
			checkArgv(resumed, "--resume")
			if resumed.native != first.native || resumed.native.file != native {
				t.Fatal("Claude did not keep the same state file")
			}
			resumed.nativeFacts = memberSessionFacts{
				base: "new-base", checkout: "checkout-head", checkoutRelation: "checkout is behind the current base", baseChange: "advanced", targetChange: "unchanged",
				comments:   map[string]string{"1": "original decision", "2": "updated acceptance"},
				lastReview: "fix the failing case", findings: "F1 open", integrated: []string{"Worker B integrated"},
				ci: &protocol.CIDiagnosis{Head: "ci-candidate"},
			}
			in := resumed.memberSessionInput(full, []msg{{From: "lead", Text: "repair regression", item: "a2"}, {From: "system", Text: "new notice"}}, full)
			for _, want := range []string{"# Authoritative facts", "working memory only", "new-base", "checkout-head", "Baseline changed", "Current base advanced", "updated acceptance", "fix the failing case", "F1 open", "ci-candidate", "Worker B integrated", "Assignment from lead: repair regression", "new notice"} {
				if !strings.Contains(in, want) {
					t.Errorf("delta missing %q:\n%s", want, in)
				}
			}
			for _, excluded := range []string{"# Role", "# Project", "# Issue", "# Shared context", "original decision"} {
				if strings.Contains(in, excluded) {
					t.Errorf("delta contains %q", excluded)
				}
			}
		})
	}
}

func TestMemberSessionPiAndIsolation(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	tm, _, dir := journalTeam(t)
	m := tm.members["api"]
	argv := []string{"pi", "--session-dir=other", "--session-id", "other-id", "--continue", "-p"}
	first := prepareMemberTest(t, tm, m, argv...)
	args := first.native.args(isolatedMemberArgs(argv))
	if !slices.Equal(args, []string{"pi", "--session-dir", first.native.dir, "--session-id", first.native.id, "-p"}) {
		t.Fatalf("Pi argv: %v", args)
	}
	file := memberTestTranscript(t, first.native, first.native.id)
	first.completeMemberSession("", "", nil)
	for _, sc := range []struct {
		role        string
		idle, reply bool
	}{
		{role: "lead", idle: true}, {role: "lead", reply: true}, {role: "reviewer"}, {role: "reviewer", reply: true}, {role: "worker", idle: true},
	} {
		visitor := &member{id: m.id, role: sc.role, nativeSession: m.nativeSession}
		s := &toolSession{team: tm, me: visitor, ctx: t.Context(), idleBoard: sc.idle, reviewReply: sc.reply}
		if g, err := s.prepareMemberSession(argv, dir); g != nil || err != nil || visitor.nativeSession != m.nativeSession {
			t.Fatalf("isolation %+v selected state %v: %v", sc, g, err)
		}
		_, state, _, err := privateCLI(dir, argv)
		if err != nil || filepath.Dir(state) != dir || state == first.native.dir {
			t.Fatalf("ephemeral CLI state %q: %v", state, err)
		}
	}
	resumed := prepareMemberTest(t, tm, m, argv...)
	if !resumed.native.established || !slices.Equal(resumed.native.args(isolatedMemberArgs(argv)), args) {
		t.Fatal("Pi did not resume the exact isolated identity")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	other := prepareMemberTest(t, tm, &member{id: "API", role: "worker"}, argv...)
	if other.native.dir == resumed.native.dir {
		t.Fatal("case-distinct Worker IDs share a directory")
	}
	wrapper := &toolSession{team: tm, me: m, ctx: t.Context()}
	if g, err := wrapper.prepareMemberSession([]string{"pi-custom-wrapper"}, dir); g != nil || err != nil || m.nativeSession != nil {
		t.Fatalf("wrapper should have a full prompt and no persistent session: %v %v", g, err)
	}
}

func TestMemberSessionCodexExecIdentity(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprint(jsonOutput), func(t *testing.T) {
			tm, _, _ := journalTeam(t)
			m := tm.members["api"]
			raw := []string{"codex", "exec", "--sandbox", "runner", "-m", "gpt-5", "-"}
			first := prepareMemberTest(t, tm, m, raw...)
			argv := append([]string{"codex", "-c", "mcp_servers.clickvibe.url=http://127.0.0.1:8000"}, raw[1:]...)
			if !slices.Equal(first.native.args(argv), argv) {
				t.Fatalf("fresh exec changed: %v", first.native.args(argv))
			}
			orphan := memberTestTranscript(t, first.native, "a-different-thread")
			rel, err := filepath.Rel(first.native.dir, orphan)
			if err != nil {
				t.Fatal(err)
			}
			first.codexBeforeExec = map[string]bool{filepath.ToSlash(rel): true}
			file := memberTestTranscript(t, first.native, memberTestThread)
			stdout := "plain model output"
			if jsonOutput {
				stdout = fmt.Sprintf(`{"type":"thread.started","thread_id":%q}`, memberTestThread)
			}
			first.completeMemberSession("", stdout, nil)
			resumed := prepareMemberTest(t, tm, m, raw...)
			if !resumed.native.established || resumed.native.id != memberTestThread || resumed.native.file != file {
				t.Fatalf("Codex exec identity not confirmed: %+v", resumed.native)
			}
			args := resumed.native.args(argv)
			want := append(append([]string{}, argv[:len(argv)-1]...), "resume", memberTestThread, "-")
			if !slices.Equal(args, want) {
				t.Fatalf("resume args = %v, want %v", args, want)
			}
			boxed := append([]string{"sandbox", "--"}, args...)
			managedCodex(boxed, args)
			if i := slices.Index(boxed, "--sandbox"); i < 0 || boxed[i+1] != "danger-full-access" {
				t.Fatalf("managed sandbox no longer recognizes resumed argv: %v", boxed)
			}
			workspace := slices.Clone(argv)
			workspace[slices.Index(workspace, "--sandbox")+1] = "workspace-write"
			execArgs := resumed.native.args(writableArgv(workspace, []string{"TMPDIR=" + tm.dir}))
			if a, r := slices.Index(execArgs, "--add-dir"), slices.Index(execArgs, "resume"); a < 0 || a >= r || execArgs[r+1] != memberTestThread {
				t.Fatalf("workspace flags must precede resume: %v", execArgs)
			}
		})
	}
}

func TestMemberSessionCodexRPC(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		resume         bool
		stateError     bool
		fallback       bool
	}{
		{name: "start"},
		{name: "resume", resume: true},
		{name: "corrupt", resume: true, stateError: true, response: `{"id":2,"error":{"code":-32603,"message":"failed to parse rollout: corrupt"}}`},
		{name: "missing", resume: true, stateError: true, response: `{"id":2,"error":{"code":-32600,"message":"no rollout found for thread"}}`},
		{name: "unsupported", resume: true, fallback: true, response: `{"id":2,"error":{"code":-32601,"message":"Method not found"}}`},
		{name: "rate-limit", resume: true, response: `{"id":2,"error":{"code":-32603,"message":"HTTP 429 rate limit"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm, _, _ := journalTeam(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			s := newSession(ctx, tm, tm.members["api"], false)
			app := newCodexApp()
			if tc.resume {
				app.resume = memberTestThread
			}
			parser := app.parser(nil, func() {})
			send := func(line string) { parser.dispatch([]byte(line)) }
			wire := codexFrameSink(func(b []byte) {
				var req struct {
					Method string
					Params map[string]any
				}
				if err := json.Unmarshal(b, &req); err != nil {
					t.Fatal(err)
				}
				switch req.Method {
				case "initialize":
					send(`{"id":1,"result":{}}`)
				case "initialized":
				case "thread/start", "thread/resume":
					if (req.Method == "thread/resume") != tc.resume || req.Params["cwd"] != "/checkout" || req.Params["model"] != "gpt-5" ||
						tc.resume && req.Params["threadId"] != memberTestThread {
						t.Fatalf("incorrect thread request: %s", b)
					}
					if tc.response != "" {
						send(tc.response)
					} else {
						send(fmt.Sprintf(`{"id":2,"result":{"thread":{"id":%q}}}`, memberTestThread))
					}
				case "turn/start":
					if tc.response != "" || req.Params["threadId"] != memberTestThread {
						t.Fatalf("unexpected turn start: %s", b)
					}
					send(`{"id":3,"result":{"turn":{"id":"turn-1"}}}`)
					send(fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":"turn-1","status":"completed"}}}`, memberTestThread))
				default:
					t.Fatalf("unexpected method %s", req.Method)
				}
			})
			err := app.drive(ctx, wire, s, "/checkout", "prompt", "gpt-5")
			switch {
			case tc.response == "":
				if err != nil || !app.started || app.thread != memberTestThread {
					t.Fatalf("failed turn: started %v, thread %q, error %v", app.started, app.thread, err)
				}
			default:
				if err == nil || app.started || tc.fallback != errors.Is(err, errCodexAppProtocol) ||
					tc.stateError != memberSessionStateError(err.Error()) {
					t.Fatalf("incorrect resume failure: started %v, err %v", app.started, err)
				}
			}
		})
	}
}

func TestMemberSessionGenerationTransitions(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "private-session-test-key-123")
	tm, sink, dir := journalTeam(t)
	m := tm.members["api"]
	claude := []string{"claude", "-p", "--model", "model-a"}
	pi := []string{"pi", "--model", "model-a"}
	piB := []string{"pi", "--model", "model-b"}
	var oldFiles []string
	launch := func(number int, argv []string) *toolSession {
		t.Helper()
		s := prepareMemberTest(t, tm, m, argv...)
		if want := fmt.Sprintf("g%d", number); filepath.Base(s.native.dir) != want || s.native.established {
			t.Fatalf("want fresh generation %s, got %+v", want, s.native)
		}
		full := "# Role\n\ncomplete prompt"
		if !strings.Contains(s.memberSessionInput(full, nil, full), full) {
			t.Fatal("fresh generation didn't receive bootstrap")
		}
		oldFiles = append(oldFiles, memberTestTranscript(t, s.native, s.native.id))
		s.completeMemberSession("", "", nil)
		s.finishInput(false)
		return s
	}
	launch(1, claude)
	launch(2, pi)  // CLI failover
	launch(3, piB) // configured model failover
	if err := tm.recordReset(t.Context(), operation{recorded: &protocol.Review{Round: 1}, Summary: "systematic rework"}); err != nil {
		t.Fatal(err)
	}
	launch(4, piB)
	tm.stopWorker(t.Context(), operation{To: m.id, Summary: "withdraw awaiting rework"})
	if !m.stopped || m.nativeSession != nil {
		t.Fatal("cv_stop didn't invalidate the active generation")
	}
	m.stopped = false // the dispatch revival retains this member and its counter
	launch(5, piB)

	// A 429 preserves the generation and releases a batch the CLI couldn't confirm.
	transient := prepareMemberTest(t, tm, m, piB...)
	tm.inbox[m.id] = []msg{{From: "lead", Text: "unconfirmed follow-up"}}
	batch, _ := transient.takeNativeInput()
	if batch == 0 {
		t.Fatal("failed to claim the test message")
	}
	transient.completeMemberSession("", "", errors.New("HTTP 429 upstream temporarily unavailable"))
	transient.finishInput(true)
	if in := tm.drain(m.id); len(in) != 1 || in[0].Text != "unconfirmed follow-up" {
		t.Fatalf("transient failure lost inbox: %v", in)
	}
	corrupt := prepareMemberTest(t, tm, m, piB...)
	if corrupt.native != transient.native {
		t.Fatal("transient failure changed the generation")
	}
	corrupt.completeMemberSession("", "", fmt.Errorf("%s\ncorrupt session file, credential %s",
		strings.Repeat("long trace ", 120), os.Getenv("OPENAI_API_KEY")))
	corrupt.finishInput(true)
	launch(6, piB)
	missing := oldFiles[len(oldFiles)-1]
	oldFiles = oldFiles[:len(oldFiles)-1]
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	launch(7, piB)
	for _, path := range oldFiles {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("old native file lost: %v", err)
		}
	}

	hasCorrupt, hasMissing := false, false
	for _, ev := range eventsOfKind(t, sink, "note") {
		if strings.Contains(ev.Text, "corrupt session file") {
			hasCorrupt = true
			if strings.ContainsAny(ev.Text, "\n\r") || strings.Contains(ev.Text, os.Getenv("OPENAI_API_KEY")) || len([]rune(ev.Text)) > 320 {
				t.Fatalf("unsafe diagnostic: %q", ev.Text)
			}
		}
		hasMissing = hasMissing || strings.Contains(ev.Text, "native state file is missing")
	}
	if !hasCorrupt || !hasMissing {
		t.Fatalf("missing rotation diagnostics in %s: %v", dir, eventsOfKind(t, sink, "note"))
	}
}

func TestMemberSessionRebuildAfterVerificationFailure(t *testing.T) {
	for _, scenario := range []string{"completion", "preparation", "provisioning failure"} {
		t.Run(scenario, func(t *testing.T) {
			const secret = "private-session-provisioning-test-key"
			host := filepath.Join(t.TempDir(), strings.Repeat("a", 180), strings.Repeat("b", 180)+"\n"+secret)
			if err := os.MkdirAll(host, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PI_CODING_AGENT_DIR", host)
			t.Setenv("OPENAI_API_KEY", secret)
			tm, sink, _ := journalTeam(t)
			m := tm.members["api"]
			first := prepareMemberTest(t, tm, m, "pi")
			old := first.native
			original := memberTestTranscript(t, old, old.id)
			first.completeMemberSession("", "", nil)
			if !old.established || old.file != original || old.rebuild || old.pendingRotate != "" {
				t.Fatalf("expected an established session with no rotation pending: %+v", old)
			}
			first.finishInput(false)
			turn := prepareMemberTest(t, tm, m, "pi")
			if turn.native != old {
				t.Fatal("healthy session was not reused")
			}

			duplicate := filepath.Join(old.dir, old.id+".jsonl")
			const duplicateBody = "{\"type\":\"session\"}\n"
			writeMemberTestFile(t, duplicate, duplicateBody)
			checkEvidence := func() {
				t.Helper()
				for path, want := range map[string]string{
					original:  "{\"type\":\"model_change\",\"provider\":\"test\",\"modelId\":\"pi-test\"}\n",
					duplicate: duplicateBody,
				} {
					data, err := os.ReadFile(path)
					if err != nil || string(data) != want {
						t.Fatalf("previous generation evidence at %s: %q, error %v", path, data, err)
					}
				}
			}
			if scenario == "completion" {
				turn.completeMemberSession("", "", nil)
				if !old.rebuild || old.file != original {
					t.Fatalf("completion should mark the ambiguous generation for rebuild: %+v", old)
				}
			}
			turn.finishInput(false)

			wantNumber := old.number + 1
			if scenario == "provisioning failure" {
				// A looping host manifest entry fails provisioning after mkdir,
				// independent of the permissions of the test process.
				auth := filepath.Join(host, "auth.json")
				if err := os.Symlink("auth.json", auth); err != nil {
					t.Fatal(err)
				}
				failed := newSession(t.Context(), tm, m, false)
				g, err := failed.prepareMemberSession([]string{"pi"}, tm.dir)
				failed.finishInput(true)
				if g != nil || err == nil || m.nativeSession != old {
					t.Fatalf("failed provisioning returned %v, %v with active generation %+v", g, err, m.nativeSession)
				}
				msg := err.Error()
				if !strings.Contains(msg, "provision member native session g2") ||
					!strings.Contains(msg, syscall.ELOOP.Error()) || strings.Contains(msg, secret) ||
					strings.ContainsAny(msg, "\n\r") || len([]rune(msg)) > 320 {
					t.Fatalf("expected a bounded provisioning error with generation and root cause, got %q", msg)
				}
				checkEvidence()
				if err := os.Remove(auth); err != nil {
					t.Fatal(err)
				}
				wantNumber++
			}

			next := prepareMemberTest(t, tm, m, "pi")
			g := next.native
			if g != m.nativeSession || g.number != wantNumber || filepath.Base(g.dir) != fmt.Sprintf("g%d", wantNumber) ||
				g.established || g.file != "" || g.id == old.id {
				t.Fatalf("expected a fresh active generation g%d, got %+v", wantNumber, g)
			}
			const full = "# Role\n\nWorker\n# Issue\n\nRepair the member session"
			if input := next.memberSessionInput(full, nil, full); !strings.HasPrefix(input, full+"\n") {
				t.Fatalf("fresh launch did not get the full bootstrap prompt: %q", input)
			}
			notes := eventTail(t, sink, 20)
			if !strings.Contains(notes, "Worker native session g1 (pi): native state verification failed") ||
				!strings.Contains(notes, "multiple native files match the session identity") {
				t.Fatalf("missing diagnostic for the ambiguous generation: %s", notes)
			}
			checkEvidence()
			memberTestTranscript(t, g, g.id)
			next.completeMemberSession("", "", nil)
			next.finishInput(false)
			if resumed := prepareMemberTest(t, tm, m, "pi"); resumed.native != g || !g.established {
				t.Fatal("replacement session was not established and reused")
			}
		})
	}
}

func TestMemberSessionEffectiveModelChange(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := prepareMemberTest(t, tm, m, "pi")
	file := memberTestTranscript(t, s.native, s.native.id)
	s.completeMemberSession("", "", nil)
	s.finishInput(false)
	next := prepareMemberTest(t, tm, m, "pi")
	if next.native.model != "test/pi-test" || next.native != s.native {
		t.Fatalf("first observed model %q did not establish the native session", next.native.model)
	}
	writeMemberTestFile(t, file, "{\"type\":\"model_change\",\"provider\":\"test\",\"modelId\":\"pi-other\"}\n")
	next.completeMemberSession("", "", nil)
	next.finishInput(false)
	fresh := prepareMemberTest(t, tm, m, "pi")
	if fresh.native.number != 2 || fresh.native.established {
		t.Fatalf("effective model change didn't rotate: %+v", fresh.native)
	}
}

func TestMemberSessionWorkerJourney(t *testing.T) {
	for _, name := range []string{"assign", "talk"} {
		t.Run(name, func(t *testing.T) {
			withoutNamespaceSandbox(t)
			t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
			repo, bin, dir := launchFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/native-session"
			followup := `{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"fix round two"}]}}`
			if name == "talk" {
				followup = `{"name":"cv_talk","arguments":{"to":"w","message":"fix round two"}}`
			}
			lead := fakeModelIn(t, bin, "native-lead", "", []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"round one baseline"}]}}`,
				followup, `{"name":"cv_review","arguments":{}}`,
			})
			worker := piFakeModel(t, bin, "native-worker", "", []string{
				`{"name":"cv_done","arguments":{"summary":"baseline verified"}}`,
				`{"name":"cv_done","arguments":{"summary":"round two fixed"}}`,
			})
			script, err := os.ReadFile(worker[0])
			if err != nil {
				t.Fatal(err)
			}
			script = []byte(strings.Replace(string(script), "cat > \"$d.in-$n.md\"", `cat > "$d.in-$n.md"
session_dir= session_id=
while [ "$#" -gt 0 ]; do
	case "$1" in
		--session-dir) session_dir=$2; shift ;;
		--session-id) session_id=$2; shift ;;
	esac
	shift
done
test -n "$session_id" && test "$session_dir" = "$PI_CODING_AGENT_DIR" || exit 41
if [ "$n" = 1 ]; then
	test ! -e "$session_dir/$session_id.jsonl" || exit 42
else
	test -s "$session_dir/$session_id.jsonl" || exit 43
	echo fixed > feature.txt
fi
printf '{"type":"session","id":"%s"}\n' "$session_id" >> "$session_dir/$session_id.jsonl"`, 1))
			if err := os.WriteFile(worker[0], script, 0755); err != nil {
				t.Fatal(err)
			}
			reviewer := fakeModelIn(t, bin, "native-reviewer", "test -s feature.txt || exit 45", []string{
				`{"name":"cv_approve","arguments":{"summary":"round two verified"}}`,
			})
			journal := &launchRecorder{}
			sink := &memSink{repo: repo}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			result, err := Run(ctx, job, protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 15},
				dir, sink, withLaunchJournalForTest(journal))
			if err != nil || result.Status != "ready" || result.Head == job.Base {
				for _, launch := range journal.forMember("w") {
					t.Logf("Worker launch %d: %s (%s)", launch.Ident.Launch, launch.Outcome, launch.Cause)
				}
				t.Fatalf("Worker rework failed: %v %+v\n%s", err, result, eventTail(t, sink, 24))
			}
			records := journal.forMember("w")
			if len(records) != 2 || records[0].NativeSource != records[1].NativeSource ||
				!strings.Contains(records[0].Input, "# Role") || !strings.Contains(records[0].Input, "round one baseline") ||
				strings.Contains(records[1].Input, "# Role") || strings.Contains(records[1].Input, "round one baseline") ||
				!strings.Contains(records[1].Input, "fix round two") {
				t.Fatalf("expected a bootstrap and a delta on the same generation: %+v", records)
			}
			for _, call := range journal.spool {
				if !call.fileExists {
					t.Fatalf("native state missing during harvest: %+v", call)
				}
			}
		})
	}
}

func TestMemberSessionCodexFallbackLaunch(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	host := t.TempDir()
	t.Setenv("CODEX_HOME", host)
	now := time.Now().UTC()
	writeAuth := func(path, refresh string, hour int) {
		t.Helper()
		writeTestCodexAuth(t, path, map[string]any{
			"auth_mode": "chatgpt", "tokens": map[string]any{
				"access_token":  makeTestJWT(t, map[string]any{"exp": now.Add(time.Duration(hour+3) * time.Hour).Unix()}),
				"refresh_token": refresh,
			},
			"last_refresh": now.Add(time.Duration(hour) * time.Minute).Format(time.RFC3339Nano),
		})
	}
	hostAuth := filepath.Join(host, "auth.json")
	authStart, authResume := filepath.Join(bin, "auth-start.json"), filepath.Join(bin, "auth-resume.json")
	writeAuth(hostAuth, "rt_before_launch_1012", 0)
	writeAuth(authStart, "rt_after_start_1012", 1)
	writeAuth(authResume, "rt_after_resume_1012", 3)
	executable := filepath.Join(bin, "codex")
	body := fmt.Sprintf(`#!/bin/sh
id=%q
file="$CODEX_HOME/sessions/2026/rollout-fake-$id.jsonl"
case " $* " in
	*" app-server "*)
		IFS= read -r request || exit 41
		printf '%%s\n' '{"id":1,"result":{}}'
		IFS= read -r request || exit 42
		IFS= read -r request || exit 43
		if [ -e "$file" ]; then
			case "$request" in *'"method":"thread/resume"'*"$id"*) ;; *) exit 44 ;; esac
			printf '%%s\n' '{"id":2,"error":{"code":-32601,"message":"Method not found"}}'
		else
			case "$request" in *'"method":"thread/start"'*) ;; *) exit 45 ;; esac
			mkdir -p "$(dirname "$file")"
			printf '{"type":"session_meta","payload":{"id":"%%s"}}\n' "$id" > "$file"
			rm -f "$CODEX_HOME/auth.json"
			cp %q "$CODEX_HOME/auth.json"
			printf '{"id":2,"result":{"thread":{"id":"%%s"}}}\n' "$id"
			IFS= read -r request || exit 46
			case "$request" in *'"method":"turn/start"'*"$id"*) ;; *) exit 47 ;; esac
			printf '%%s\n' '{"id":3,"result":{"turn":{"id":"turn-1"}}}'
			printf '{"method":"turn/completed","params":{"threadId":"%%s","turn":{"id":"turn-1","status":"completed"}}}\n' "$id"
		fi
		cat >/dev/null
		;;
	*" exec --sandbox danger-full-access -m gpt-5 resume $id - ")
		case "$*" in *"mcp_servers.clickvibe."*) ;; *) exit 48 ;; esac
		test -s "$file" || exit 49
		grep -q rt_host_refreshed_1012 "$CODEX_HOME/auth.json" || exit 50
		stored_input=$(cat)
		case "$stored_input" in *'# Role'*) exit 51 ;; *'check the follow-up'*) ;; *) exit 52 ;; esac
		cp %q "$CODEX_HOME/auth.json"
		echo 'resumed with exec'
		;;
	*) exit 53 ;;
esac
`, memberTestThread, authStart, authResume)
	if err := os.WriteFile(executable, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	base := headSHA(t, repo)
	journal := &launchRecorder{}
	sink := &memSink{repo: repo}
	m := &member{id: "api", role: "worker", wt: repo, start: base, argv: []string{executable, "exec", "--sandbox", "runner", "-m", "gpt-5", "-"}}
	tm := &team{dir: dir, repo: repo, base: base, job: baseJob(repo), sink: sink, launch: journal, session: "session",
		inbox: map[string][]msg{}, members: map[string]*member{m.id: m}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := tm.call(ctx, m, []msg{{From: "lead", Text: "first step"}}, "", "", false); err != nil {
		t.Fatalf("first Codex App Server turn: %v\n%s", err, eventTail(t, sink, 15))
	}
	g := m.nativeSession
	if !g.established || g.id != memberTestThread {
		t.Fatalf("App Server did not establish the rollout: %+v", g)
	}
	if raw, err := os.ReadFile(hostAuth); err != nil || !strings.Contains(string(raw), "rt_after_start_1012") {
		t.Fatalf("first App Server auth rotation was not synced to the host: %v", err)
	}
	writeAuth(hostAuth, "rt_host_refreshed_1012", 2)
	if _, err := tm.call(ctx, m, []msg{{From: "lead", Text: "check the follow-up"}}, "", "", false); err != nil {
		t.Fatalf("Codex exec fallback: %v\n%s", err, eventTail(t, sink, 15))
	}
	recs := journal.forMember(m.id)
	if len(recs) != 3 || recs[1].Outcome != LaunchFailover || !strings.Contains(recs[2].FinalText, "resumed with exec") ||
		m.nativeSession != g || recs[0].NativeSource != g.dir || recs[2].NativeSource != g.dir {
		t.Fatalf("App Server did not fall back to an explicit resume: %+v", recs)
	}
	if _, err := os.Stat(g.file); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(hostAuth); err != nil || !strings.Contains(string(raw), "rt_after_resume_1012") {
		t.Fatalf("persistent auth rotation was not synced to the host: %v", err)
	}
}

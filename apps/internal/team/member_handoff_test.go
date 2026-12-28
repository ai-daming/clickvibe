package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestMemberContextThreshold(t *testing.T) {
	tests := []struct {
		name, cli, journal, stream string
		tokens, window             int64
		rotate                     bool
	}{
		{
			name: "Claude cache reads reach the boundary", cli: nativeCLIClaude,
			journal: `{"type":"assistant","message":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":10000,"cache_read_input_tokens":110000,"cache_creation_input_tokens":50000}}}`,
			tokens:  120000, rotate: true,
		},
		{
			name: "Claude latest reported request wins over terminal totals", cli: nativeCLIClaude,
			journal: `{"type":"assistant","message":{"model":"claude-haiku-4-5","usage":{"input_tokens":130000}}}
{"type":"assistant","message":{"model":"claude-haiku-4-5","usage":{"input_tokens":19999,"cache_read_input_tokens":100000}}}
{"type":"assistant","message":{"model":"claude-haiku-4-5","usage":{}}}`,
			stream: `{"type":"result","usage":{"input_tokens":300000}}`,
			tokens: 119999,
		},
		{
			name: "Claude terminal with reported model window", cli: nativeCLIClaude,
			stream: `{"type":"result","usage":{"input_tokens":1,"cache_read_input_tokens":60},"modelUsage":{"custom-sonnet":{"contextWindow":101}}}`,
			tokens: 61, window: 101, rotate: true,
		},
		{
			name: "Claude terminal is suppressed by an unreported request", cli: nativeCLIClaude,
			journal: `{"type":"assistant","message":{"model":"claude-haiku-4-5","usage":{}}}`,
			stream:  `{"type":"result","usage":{"input_tokens":200000}}`,
		},
		{
			name: "Codex native last usage excludes cumulative totals", cli: nativeCLICodex,
			journal: `{"type":"turn_context","payload":{"model":"gpt-5.3-codex","model_context_window":100}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150000},"last_token_usage":{"input_tokens":59,"cached_input_tokens":58}}}}`,
			tokens: 59, window: 100,
		},
		{
			name: "Codex token count overrides window", cli: nativeCLICodex,
			journal: `{"type":"turn_context","payload":{"model":"gpt-5.3-codex","model_context_window":1000}}
{"type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":100,"last_token_usage":{"input_tokens":60,"cached_input_tokens":50}}}}`,
			tokens: 60, window: 100, rotate: true,
		},
		{
			name: "Codex exec terminal", cli: nativeCLICodex,
			journal: `{"type":"turn_context","payload":{"model":"gpt-5-codex","model_context_window":100}}`,
			stream:  `{"type":"turn.completed","usage":{"input_tokens":60,"cached_input_tokens":50}}`,
			tokens:  60, window: 100, rotate: true,
		},
		{
			name: "Pi uses model metadata and separate cache reads", cli: nativeCLIPi,
			journal: `{"type":"model_change","modelId":"pi-custom","provider":"custom","model":{"contextWindow":100}}
{"type":"message","message":{"role":"assistant","provider":"custom","model":"pi-custom","usage":{"input":15,"cacheRead":45,"output":8}}}`,
			tokens: 60, window: 100, rotate: true,
		},
		{
			name: "Pi Gemini lookup", cli: nativeCLIPi,
			journal: `{"type":"message","message":{"role":"assistant","provider":"google","model":"gemini-2.5-pro","usage":{"input":10000,"cacheRead":619146}}}`,
			tokens:  629146, rotate: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := &memberSession{cli: test.cli, file: filepath.Join(t.TempDir(), "session.jsonl")}
			writeMemberTestFile(t, g.file, test.journal+"\n")
			c := g.readContext(memberContextLaunch{})
			var stream memberContext
			stream.observe(g.cli, []byte(test.stream), true)
			tokens, ok := c.occupancy(g.cli)
			if !ok && (!c.request || stream.request) {
				tokens, ok = stream.occupancy(g.cli)
			}
			if tokens != test.tokens || ok != (test.tokens != 0) || max(c.window, stream.window) != test.window {
				t.Fatalf("occupancy %d present=%v, metadata windows native=%d stream=%d", tokens, ok, c.window, stream.window)
			}
			g.observeRotation(c, stream, nil, 0, 0, 0)
			if (g.pendingRotate != "") != test.rotate {
				t.Fatalf("rotation reason = %q, want rotation=%v", g.pendingRotate, test.rotate)
			}
		})
	}
	if knownMemberWindow("openai/gpt-5.3-codex") != 400000 || knownMemberWindow("custom-gpt-5-lookalike") != 0 {
		t.Fatal("known model lookup accepted the wrong models")
	}
}

func TestMemberContextLaunchBoundaryAndFallback(t *testing.T) {
	g := &memberSession{cli: nativeCLIPi, file: filepath.Join(t.TempDir(), "session.jsonl")}
	historical := `{"type":"message","message":{"role":"assistant","model":"claude-haiku-4-5","usage":{"input":150000}}}`
	writeMemberTestFile(t, g.file, historical+"\r\n\r\n")
	launch := g.beginContextLaunch()
	current := `{"type":"message","message":{"role":"assistant","model":"claude-haiku-4-5","usage":{"input":30,"cacheRead":30}}}`
	writeMemberTestFile(t, g.file, historical+"\r\n\r\n"+current+"\n")
	c := g.readContext(launch)
	if n, ok := c.occupancy(g.cli); !ok || n != 60 {
		t.Fatalf("expected only this launch's usage, got %d, %v", n, ok)
	}
	g.observeRotation(c, memberContext{}, nil, 200, 0, 10)
	if g.pendingRotate != "" {
		t.Fatalf("token data should take precedence over byte fallback: %s", g.pendingRotate)
	}
	c = g.readContext(g.beginContextLaunch())
	if _, ok := c.occupancy(g.cli); ok || c.model != "/claude-haiku-4-5" {
		t.Fatalf("historical request used as new usage or metadata lost: %+v", c)
	}
	g.observeRotation(c, memberContext{}, nil, 0, 0, 200)
	if !strings.Contains(g.pendingRotate, "200 bytes") {
		t.Fatalf("missing usage did not trigger cumulative bytes fallback: %q", g.pendingRotate)
	}

	g = &memberSession{cli: nativeCLIPi}
	c.setModel("local/unknown-model")
	c.report([]byte(`{"input":1}`))
	for range memberFallbackTurns - 1 {
		g.observeRotation(c, memberContext{}, nil, 1, 1, 0)
	}
	if g.pendingRotate != "" {
		t.Fatalf("premature fallback: %q", g.pendingRotate)
	}
	g.observeRotation(c, memberContext{}, nil, 1, 1, 0)
	if !strings.Contains(g.pendingRotate, "turns") {
		t.Fatalf("no turn fallback for unknown model: %q", g.pendingRotate)
	}
}

func TestMemberHandoffNaturalWake(t *testing.T) {
	for _, scenario := range []string{"managed", "stdout", "error", "timeout", "empty", "write", "read", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			standin := useSandboxStandinIfNestedDenied(t)
			repo, bin, dir := launchFixture(t)
			t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
			const secret = "handoff_private_value_from_provider"
			t.Setenv("OPENAI_API_KEY", secret)
			exe := filepath.Join(bin, "pi")
			action := `echo "base.txt:1 retained pointer"`
			switch scenario {
			case "managed", "retry":
				action = `curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_handoff","arguments":{"note":"base.txt:1 retained pointer"}}}' "$CLICKVIBE_MCP" | grep -q 'Pointer note accepted' || exit 8
echo "ignore stdout when managed tool succeeded"`
			case "error":
				action = `printf '%0300d\n%s\nprovider refused handoff\n' 0 "$OPENAI_API_KEY" >&2; exit 9`
			case "timeout":
				action = `sleep 20`
			case "empty":
				action = `printf ' \n'`
			}
			if !standin {
				action = `if (echo changed > forbidden-handoff-file) 2>/dev/null; then exit 27; fi
` + action
			}
			script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift ;;
  esac
  shift
done
test -n "$sid" || exit 41
file="$PI_CODING_AGENT_DIR/$sid.jsonl"
input=$(cat)
case "$input" in
  *'read-only session rotation handoff'*)
    test -s "$file" || exit 42
    %s
    ;;
  *'transient bootstrap'*)
    printf '{"type":"session","id":"%%s"}\n' "$sid" >> "$file"
    echo 'upstream network timeout' >&2; exit 9
    ;;
  *'first delivery'*)
    printf '{"type":"session","id":"%%s"}\n' "$sid" >> "$file"
    printf '%%s\n' '{"type":"model_change","provider":"test","modelId":"test-model","contextWindow":100}' '{"type":"message","message":{"role":"assistant","provider":"test","model":"test-model","usage":{"input":10,"cacheRead":50}}}' >> "$file"
    echo 'old transcript only'
    ;;
  *'next assignment'*)
    printf '{"type":"session","id":"%%s"}\n' "$sid" >> "$file"
    echo 'continued task'
    ;;
  *) exit 43 ;;
esac
`, action)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}

			base := headSHA(t, repo)
			m := &member{id: "MiXeD", role: "worker", wt: repo, start: base, argv: []string{exe, "-p"}}
			sink := &memSink{repo: repo}
			journal := &launchRecorder{}
			job := baseJob(repo)
			job.Base, job.Digest = base, "issue-before"
			tm := &team{dir: dir, repo: repo, base: base, job: job, sink: sink, launch: journal, session: "handoff-test",
				inbox: map[string][]msg{}, members: map[string]*member{m.id: m}}
			if scenario == "timeout" {
				tm.models.TimeoutSeconds = 1
			}
			call := func(task string) error {
				_, err := tm.call(t.Context(), m, nil, task, "", true)
				return err
			}
			if err := call("first delivery"); err != nil {
				t.Fatal(err)
			}
			old := m.nativeSession
			if old == nil || old.number != 1 || !strings.Contains(old.pendingRotate, "60/100") {
				t.Fatalf("first launch did not schedule the handoff: %+v", old)
			}
			if len(journal.forMember(m.id)) != 1 {
				t.Fatal("handoff ran before the next wake")
			}
			dirName := filepath.Join(dir, "handoff")
			notePath := filepath.Join(dirName, "4d69586544.md")
			wantNote := scenario == "managed" || scenario == "stdout" || scenario == "retry"
			if scenario == "write" {
				writeMemberTestFile(t, dirName, "path already occupied")
			}
			// Prepare the new generation before the task to simulate an
			// external baseline advance or a lost note between the two steps.
			if wantNote || scenario == "read" {
				s := newSession(t.Context(), tm, m, true)
				g, err := s.prepareMemberSession(m.argv, m.wt)
				s.finishInput(false)
				if err != nil || g.number != 2 || g.established {
					t.Fatalf("prepare bootstrap: %+v %v", g, err)
				}
				data, err := os.ReadFile(notePath)
				if err != nil || !strings.Contains(string(data), "Source generation: g1\nBase: "+base+"\nCheckout HEAD: "+base+"\nIssue digest: issue-before") {
					t.Fatalf("private anchored note: %s %v", data, err)
				}
				if scenario == "read" {
					if err := os.Remove(notePath); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := privateGit(t.Context(), repo, "", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "external baseline advance"); err != nil {
					t.Fatal(err)
				}
				tm.base, tm.job.Base, tm.job.Digest, tm.spec = headSHA(t, repo), headSHA(t, repo), "issue-after", "updated spec"
				tm.job.Feedback = "new user feedback"
				tm.lastReview = "current finding"
				tm.job.Handoff = &protocol.Handoff{Head: tm.base, CI: &protocol.CIDiagnosis{Head: tm.base, Note: "current CI diagnosis"}}
			}
			if scenario == "retry" {
				if err := call("transient bootstrap"); err == nil {
					t.Fatal("expected the first bootstrap to fail")
				}
				if _, err := os.Stat(notePath); err != nil || m.nativeSession.established {
					t.Fatalf("pointer note lost before establishment: %v", err)
				}
			}
			if err := call("next assignment"); err != nil {
				t.Fatalf("task after rotation: %v\n%s", err, eventTail(t, sink, 20))
			}
			launches := journal.forMember(m.id)
			wantLaunches := 3
			if scenario == "retry" {
				wantLaunches++
			}
			if len(launches) != wantLaunches || launches[0].NativeSource != launches[1].NativeSource ||
				launches[len(launches)-1].NativeSource == launches[1].NativeSource ||
				m.nativeSession.number != 2 || !m.nativeSession.established || m.nativeHandoff != nil {
				t.Fatalf("expected initial task, same-generation handoff, and established new generation: %v", launches)
			}
			input := launches[len(launches)-1].Input
			if !strings.HasPrefix(input, "# Authoritative facts") || !strings.Contains(input, "# Role") || !strings.Contains(input, "next assignment") || strings.Contains(input, "old transcript only") {
				t.Fatalf("expected clean full bootstrap: %s", input)
			}
			pointer := strings.Index(input, "# Handoff pointer note (non-authoritative)")
			if wantNote {
				for _, fact := range []string{"Current base: " + tm.base, "Checkout HEAD: " + tm.base,
					"Current requirement (issue-after)", "Current spec: updated spec", "new user feedback", "current finding", "current CI diagnosis"} {
					if i := strings.Index(input, fact); i < 0 || i > pointer {
						t.Fatalf("current fact %q missing above pointer: %s", fact, input)
					}
				}
				for _, anchor := range []string{"navigation only", "must verify the real files", "Base: " + base,
					"Checkout HEAD: " + base, "Issue digest: issue-before", "base.txt:1 retained pointer"} {
					if !strings.Contains(input[pointer:], anchor) {
						t.Fatalf("missing handoff content %q: %s", anchor, input[pointer:])
					}
				}
				if strings.Contains(input[pointer:], "ignore stdout") {
					t.Fatal("stdout overrode the managed note")
				}
			} else if pointer >= 0 {
				t.Fatalf("unexpected handoff after %s failure: %q", scenario, input[pointer:])
			}
			wantCause := map[string]string{"error": "provider refused handoff", "timeout": "pointer handoff timed out", "empty": "empty pointer note", "write": "write pointer handoff", "read": "read pointer handoff"}[scenario]
			if wantCause != "" {
				found := false
				for _, event := range eventsOfKind(t, sink, "note") {
					if strings.Contains(event.Text, wantCause) {
						found = true
						if strings.ContainsAny(event.Text, "\n\r") || len([]rune(event.Text)) > 320 || strings.Contains(event.Text, secret) || strings.Contains(event.Text, dir) {
							t.Fatalf("unsafe handoff diagnostic: %q", event.Text)
						}
					}
				}
				if !found {
					t.Fatalf("missing diagnostic %q: %v", wantCause, eventsOfKind(t, sink, "note"))
				}
			}
			if scenario != "write" {
				if _, err := os.Stat(notePath); !os.IsNotExist(err) {
					t.Fatalf("handoff note still on disk: %v", err)
				}
			}
			status, err := privateGit(t.Context(), repo, "", "status", "--porcelain")
			if err != nil || status != "" || headSHA(t, repo) != tm.base {
				t.Fatalf("handoff changed Git checkout or commits: %s %v", status, err)
			}
		})
	}
}

func TestMemberHandoffStorageAndEpoch(t *testing.T) {
	for _, action := range []string{"reset", "stop"} {
		t.Run(action, func(t *testing.T) {
			repo := initRepoIn(t, t.TempDir())
			dir := t.TempDir()
			base := headSHA(t, repo)
			m := &member{id: "CON.", role: "worker", wt: repo, start: base}
			g := &memberSession{number: 1, cli: nativeCLIPi, pendingRotate: "pending"}
			m.nativeSession = g
			tm := &team{dir: dir, repo: repo, base: base, job: baseJob(repo), sink: &memSink{repo: repo},
				members: map[string]*member{m.id: m}, inbox: map[string][]msg{}}
			s := newSession(t.Context(), tm, m, false)
			path, err := s.writeMemberHandoff(g, base, strings.Repeat("锚🚦", 1500))
			if err != nil {
				t.Fatal(err)
			}
			if file := filepath.Base(path); file != "434f4e2e.md" {
				t.Fatalf("unexpected encoded ID: %s", file)
			}
			data, err := os.ReadFile(filepath.Join(dir, "handoff", "434f4e2e.md"))
			if err != nil || len(data) > memberHandoffLimit || len(data) <= memberHandoffLimit-utf8.UTFMax || !utf8.Valid(data) {
				t.Fatalf("note cap/encoding: %d bytes valid=%v err=%v", len(data), utf8.Valid(data), err)
			}
			m.nativeHandoff = &memberHandoff{path: path}
			if action == "reset" {
				if err := tm.recordReset(t.Context(), operation{recorded: &protocol.Review{Round: 1}, Summary: "reset test"}); err != nil {
					t.Fatal(err)
				}
			} else {
				tm.stopWorker(t.Context(), operation{To: m.id, Summary: "stop test"})
			}
			if m.nativeSession != nil || m.nativeHandoff != nil || m.nativeEpoch != 1 {
				t.Fatal("epoch boundary retained pointer handoff state")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("stale note on disk: %v", err)
			}
			if bootstrap, note := s.memberHandoffInput(g); bootstrap || note != "" {
				t.Fatal("detached epoch can read a stale note")
			}
		})
	}
}

func TestMemberHandoffOnlyManagedTool(t *testing.T) {
	s := &toolSession{handoff: &memberHandoffCapture{}}
	if boardProperties(t, s, "cv_handoff") == nil || boardProperties(t, s, "cv_exec") != nil ||
		boardProperties(t, s, "cv_done") != nil || !boardCall(t, s, 1, "cv_exec", `{"command":"false"}`).IsError {
		t.Fatal("handoff must only allow cv_handoff")
	}
	if s.inputReady() != nil {
		t.Fatal("handoff must not receive normal inbox input")
	}
	if got := s.handoff.text(nativeCLICodex, `{"type":"item.completed","item":{"type":"agent_message","text":"file.go:42 actual note"}}
{"type":"turn.completed"}`); got != "file.go:42 actual note" {
		t.Fatalf("could not recover a Codex exec text note: %q", got)
	}
	if got := s.handoff.text(nativeCLIPi, `{"type":"session","id":"not a note"}`); got != "" {
		t.Fatalf("accepted control output as a note: %q", got)
	}
}

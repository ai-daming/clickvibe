package team

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---- mapping ----

func TestMapCodexAppArgs(t *testing.T) {
	pos := []struct {
		name string
		args []string
		want []string
	}{
		{"plain", []string{"codex", "exec", "--sandbox", "runner", "-"}, []string{"codex", "app-server", "--stdio"}},
		{"mcp", []string{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "exec", "--sandbox", "runner", "-"}, []string{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "app-server", "--stdio"}},
		{"model", []string{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "exec", "--sandbox", "runner", "-m", "gpt-5", "-"}, []string{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "app-server", "--stdio"}},
	}
	for _, c := range pos {
		got, ok := mapCodexAppArgs(c.args)
		if !ok || !slices.Equal(got.appArgv, c.want) {
			t.Errorf("%s: mapped %v ok=%v", c.name, got, ok)
		}
	}
	if l, ok := mapCodexAppArgs([]string{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "exec", "--sandbox", "runner", "--model", "gpt-5", "-"}); !ok || l.model != "gpt-5" {
		t.Errorf("long model flag: %v ok=%v", l, ok)
	}
	neg := [][]string{
		{"codex", "exec", "--sandbox", "workspace-write", "-"},
		{"codex", "exec", "--sandbox", "read-only", "-"},
		{"codex", "exec", "--sandbox", "runner", "--add-dir", "/tmp/x", "-"},
		{"codex", "exec", "--sandbox", "runner", "--profile", "x", "-"},
		{"codex", "exec", "--sandbox", "runner"},
		{"codex", "exec", "--sandbox", "runner", "-", "extra"},
		{"codex", "exec", "-"},
		{"codex", "--sandbox=runner", "exec", "-"},
		{"codex", "-c", "model=gpt-5", "exec", "--sandbox", "runner", "-"},
		{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "exec", "--sandbox", "runner", "-m", "", "-"},
		{"codex", "-c", "mcp_servers.clickvibe.mcp=/x", "exec", "--sandbox", "runner", "-m", "--skip-git-repo-check", "-"},
		{"claude", "-p"},
		{},
	}
	for _, args := range neg {
		if l, ok := mapCodexAppArgs(args); ok {
			t.Errorf("args %v unexpectedly mapped to %v", args, l.appArgv)
		}
	}
}

type codexFrameSink func([]byte)

func (send codexFrameSink) Write(b []byte) (int, error) { send(b); return len(b), nil }

// Feed responses at the exact point a frame is written. The real parser
// and driver run with no sleeps or concurrent test-state inspection.
func TestCodexAppDelivery(t *testing.T) {
	for _, sc := range []string{"confirm", "echo-before-ack", "rejected", "turn-mismatch", "ack-only", "wrong-client", "late", "broken-stream", "bad-init", "failed-start", "failed-turn", "approval"} {
		t.Run(sc, func(t *testing.T) {
			tm, _, _ := journalTeam(t)
			m := tm.members["api"]
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			s := newSession(ctx, tm, m, false)
			if err := tm.queueMessage(ctx, "lead", m.id, "steer me"); err != nil {
				t.Fatal(err)
			}
			app := newCodexApp()
			parser := app.parser(nil, func() {})
			inject := func(line string) { parser.dispatch([]byte(line)) }
			sent := 0
			initialized := false
			wire := codexFrameSink(func(b []byte) {
				var f struct {
					Method string
					Params struct {
						Model, Cwd, Sandbox, ApprovalPolicy, ThreadID, ExpectedTurnID, ClientUserMessageID string
						Input                                                                              []struct{ Text string }
					}
				}
				if err := json.Unmarshal(b, &f); err != nil {
					t.Fatal(err)
				}
				p := f.Params
				switch f.Method {
				case "initialize":
					inject(`{"id":1,"result":{}}`)
				case "initialized":
					initialized = true
				case "thread/start":
					if !initialized || p.Cwd != "/wt" || p.Model != "gpt-5" || p.Sandbox != "danger-full-access" || p.ApprovalPolicy != "never" {
						t.Fatalf("unexpected thread settings %s", b)
					}
					if sc == "bad-init" {
						inject(`{"id":2,"error":{"message":"protocol mismatch"}}`)
						return
					}
					inject(`{"id":2,"result":{"thread":{"id":"t"}}}`)
				case "turn/start":
					if p.ThreadID != "t" || len(p.Input) != 1 || p.Input[0].Text != "initial" {
						t.Fatalf("unexpected turn %s", b)
					}
					if sc == "failed-start" {
						inject(`{"id":3,"error":{"message":"turn rejected"}}`)
						return
					}
					inject(`{"id":3,"result":{"turn":{"id":"u"}}}`)
				case "turn/steer":
					sent++
					if p.ThreadID != "t" || p.ExpectedTurnID != "u" || p.ClientUserMessageID != "cv-4" || len(p.Input) != 1 || p.Input[0].Text != "lead — steer me" {
						t.Fatalf("unexpected steer %s", b)
					}
					const ack = `{"id":4,"result":{"turnId":"u"}}`
					const echo = `{"method":"item/completed","params":{"threadId":"t","turnId":"u","item":{"type":"userMessage","id":"m","clientId":"cv-4"}}}`
					switch sc {
					case "confirm":
						inject(ack)
						inject(echo)
						inject(echo)
					case "echo-before-ack":
						inject(echo)
						inject(ack)
					case "rejected":
						inject(`{"id":4,"error":{"message":"no active turn to steer"}}`)
					case "turn-mismatch":
						inject(`{"id":4,"result":{"turnId":"other"}}`)
						inject(echo)
					case "ack-only":
						inject(ack)
					case "wrong-client":
						inject(ack)
						inject(strings.Replace(echo, "cv-4", "cv-9", 1))
					case "late":
						inject(ack)
						inject(strings.Replace(echo, `"u"`, `"v"`, 1))
						inject(`{"method":"item/completed","params":{"threadId":"other","turnId":"u","item":{"type":"agentMessage","text":"stale"}}}`)
						inject(`{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"old","status":"failed"}}}`)
					case "failed-turn":
						inject(`{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"u","status":"failed","error":{"message":"model exploded"}}}}`)
						return
					case "broken-stream":
						cancel()
						return
					case "approval":
						inject(`{"id":99,"method":"execCommandApproval","params":{}}`)
						return
					}
					inject(`{"method":"item/completed","params":{"threadId":"t","turnId":"u","item":{"type":"agentMessage","text":"answer"}}}`)
					inject(`{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"u","status":"completed"}}}`)
				default:
					t.Fatalf("unexpected frame %s", b)
				}
			})
			err := app.drive(ctx, wire, s, "/wt", "initial", "gpt-5")
			failures := map[string]string{"bad-init": "protocol mismatch", "failed-start": "turn rejected", "broken-stream": "canceled", "failed-turn": "model exploded", "approval": "execCommandApproval"}
			if reason, ok := failures[sc]; ok {
				if err == nil || !strings.Contains(err.Error(), reason) || errors.Is(err, errCodexAppProtocol) != (sc == "bad-init") || app.started != (sc != "bad-init") {
					t.Fatalf("phase %s, started=%v err=%v", sc, app.started, err)
				}
				return
			}
			if err != nil || sent != 1 || app.text() != "answer" {
				t.Fatalf("steer count=%d result=%q err=%v", sent, app.text(), err)
			}
			if sc == "confirm" || sc == "echo-before-ack" {
				if len(s.mb.read) != 1 || len(tm.drain(m.id)) != 0 || len(s.mb.pending) != 0 {
					t.Fatal("message not confirmed exactly once")
				}
			} else if in := tm.drain(m.id); len(in) != 1 || in[0].Text != "steer me" || !s.mb.sealed || len(s.mb.read) != 0 {
				t.Fatalf("unconfirmed update lost: %v", in)
			}
		})
	}
}

func expectEvent(t *testing.T, app *codexApp) codexAppFrame {
	t.Helper()
	select {
	case fr := <-app.events:
		return fr
	case <-time.After(2 * time.Second):
		t.Fatal("expected frame never delivered")
		return codexAppFrame{}
	}
}

func noEvent(t *testing.T, app *codexApp) {
	t.Helper()
	select {
	case fr := <-app.events:
		t.Fatalf("unexpected frame delivered: %+v", fr)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestCodexAppParserRoutesAndIgnores(t *testing.T) {
	app := newCodexApp()
	var raw bytes.Buffer
	touches := 0
	p := app.parser(&raw, func() { touches++ })
	var id7 int64 = 7
	lines := []string{
		`{"id":7,"result":{"turnId":"u1"}}`,
		`{"id":8,"error":{"message":"nope"}}`,
		`{"method":"codex/event/proc-exit","params":{}}`,
		`{"method":"heartbeat"}`,
		`{"method":"item/started","params":{"threadId":"t1","itemId":"x"}}`,
		`{"method":"item/agentMessage/delta","params":{"threadId":"t1","delta":"he"}}`,
		`{"method":"item/completed","params":{"threadId":"t1","turnId":"u1","item":{"type":"agentMessage","id":"a1","text":"hello"}}}`,
		`{"method":"item/completed","params":{"threadId":"t1","turnId":"u1","item":{"type":"userMessage","id":"i1","content":[{"type":"text","text":"steer"}]}}}`,
		`{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u1","status":"completed","error":null}}}`,
		`{"method":"turn/completed","params":{"threadId":"t9","turn":{"id":"u9","status":"failed","error":{"message":"bad"}}}}`,
	}
	// Feed split across arbitrary write boundaries: framing is preserved.
	all := []byte(strings.Join(lines, "\n") + "\n")
	if _, err := p.Write(all[:30]); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write(all[30:]); err != nil {
		t.Fatal(err)
	}
	// Responses with numeric ids are delivered; error responses carry their
	// reason; the completed agentMessage and the completed turn of u1 route
	// through; the failed turn of another turn does too.
	fr := expectEvent(t, app)
	if fr.ID == nil || *fr.ID != id7 || fr.Result.TurnID != "u1" || fr.Error != nil {
		t.Fatalf("response 7: %+v", fr)
	}
	fr = expectEvent(t, app)
	if fr.ID == nil || *fr.ID != 8 || fr.Error == nil || fr.Error.Message != "nope" {
		t.Fatalf("response 8: %+v", fr)
	}
	fr = expectEvent(t, app)
	if fr.Method != "item/completed" || fr.Params.Item.Type != "agentMessage" || fr.Params.Item.Text != "hello" {
		t.Fatalf("agentMessage: %+v", fr)
	}
	fr = expectEvent(t, app)
	if fr.Method != "item/completed" || fr.Params.Item.Type != "userMessage" || fr.Params.Item.ID != "i1" {
		t.Fatalf("userMessage: %+v", fr)
	}
	fr = expectEvent(t, app)
	if fr.Method != "turn/completed" || fr.Params.Turn.ID != "u1" || fr.Params.Turn.Status != "completed" {
		t.Fatalf("completed turn: %+v", fr)
	}
	fr = expectEvent(t, app)
	if fr.Method != "turn/completed" || fr.Params.Turn.ID != "u9" || fr.Params.Turn.Error == nil || fr.Params.Turn.Error.Message != "bad" {
		t.Fatalf("failed turn: %+v", fr)
	}
	noEvent(t, app)
	// Heartbeats and unknown notifications never touch progress.
	if touches != 2 { // item/started, delta
		t.Fatalf("progress touches: %d", touches)
	}
	if !bytes.HasPrefix(raw.Bytes(), all[:30]) || len(raw.Bytes()) != len(all) {
		t.Fatal("raw passthrough lost bytes")
	}
}

func TestCodexAppParserRefusesServerRequestAndInvalidFrame(t *testing.T) {
	app := newCodexApp()
	p := app.parser(nil, func() {})
	p.dispatch([]byte(`{"id":9,"method":"execCommandApproval","params":{}}`))
	select {
	case err := <-app.bad:
		if !strings.Contains(err.Error(), "execCommandApproval") {
			t.Fatalf("refusal: %v", err)
		}
	default:
		t.Fatal("server request not refused")
	}
	p.dispatch([]byte(`not json at all`))
	select {
	case err := <-app.bad:
		if err == nil {
			t.Fatal("empty error")
		}
	default:
		t.Fatal("invalid frame not signalled")
	}
}

func TestCodexAppParserOverflowFails(t *testing.T) {
	app := newCodexApp()
	p := app.parser(nil, func() {})
	// A stalled consumer must never block the parser: overflow is fatal.
	for i := 0; i < 65; i++ {
		p.dispatch([]byte(`{"method":"item/completed","params":{"threadId":"t","turnId":"u","item":{"type":"agentMessage","text":"x"}}}`))
	}
	select {
	case err := <-app.bad:
		if err == nil {
			t.Fatal("empty overflow error")
		}
	default:
		t.Fatal("overflow not recorded")
	}
}

func TestCodexAppParserOversizedFrameFails(t *testing.T) {
	app := newCodexApp()
	p := app.parser(nil, func() {})
	huge := strings.Repeat("x", 8<<20+10)
	if _, err := p.Write([]byte(huge)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-app.bad:
		if err == nil {
			t.Fatal("empty size error")
		}
	default:
		t.Fatal("oversized frame not signalled")
	}
	if len(p.buf) != 0 {
		t.Fatal("oversized frame buffer not dropped")
	}
}

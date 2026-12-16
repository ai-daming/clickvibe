package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestSessionDriverProtocol(t *testing.T) {
	for _, backend := range []string{"pi", "codex", "claude", "acp"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, backend)
			const proxyURL = "http://proxy.example:7890"
			writeScript(t, root, backend, `#!/bin/sh
if [ "$HTTPS_PROXY" != "http://proxy.example:7890" ] || [ "$https_proxy" != "$HTTPS_PROXY" ] ||
   [ "$NO_PROXY" != "127.0.0.1,localhost,::1,.corp.example" ] || [ "$no_proxy" != "$NO_PROXY" ] ||
   [ -n "${CLICKVIBE_DAEMON_TOKEN+x}" ]; then
  echo 'agent proxy environment did not match' >&2
  exit 1
fi
exec "$CV_DRIVER_FIXTURE" -test.run '^TestSessionDriverHelper$'
`)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CV_DRIVER_FIXTURE", exe)
			t.Setenv("CV_DRIVER_BACKEND", backend)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv(config.ControlTokenEnv, "fixture-secret")
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			if backend == "acp" {
				t.Setenv("CLICKVIBE_ACP_BRIDGE", bin)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cli := CLI{Proxy: config.Proxy{URL: proxyURL, NoProxy: []string{".corp.example"}}}
			d := NewSessionDriverWithCLI(cli)
			defer d.Close()
			if err := d.Start(ctx, SessionConfig{Role: config.Role{Backend: backend}, WorkDir: root, SessionDir: root}); err != nil {
				t.Fatal(err)
			}
			if d.SessionID() == "" {
				t.Fatal("session id was not confirmed")
			}
			if backend == "acp" && d.(interface{ CanReclaim() bool }).CanReclaim() {
				t.Fatal("reclaim tries to resume an agent without the load capability")
			}
			if err := d.Send(ctx, "first", SendSteer); err != nil {
				t.Fatal(err)
			}
			waitSessionKind(t, ctx, d, SessionTurnStarted)
			strict := d.(interface {
				SendRunning(context.Context, string, SendMode) error
			})
			steerErr := strict.SendRunning(ctx, "steering", SendSteer)
			if (backend == "acp" && !errors.Is(steerErr, ErrSteerUnsupported)) || (backend != "acp" && steerErr != nil) {
				t.Fatalf("active steering: %v", steerErr)
			}
			if err := d.Send(ctx, "replacement", SendInterrupt); err != nil {
				t.Fatal(err)
			}
			finished := waitSessionKind(t, ctx, d, SessionTurnFinished)
			if !finished.Aborted || finished.Err != nil {
				t.Fatalf("abort did not finish the previous turn: %+v", finished)
			}
			waitSessionKind(t, ctx, d, SessionTurnStarted)
			finished = waitSessionKind(t, ctx, d, SessionTurnFinished)
			if finished.Aborted || finished.Err != nil || finished.Text != "replacement accepted" {
				t.Fatalf("replacement did not finish independently: %+v", finished)
			}
			if err := strict.SendRunning(ctx, "too late", SendSteer); !errors.Is(err, ErrSessionIdle) {
				t.Fatalf("strict steer opened a new turn: %v", err)
			}
			if backend == "pi" {
				// A Pi steer can be accepted by the protocol just after the
				// current turn settled. The native queue must be cleared
				// before the caller sends the same input into its next turn.
				if err := d.Send(ctx, "race start", SendSteer); err != nil {
					t.Fatal(err)
				}
				waitSessionKind(t, ctx, d, SessionTurnStarted)
				if err := strict.SendRunning(ctx, "race steer", SendSteer); !errors.Is(err, ErrSessionIdle) {
					t.Fatalf("expected raced steering to stay pending: %v", err)
				}
				waitSessionKind(t, ctx, d, SessionTurnFinished)
				if err := d.Send(ctx, "replacement", SendSteer); err != nil {
					t.Fatal(err)
				}
				if event := waitSessionKind(t, ctx, d, SessionTurnFinished); event.Text != "replacement accepted" {
					t.Fatalf("raced steering left an orphan input: %+v", event)
				}
			}
			pid, marker := d.ProcessInfo()
			if err := d.Close(); err != nil || ProcessAlive(ctx, pid, marker) {
				t.Fatalf("agent process remains after close: %v", err)
			}
			if backend == config.BackendPi {
				result, err := cli.RunSession(ctx, AgentRequest{
					Role: config.Role{Backend: backend}, WorkDir: root, SessionDir: root, Prompt: "replacement",
				}, Hooks{})
				if err != nil || result.Text != "replacement accepted" {
					t.Fatalf("one-shot session did not use proxy environment: %v", err)
				}
			}
		})
	}
}

func TestSessionDriverProxyFailureRedactsCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
read -r request
printf 'proxy %s connection refused\n' "$HTTPS_PROXY" >&2
exit 1
`)
	cli := CLI{Proxy: config.Proxy{URL: "socks5h://proxy-user:proxy-secret@proxy.example:1080"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	driver := NewSessionDriverWithCLI(cli)
	defer driver.Close()
	err := driver.Start(ctx, SessionConfig{Role: config.Role{Backend: config.BackendPi}, WorkDir: dir, SessionDir: dir})
	if err == nil || !strings.Contains(err.Error(), "proxy.example:1080 connection refused") {
		t.Fatalf("missing agent proxy failure detail: %v", err)
	}
	if strings.Contains(err.Error(), "proxy-secret") || strings.Contains(err.Error(), "proxy-user") {
		t.Fatal("agent startup failure exposed proxy credentials")
	}
}

func TestSessionDriverHelper(t *testing.T) {
	backend := os.Getenv("CV_DRIVER_BACKEND")
	if backend == "" {
		return
	}
	print := func(value any) {
		if err := json.NewEncoder(os.Stdout).Encode(value); err != nil {
			os.Exit(3)
		}
	}
	var acpPromptID any
	var piRetainedSteer bool
	claudeSession := ""
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		var frame map[string]any
		if err := json.Unmarshal(input.Bytes(), &frame); err != nil {
			os.Exit(3)
		}
		id, method, kind := frame["id"], frame["method"], frame["type"]
		rpcReply := func(result any) {
			print(map[string]any{"id": id, "result": result})
		}
		piReply := func(data any) {
			print(map[string]any{"id": id, "type": "response", "success": true, "data": data})
		}
		claudeReply := func() {
			print(map[string]any{"type": "control_response", "response": map[string]any{"request_id": frame["request_id"], "subtype": "success"}})
		}
		codexTurn := func(status, turnID string) {
			print(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "session", "turn": map[string]string{"id": turnID, "status": status}}})
		}
		switch {
		case backend == "pi" && kind == "get_state":
			piReply(map[string]string{"sessionId": "session"})
		case backend == "pi" && kind == "steer":
			if frame["message"] == "race steer" {
				print(map[string]string{"type": "agent_settled"})
				piRetainedSteer = true
			}
			piReply(nil)
		case backend == "pi" && kind == "clear_queue":
			piRetainedSteer = false
			piReply(nil)
		case backend == "pi" && kind == "abort":
			print(map[string]string{"type": "agent_settled"})
			piReply(nil)
		case backend == "pi" && kind == "prompt":
			if piRetainedSteer {
				os.Exit(4)
			}
			if frame["message"] == "replacement" {
				print(map[string]any{"type": "message_end", "message": fixtureMessage("replacement accepted")})
				print(map[string]string{"type": "agent_settled"})
			}
			piReply(map[string]string{"disposition": "started"})
		case method == "initialized":
		case method == "initialize" && backend == "codex":
			rpcReply(map[string]any{})
		case method == "thread/start":
			rpcReply(map[string]any{"thread": map[string]string{"id": "session"}})
		case method == "turn/start":
			params, _ := frame["params"].(map[string]any)
			inputs, _ := params["input"].([]any)
			in, _ := inputs[0].(map[string]any)
			turnID := fmt.Sprint(in["text"])
			rpcReply(map[string]any{"turn": map[string]string{"id": turnID}})
			if turnID == "replacement" {
				print(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "session", "turnId": turnID,
					"item": map[string]string{"type": "agentMessage", "text": "replacement accepted"}}})
				codexTurn("completed", turnID)
			}
		case method == "turn/steer":
			if frame["params"].(map[string]any)["expectedTurnId"] != "first" {
				os.Exit(3)
			}
			rpcReply(nil)
		case method == "turn/interrupt":
			rpcReply(nil)
			codexTurn("interrupted", "first")
		case backend == "claude" && kind == "control_request":
			claudeReply()
			request := frame["request"].(map[string]any)
			if request["subtype"] == "interrupt" {
				if request["cancel_queued"] != true {
					os.Exit(4)
				}
				print(map[string]any{"type": "result", "session_id": claudeSession})
			}
		case backend == "claude" && kind == "user":
			claudeSession, _ = frame["session_id"].(string)
			if frame["message"].(map[string]any)["content"] == "replacement" {
				print(map[string]any{"type": "result", "session_id": claudeSession, "result": "replacement accepted"})
			}
		case method == "initialize" && backend == "acp":
			rpcReply(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]bool{"loadSession": false}})
		case method == "session/new":
			rpcReply(map[string]string{"sessionId": "session"})
		case method == "session/prompt":
			params, _ := frame["params"].(map[string]any)
			inputs, _ := params["prompt"].([]any)
			in, _ := inputs[0].(map[string]any)
			if in["text"] == "replacement" {
				print(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "session", "update": map[string]any{
					"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "replacement accepted"},
				}}})
				rpcReply(map[string]string{"stopReason": "end_turn"})
			} else {
				acpPromptID = id
			}
		case method == "session/cancel":
			print(map[string]any{"id": acpPromptID, "result": map[string]string{"stopReason": "cancelled"}})
		default:
			os.Exit(3)
		}
	}
	os.Exit(0)
}

func fixtureMessage(text string) map[string]any {
	return map[string]any{"role": "assistant", "content": []map[string]string{{"type": "text", "text": text}}}
}

func TestStdioScanLargeNDJSON(t *testing.T) {
	const wantLineBytes = 1111392
	prefix := `{"method":"item/completed","params":{"threadId":"th-large","turnId":"turn-large","item":{"type":"agentMessage","text":"`
	suffix := `"}}}`
	line := prefix + strings.Repeat("x", wantLineBytes-len(prefix)-len(suffix)) + suffix
	if len(line) != wantLineBytes {
		t.Fatalf("fixture line = %d bytes, want exactly %d", len(line), wantLineBytes)
	}
	if !json.Valid([]byte(line)) {
		t.Fatal("fixture line must be valid Codex NDJSON")
	}

	path := filepath.Join(t.TempDir(), "codex-large.ndjson")
	if err := os.WriteFile(path, append([]byte(line), '\n'), 0600); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture file: %v", err)
	}
	defer f.Close()

	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, &codexProtocol{})
	var deliveries [][]byte
	if err := d.scan("stdout", f, func(chunk []byte) {
		deliveries = append(deliveries, append([]byte(nil), chunk...))
	}); err != nil {
		t.Fatalf("scan of a %d-byte NDJSON line failed: %v", wantLineBytes, err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("scanner delivered %d lines, want exactly 1", len(deliveries))
	}
	if string(deliveries[0]) != line {
		t.Fatalf("scanner delivered %d bytes, want the full %d-byte Codex NDJSON line (no truncation)", len(deliveries[0]), wantLineBytes)
	}
}

func TestStdioScanLineTooLong(t *testing.T) {
	line := strings.Repeat("x", (32<<20)+1)
	path := filepath.Join(t.TempDir(), "agent-oversize.ndjson")
	if err := os.WriteFile(path, append([]byte(line), '\n'), 0600); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture file: %v", err)
	}
	defer f.Close()

	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, &codexProtocol{})
	deliveries := 0
	err = d.scan("stderr", f, func([]byte) {
		deliveries++
	})
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("error must wrap bufio.ErrTooLong, got: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "read agent stream: stderr line reached 33554433 bytes (limit 33554432)") {
		t.Fatalf("unexpected stderr read error: %v", err)
	}
	if deliveries != 0 {
		t.Fatalf("oversized line delivered %d times", deliveries)
	}
}

func TestPiDirectOutputOverflow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "pi"}}, piProtocol{})
	d.turn = &driverTurn{done: make(chan struct{})}
	defer d.Close()

	const diagnostic = "ordinary stderr diagnostic"
	const payloadMarker = "secret-payload-marker"
	// Wait for the trace hook to acknowledge stderr before overflowing stdout.
	cmd := exec.Command("sh", "-c", `
		read -r request || exit 1
		printf '%s\n' '{"id":"1","type":"response","success":true,"data":{"sessionId":"session"}}'
		printf '%s\n' "$1" >&2
		read -r ack || exit 1
		printf '%s' "$2"
		head -c "$((33554433 - ${#2}))" /dev/zero
	`, "pi-overflow-fixture", diagnostic, payloadMarker)
	sysproc.SetProcessGroup(cmd)
	if err := d.launch(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	sawStderr := false
	_, err := waitSingleTurn(ctx, d, Hooks{Trace: func(entry runlog.Entry) error {
		if entry.Type == "stderr" && entry.Action == diagnostic {
			sawStderr = true
			_, err := d.input.WriteString("continue\n")
			return err
		}
		return nil
	}}, false)
	if !sawStderr {
		t.Fatal("ordinary stderr was not observed before overflow")
	}
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("direct terminal cause must wrap bufio.ErrTooLong, got %v", err)
	}
	message := err.Error()
	if !strings.Contains(message, "read agent stream: stdout line reached 33554433 bytes (limit 33554432)") ||
		strings.Contains(message, payloadMarker) || strings.ContainsAny(message, "\r\n") || len(message) > 160 {
		t.Fatalf("unexpected direct terminal cause: %q", message)
	}
}

func TestACPTextAccumulationLimit(t *testing.T) {
	const limit = 1 << 20
	const prefix = `{"method":"session/update","params":{"sessionId":"acp-session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`
	const suffix = `"}}}}`
	payload := strings.Repeat("x", limit-1)
	state := parseState{backend: "acp"}
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "acp"}}, &acpProtocol{})
	d.session = "acp-session"
	turn := &driverTurn{}
	d.turn = turn
	for _, part := range []string{payload, "y", "z"} {
		line := []byte(prefix + part + suffix)
		var event cliEvent
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		err := state.consume(event, Hooks{})
		if part == "z" {
			if err == nil || err.Error() != "agent result exceeds size limit" {
				t.Fatalf("ACP adapter overflow error = %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		d.onLine(line)
	}
	want := payload + "y"
	if got := state.acpText.String(); got != want {
		t.Errorf("ACP adapter accumulated %d bytes, want the original %d bytes", len(got), len(want))
	}
	if got := turn.chunks.String(); got != want {
		t.Errorf("ACP driver accumulated %d bytes, want the original %d bytes", len(got), len(want))
	}
}

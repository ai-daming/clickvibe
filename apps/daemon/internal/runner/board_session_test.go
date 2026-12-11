package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

func TestBoardEnvPrependsCommandDirAndKeepsRolePath(t *testing.T) {
	dir := t.TempDir()
	board := &BoardSession{
		Command: filepath.Join(dir, "cv-board"),
		Env: map[string]string{
			"CLICKVIBE_BOARD_ENDPOINT": "http://127.0.0.1:9",
			"CLICKVIBE_BOARD_TOKEN":    " board-secret ",
			"CLICKVIBE_OTHER":          "must-not-pass",
			"GH_TOKEN":                 "must-not-pass-either",
		},
	}
	req := AgentRequest{Role: config.Role{Backend: "codex"}, board: board}
	env, err := (CLI{}).childEnv(req)
	if err != nil {
		t.Fatal(err)
	}
	var path, endpoint, token string
	others := 0
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH":
			if path == "" {
				path = value
			}
		case "CLICKVIBE_BOARD_ENDPOINT":
			endpoint = value
		case "CLICKVIBE_BOARD_TOKEN":
			token = value
		case "CLICKVIBE_OTHER", "GH_TOKEN":
			others++
		}
	}
	if endpoint != "http://127.0.0.1:9" {
		t.Fatalf("board endpoint missing or altered: %q", endpoint)
	}
	if token != "board-secret" {
		t.Fatalf("board token missing or altered: %q", token)
	}
	if others != 0 {
		t.Fatalf("non-allowed board env leaked into child env (%d entries)", others)
	}
	sep := string(os.PathListSeparator)
	if !strings.HasPrefix(path, dir+sep) {
		t.Fatalf("board dir not prepended to PATH: %q", path)
	}
	if inherited := os.Getenv("PATH"); inherited != "" && !strings.Contains(path, sep+inherited) {
		t.Fatalf("inherited role PATH lost: %q", path)
	}
}

func TestBoardEnvNilBoardIsNoop(t *testing.T) {
	env, err := (CLI{}).childEnv(AgentRequest{Role: config.Role{Backend: "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range env {
		if strings.Contains(entry, "CLICKVIBE_BOARD_") {
			t.Fatalf("board env present without a board session: %q", entry)
		}
	}
}

func TestAcquireBoardSessionFailOpen(t *testing.T) {
	base := SessionConfig{managed: managedPaths{tempDir: t.TempDir()}, BoardIdentity: BoardIdentity{TaskID: "issue-7", Role: "lead", ActorID: "a1"}}
	var gotCtx context.Context
	var gotDir, gotTask, gotRole, gotActor string
	var gotRun int64
	cli := CLI{BoardSession: func(ctx context.Context, dir string, id BoardIdentity) (BoardSession, error) {
		gotCtx, gotDir, gotTask, gotRole, gotActor, gotRun = ctx, dir, id.TaskID, id.Role, id.ActorID, id.RunID
		return BoardSession{Command: "/opt/cv-board/bin/cv-board", Close: func() {}}, nil
	}}
	board := acquireBoardSession(context.Background(), cli, base)
	if board == nil || board.Command != "/opt/cv-board/bin/cv-board" {
		t.Fatalf("expected board session, got %+v", board)
	}
	if gotDir != base.managed.tempDir || gotTask != "issue-7" || gotRole != "lead" || gotActor != "a1" || gotRun != 0 {
		t.Fatalf("identity not forwarded: dir=%s task=%s role=%s actor=%s run=%d", gotDir, gotTask, gotRole, gotActor, gotRun)
	}
	if gotCtx == nil {
		t.Fatal("context not forwarded")
	}
	// Callback errors disable the board without failing.
	fail := CLI{BoardSession: func(context.Context, string, BoardIdentity) (BoardSession, error) {
		return BoardSession{}, errors.New("board service down")
	}}
	if board := acquireBoardSession(context.Background(), fail, base); board != nil {
		t.Fatalf("expected fail-open on callback error, got %+v", board)
	}
	// Missing callback, identity or managed temp dir disables without calling.
	absent := CLI{BoardSession: func(context.Context, string, BoardIdentity) (BoardSession, error) {
		t.Fatal("callback must not run without identity or temp dir")
		return BoardSession{}, nil
	}}
	if acquireBoardSession(context.Background(), absent, SessionConfig{managed: base.managed}) != nil {
		t.Fatal("identity-less config must not acquire")
	}
	if acquireBoardSession(context.Background(), absent, SessionConfig{BoardIdentity: base.BoardIdentity}) != nil {
		t.Fatal("callback-less config must not acquire")
	}
}

type boardProbeProtocol struct {
	prompts []string
}

func (p *boardProbeProtocol) init(context.Context, *stdioDriver) error { return nil }
func (p *boardProbeProtocol) prompt(_ context.Context, _ *stdioDriver, _ *driverTurn, content string) error {
	p.prompts = append(p.prompts, content)
	return nil
}
func (p *boardProbeProtocol) steer(_ context.Context, d *stdioDriver, turn *driverTurn, content string, _ SendMode) error {
	return d.prompt(context.Background(), content)
}
func (p *boardProbeProtocol) abort(context.Context, *stdioDriver, *driverTurn) error          { return nil }
func (p *boardProbeProtocol) consume(*stdioDriver, *driverTurn, driverFrame, json.RawMessage) {}

func TestBoardHintAppendedOnlyToFirstPrompt(t *testing.T) {
	proto := &boardProbeProtocol{}
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, proto)
	d.mu.Lock()
	d.boardActive = true
	d.mu.Unlock()
	if err := d.prompt(context.Background(), "first prompt"); err != nil {
		t.Fatal(err)
	}
	if err := d.prompt(context.Background(), "second prompt"); err != nil {
		t.Fatal(err)
	}
	if len(proto.prompts) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(proto.prompts))
	}
	if !strings.HasSuffix(proto.prompts[0], boardHintLine) {
		t.Fatalf("first prompt missing board hint: %q", proto.prompts[0])
	}
	if strings.Contains(proto.prompts[1], "cv-board read --help") {
		t.Fatalf("board hint leaked into second prompt: %q", proto.prompts[1])
	}
}

func TestBoardHintRetriedAfterFailedDispatch(t *testing.T) {
	proto := &failingThenOKProtocol{}
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, proto)
	d.mu.Lock()
	d.boardActive = true
	d.mu.Unlock()
	if err := d.prompt(context.Background(), "attempt"); err == nil {
		t.Fatal("expected first dispatch to fail")
	}
	if err := d.prompt(context.Background(), "attempt"); err != nil {
		t.Fatal(err)
	}
	if len(proto.prompts) != 2 || !strings.HasSuffix(proto.prompts[1], boardHintLine) {
		t.Fatalf("hint not retried on the next prompt: %+v", proto.prompts)
	}
}

type failingThenOKProtocol struct {
	prompts []string
	calls   int
}

func (p *failingThenOKProtocol) init(context.Context, *stdioDriver) error { return nil }
func (p *failingThenOKProtocol) prompt(_ context.Context, _ *stdioDriver, _ *driverTurn, content string) error {
	p.calls++
	p.prompts = append(p.prompts, content)
	if p.calls == 1 {
		return errors.New("dispatch failed")
	}
	return nil
}
func (p *failingThenOKProtocol) steer(_ context.Context, d *stdioDriver, turn *driverTurn, content string, _ SendMode) error {
	return d.prompt(context.Background(), content)
}
func (p *failingThenOKProtocol) abort(context.Context, *stdioDriver, *driverTurn) error          { return nil }
func (p *failingThenOKProtocol) consume(*stdioDriver, *driverTurn, driverFrame, json.RawMessage) {}

func TestBoardCloseIdempotentAcrossTerminalPaths(t *testing.T) {
	closes := 0
	newDriver := func() *stdioDriver {
		d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, &boardProbeProtocol{})
		d.installBoardCleanup(func() { closes++ })
		return d
	}
	t.Run("CloseTwice", func(t *testing.T) {
		d := newDriver()
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if closes != 1 {
			t.Fatalf("board closed %d times, want 1", closes)
		}
	})
	t.Run("Detach", func(t *testing.T) {
		d := newDriver()
		d.transport = &detachedTransport{}
		if err := d.Detach(); err != nil {
			t.Fatal(err)
		}
		if closes != 2 {
			t.Fatalf("Detach did not close board (closes=%d)", closes)
		}
	})
	t.Run("FinalizeDetached", func(t *testing.T) {
		d := newDriver()
		d.finalizeDetached(shim.Exit{}, nil)
		if closes != 3 {
			t.Fatalf("finalizeDetached did not close board (closes=%d)", closes)
		}
	})
}

func TestBoardInstallAfterCloseRunsCleanupAndFailsActivation(t *testing.T) {
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, &boardProbeProtocol{})
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	ran := false
	if d.installBoardCleanup(func() { ran = true }) {
		t.Fatal("late install after close must fail activation")
	}
	if !ran {
		t.Fatal("late cleanup registration must run immediately")
	}
	if !d.boardClosed || d.boardCleanup != nil {
		t.Fatalf("close state not consistent: closed=%v cleanup=%v", d.boardClosed, d.boardCleanup != nil)
	}
}

func TestBoardCloseOnStartFailureDirect(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 4711)
	closes := 0
	cli := CLI{
		StateDir: w.StateDir,
		BoardSession: func(_ context.Context, dir string, id BoardIdentity) (BoardSession, error) {
			if dir == "" || id.TaskID == "" {
				t.Fatalf("board called without managed dir/identity: %q %+v", dir, id)
			}
			return BoardSession{Command: "/opt/cv-board/bin/cv-board", Env: map[string]string{
				"CLICKVIBE_BOARD_TOKEN": "tok-123",
			}, Close: func() { closes++ }}, nil
		},
	}
	d := newStdioDriver(cli, SessionConfig{
		Role: config.Role{Backend: "definitely-missing-backend"}, WorkDir: lead.Dir,
		BoardIdentity: BoardIdentity{TaskID: "issue-4711", Role: "lead", ActorID: "lead"},
	}, nil)
	if err := d.Start(context.Background(), d.config); err == nil {
		t.Fatal("expected Start to fail launching the missing backend")
	}
	d.Close()
	if closes != 1 {
		t.Fatalf("board closed %d times after failed Start, want 1", closes)
	}
	if len(d.secrets) != 1 || d.secrets[0] != "tok-123" {
		t.Fatalf("board token not redacted: %v", d.secrets)
	}
}

// TestBoardStuckCallbackCannotBlockStartOrHint is the PR #449 regression:
// an intentionally stuck board callback must not delay Start beyond the
// parent deadline, must inject no board hint into the next prompt, and
// must release the late handle exactly once once it finally returns.
func TestBoardStuckCallbackCannotBlockStartOrHint(t *testing.T) {
	ws := newManagedWorktrees(t)
	work := mustPrepare(t, ws, 449)
	bin := t.TempDir()
	promptLog := filepath.Join(t.TempDir(), "prompts.log")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, bin, "pi", `#!/bin/sh
while IFS= read -r line; do
    case "$line" in
    *'"type":"get_state"'*) printf '%s\n' '{"id":"1","success":true,"data":{"sessionId":"pr449-stuck"}}' ;;
    *'"type":"prompt"'*) printf '%s\n' "$line" >> "$CV_PROMPT_LOG"
        printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}' '{"id":"2","success":true,"data":{"disposition":"handled"}}' ;;
    esac
done
`)
	unblock := make(chan struct{})
	releaseCallback := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(releaseCallback)
	lateClosed := make(chan struct{}, 2)
	cli := CLI{StateDir: ws.StateDir, BoardSession: func(context.Context, string, BoardIdentity) (BoardSession, error) {
		// Stuck service: ignores the local cancellation entirely, but a
		// bounded timer releases it so a regression cannot wedge the test.
		select {
		case <-unblock:
		case <-time.After(3 * time.Second):
		}
		return BoardSession{Command: "/opt/cv-board/bin/cv-board", Close: func() { lateClosed <- struct{}{} }}, nil
	}}
	cfg := SessionConfig{
		Role: config.Role{Backend: "pi"}, WorkDir: work.Dir, SessionDir: t.TempDir(),
		Env:           map[string]string{"CV_PROMPT_LOG": promptLog},
		BoardIdentity: BoardIdentity{TaskID: "t-449", Role: "lead", ActorID: "t-449:lead"},
	}
	d := newStdioDriver(cli, cfg, nil)
	t.Cleanup(func() { _ = d.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatalf("stuck board callback made healthy startup fail: %v", err)
	}
	if err := d.Send(t.Context(), "SETTLE pr449", SendSteer); err != nil {
		t.Fatalf("send: %v", err)
	}
	prompts, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(prompts), "cv-board read --help") {
		t.Fatalf("board hint present without a timely board: %s", prompts)
	}
	releaseCallback()
	select {
	case <-lateClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("late board handle was never released")
	}
	select {
	case <-lateClosed:
		t.Fatal("late board handle released more than once")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestBoardEnabledToDisabledSamePIDDetachAttach is the PR #449 handoff
// regression: detach from an enabled owner invokes the board cleanup,
// and a disabled owner can send the next turn to the same Agent PID
// without adding a fresh hint.
func TestBoardEnabledToDisabledSamePIDDetachAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 14*time.Second)
	defer cancel()
	ws := newManagedWorktrees(t)
	work := mustPrepare(t, ws, 449)
	bin := t.TempDir()
	capture := filepath.Join(t.TempDir(), "capture")
	runtime := t.TempDir()
	shimtest.RegisterRuntime(t, runtime)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, bin, "pi", `#!/bin/sh
while IFS= read -r line; do
    case "$line" in
        *'"type":"get_state"'*) kind=get_state ;;
        *'"type":"prompt"'*) kind=prompt ;;
        *) continue ;;
    esac
    id=$(printf '%s\n' "$line" | sed -nE 's/.*"id":"([0-9]+)".*/\1/p')
    case "$kind" in
        get_state) printf '{"id":"%s","success":true,"data":{"sessionId":"pr449-handoff"}}\n' "$id" ;;
        prompt)
            printf '%s\n' "$line" >> "$CV_CAPTURE"
            printf '{"id":"%s","success":true,"data":{"disposition":"handled"}}\n' "$id"
            ;;
    esac
done
`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var releases atomic.Int32
	onCLI := CLI{StateDir: ws.StateDir, BoardSession: func(_ context.Context, dir string, _ BoardIdentity) (BoardSession, error) {
		return BoardSession{
			Command: filepath.Join(dir, "cv-board"),
			Env:     map[string]string{boardTokenEnv: "test-only-fixture", boardEndpointEnv: dir},
			Close:   func() { releases.Add(1) },
		}, nil
	}}
	cfg := SessionConfig{
		Role: config.Role{Backend: "pi"}, WorkDir: work.Dir, SessionDir: t.TempDir(),
		Env:           map[string]string{"CV_CAPTURE": capture},
		BoardIdentity: BoardIdentity{TaskID: "t-449", Role: "lead", ActorID: "t-449:lead"},
	}
	first := NewDetachedSessions(onCLI, runtime, binary).New(ShimIdentity{TaskID: "t-449", Role: "lead", ActorID: "t-449:lead", RunID: "1"}).(*stdioDriver)
	t.Cleanup(func() { _ = first.Close() })
	if err := first.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	first.SetTurnAnchor("1")
	if err := first.Send(ctx, "before disable", SendSteer); err != nil {
		t.Fatal(err)
	}
	pid, _ := first.ProcessInfo()
	if pid <= 0 {
		t.Fatalf("expected a live process, got PID=%d", pid)
	}
	if err := first.Detach(); err != nil {
		t.Fatal(err)
	}
	if releases.Load() != 1 {
		t.Fatalf("detach did not invoke board cleanup, releases=%d", releases.Load())
	}

	// This is the restarted owner's disabled configuration. The same shim is adopted.
	off := NewDetachedSessions(CLI{StateDir: ws.StateDir}, runtime, binary)
	attached, err := off.Attach(ctx, cfg, first.transport.meta, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attached.Close() })
	afterPID, _ := attached.ProcessInfo()
	if afterPID != pid {
		t.Fatalf("adopted PID=%d, want %d", afterPID, pid)
	}
	attached.SetTurnAnchor("2")
	if err := attached.Send(ctx, "after disable", SendSteer); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "cv-board read --help") {
		t.Fatalf("expected one previously delivered hint in two captured prompts: %s", data)
	}
	if strings.Contains(lines[1], "cv-board read --help") {
		t.Fatal("disabled owner unexpectedly injected a fresh hint")
	}
}

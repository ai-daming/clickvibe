package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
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

package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// TestMain turns the test binary into the two helper processes the M5
// slice needs: the detached shim itself (argv "shim", config on fd 3,
// exactly like production Launch) and a minimal mock duplex agent CLI
// (gated by CV_MOCK_AGENT, which survives childEnv because it is not
// CLICKVIBE_-prefixed).
func TestMain(m *testing.M) {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "shim" {
		dir := ""
		report := false
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--dir":
				if i+1 < len(args) {
					dir = args[i+1]
				}
			case "--report-startup":
				report = true
			}
		}
		// fd 3 carries the launch config, fd 4 the startup-error report
		// (shim launchPipeFD/startErrPipeFD, mirrored from the root cmd).
		input := os.NewFile(3, "shim-launch")
		var err error
		if report {
			err = shim.ServeWithReporter(dir, input, os.NewFile(4, "shim-start-error"))
		} else {
			err = shim.Serve(dir, input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "shim:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("CV_MOCK_AGENT") == "claude" {
		runMockClaudeAgent(os.Stdout, os.Stdin)
		os.Exit(0)
	}
	if os.Getenv("CV_MOCK_AGENT") != "" {
		runMockAgent(os.Stdout, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runMockAgent is a minimal pi-compatible duplex CLI: it answers the
// rpc commands the driver sends and journals every received stdin line
// to mock-agent.log in its working directory so tests can assert that
// detach/re-attach never duplicates or resends commands.
func runMockAgent(out, in *os.File) {
	w := bufio.NewWriter(out)
	writeLine := func(v map[string]any) {
		line, _ := json.Marshal(v)
		w.Write(append(line, '\n'))
		w.Flush()
	}
	logf, err := os.OpenFile("mock-agent.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	logging := err == nil
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		line := scan.Bytes()
		if logging {
			logf.Write(append(append([]byte{}, line...), '\n'))
		}
		var req struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(line, &req) != nil || req.ID == "" {
			continue
		}
		switch req.Type {
		case "get_state":
			writeLine(map[string]any{"id": req.ID, "type": "state", "success": true,
				"data": map[string]any{"sessionId": "sess-mock"}})
		case "prompt":
			writeLine(map[string]any{"type": "tool_execution_start", "toolName": "Bash",
				"args": map[string]string{"command": "echo hi"}})
			switch {
			case strings.Contains(req.Message, "SETTLE"):
				writeLine(map[string]any{"id": req.ID, "type": "prompt_result", "success": true,
					"data": map[string]string{"disposition": "handled"}})
				writeLine(map[string]any{"type": "agent_settled"})
			case strings.Contains(req.Message, "STDERR-EXIT"):
				fmt.Fprintln(os.Stderr, `401 authentication failed {"token":"fixture-stderr-secret"}`)
				os.Exit(3)
			case strings.Contains(req.Message, "EXIT"):
				writeLine(map[string]any{"id": req.ID, "type": "prompt_result", "success": true,
					"data": map[string]string{"disposition": "queued"}})
				os.Exit(3)
			case strings.Contains(req.Message, "DIE-LATER"):
				writeLine(map[string]any{"id": req.ID, "type": "prompt_result", "success": true,
					"data": map[string]string{"disposition": "queued"}})
				go func() {
					time.Sleep(300 * time.Millisecond)
					os.Exit(7)
				}()
			default:
				writeLine(map[string]any{"id": req.ID, "type": "prompt_result", "success": true,
					"data": map[string]string{"disposition": "queued"}})
			}
		case "abort":
			writeLine(map[string]any{"id": req.ID, "type": "result", "success": true})
			if os.Getenv("CV_MOCK_PI_ABORT_SETTLES") == "1" {
				writeLine(map[string]any{"type": "agent_settled", "aborted": true})
			}
		default: // steer, follow_up, clear_queue, ...
			writeLine(map[string]any{"id": req.ID, "type": "result", "success": true})
		}
	}
	// Keep serving (duplex sessions idle between turns); only an EXIT
	// prompt or a closed stdin terminates the mock.
	for {
		time.Sleep(time.Hour)
	}
}

// runMockClaudeAgent is a minimal native Claude Code CLI for the joined
// #516 regression tests: it answers the control requests the claude
// protocol sends, then terminates each prompt turn with one native
// stream-json result frame chosen from CV_MOCK_CLAUDE_SCRIPT. The script
// steps are consumed in order across processes through the shared
// CV_MOCK_CLAUDE_JOURNAL file, so the first reviewer turn can fail with
// the provider rate-limit envelope and a fresh admitted turn deliver the
// structured verdict. Every received stdin line is journaled beside the
// mock session so tests can assert exactly one prompt per review turn.
func runMockClaudeAgent(out, in *os.File) {
	// The native CLI echoes the session identity the client requested;
	// adopt it from the first inbound frame that carries one.
	session := ""
	replySession := func() string { return session }
	w := bufio.NewWriter(out)
	writeLine := func(v map[string]any) {
		line, _ := json.Marshal(v)
		w.Write(append(line, '\n'))
		w.Flush()
	}
	journal := os.Getenv("CV_MOCK_CLAUDE_JOURNAL")
	if journal != "" {
		if dir := filepath.Dir(journal); dir != "" {
			_ = os.MkdirAll(dir, 0o700)
		}
	}
	scriptStep := func() int {
		if journal == "" {
			return 0
		}
		data, err := os.ReadFile(journal)
		if err != nil {
			return 0
		}
		steps := 0
		for _, l := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(l) != "" {
				steps++
			}
		}
		return steps
	}
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		line := scan.Bytes()
		var req struct {
			RequestID string `json:"request_id"`
			Type      string `json:"type"`
			UUID      string `json:"uuid"`
			SessionID string `json:"session_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		if req.SessionID != "" && session == "" {
			session = req.SessionID
		}
		switch req.Type {
		case "control_request":
			// The native CLI nests the request id inside the response
			// object; the driver correlates on response.request_id.
			writeLine(map[string]any{"type": "control_response",
				"response": map[string]any{"subtype": "success",
					"request_id": req.RequestID, "result": map[string]any{}}})
		case "user":
			// Journal only reviewer prompts: the step counter across the
			// fresh child processes is the number of prompts already served.
			step := scriptStep()
			if journal != "" {
				if f, err := os.OpenFile(journal, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
					f.Write(append(append([]byte{}, line...), '\n'))
					f.Close()
				}
			}
			behavior := "verdict"
			if script := strings.Split(os.Getenv("CV_MOCK_CLAUDE_SCRIPT"), ","); step < len(script) && script[step] != "" {
				behavior = script[step]
			}
			frame := map[string]any{"type": "result", "session_id": replySession(), "user_message_uuid": req.UUID}
			switch behavior {
			case "limit1302":
				frame["is_error"] = true
				frame["result"] = "Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]"
			case "limit1308":
				frame["is_error"] = true
				frame["result"] = "Request rejected (429) · [1308][您的账户已达到 5 小时的使用上限，将于 18:00 重置]"
			case "verdict1302text":
				// A successful review report that merely quotes the rejected
				// envelope: the verdict must be applied, never re-queued.
				frame["is_error"] = false
				frame["result"] = "The provider answered a previous probe with Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]; unrelated evidence."
				frame["structured_output"] = verdictJSONObject(nil)
			default: // verdict
				frame["is_error"] = false
				frame["result"] = "Review complete; the structured verdict carries the decision."
				frame["structured_output"] = verdictJSONObject(nil)
				frame["usage"] = map[string]any{"input_tokens": 2, "output_tokens": 1}
			}
			writeLine(frame)
		}
	}
	// Keep serving (duplex sessions idle between turns); only SIGTERM from
	// a verified driver close ends the mock.
	for {
		time.Sleep(time.Hour)
	}
}

// verdictJSONObject decodes the shared approval verdict fixture into the
// native structured_output object. A nil decoder failure is impossible for
// the constant fixture; a non-nil t reports it.
func verdictJSONObject(t *testing.T) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal([]byte(approveVerdictText()), &obj); err != nil {
		if t != nil {
			t.Fatalf("verdict fixture: %v", err)
		}
		return map[string]any{}
	}
	return obj
}

func mockSessionConfig(t *testing.T) SessionConfig {
	t.Helper()
	t.Setenv("CV_MOCK_AGENT", "pi")
	return SessionConfig{
		Role:       config.Role{Backend: "pi"},
		WorkDir:    t.TempDir(),
		SessionDir: t.TempDir(),
	}
}

func mockLog(t *testing.T, cfg SessionConfig) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfg.WorkDir, "mock-agent.log"))
	if err != nil {
		t.Fatalf("read mock agent log: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func countLogLine(t *testing.T, cfg SessionConfig, needle string) int {
	t.Helper()
	n := 0
	for _, l := range mockLog(t, cfg) {
		if strings.Contains(l, needle) {
			n++
		}
	}
	return n
}

type eventCollector struct {
	d      *stdioDriver
	mu     sync.Mutex
	events []SessionEvent
}

func collectEvents(d *stdioDriver) *eventCollector {
	c := &eventCollector{d: d}
	go func() {
		for ev := range d.events {
			c.mu.Lock()
			c.events = append(c.events, ev)
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *eventCollector) waitFor(t *testing.T, kind string, timeout time.Duration) SessionEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, ev := range c.events {
			if ev.Kind == kind {
				c.mu.Unlock()
				return ev
			}
		}
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s event; got %v", kind, c.all())
	return SessionEvent{}
}

func (c *eventCollector) all() []SessionEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]SessionEvent{}, c.events...)
}

func newDetachedDriver(t *testing.T, cfg SessionConfig) (*DetachedSessions, *stdioDriver) {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	ds := NewDetachedSessions(CLI{}, runtimeDir, testBin)
	drv := ds.New(ShimIdentity{TaskID: "task-1", ActorID: "actor-1", RunID: "run-1"}).(*stdioDriver)
	drv.transport.childPath = testBin
	drv.transport.childArgs = []string{} // the mock agent needs no CLI args
	// A send refused right after the start reports only a closed session.
	// A failed test therefore leaves the recorded exit cause and the
	// subscription failure behind in its log.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("fixture session after the failed test: %s", sessionEndState(drv))
		}
		_ = drv.Close()
	})
	if err := drv.Start(context.Background(), cfg); err != nil {
		t.Fatalf("start detached session: %v", err)
	}
	if drv.SessionID() != "sess-mock" {
		t.Fatalf("session id = %q, want sess-mock", drv.SessionID())
	}
	return ds, drv
}

// sessionEndState names what ended a fixture session: whether the frame
// pump finalized it or a detach released it, the exit cause it recorded,
// the journal subscription failure when that is what ended the pump, and
// whether the shim and the child are still there. A send refused after an
// early end says only that the session is closed. Both texts take the
// bounded, single-line, redacted form of a product diagnostic.
func sessionEndState(drv *stdioDriver) string {
	drv.mu.Lock()
	terminal, cause, subErr := drv.terminal, drv.terminalCause, drv.subErr
	drv.mu.Unlock()
	meta, _ := drv.detachedMeta()
	return fmt.Sprintf("terminal=%t detached=%t exit cause=%s subscription error=%s child alive=%t shim alive=%t",
		terminal, drv.detachedFlag.Load(), endStateCause(cause), endStateCause(subErr),
		childAlive(meta), shimAlive(meta))
}

// endStateCause renders a recorded cause the way a product diagnostic
// reports one.
func endStateCause(err error) string {
	if err == nil {
		return "<nil>"
	}
	return github.SummarizeCause(err.Error())
}

func childAlive(meta shim.Meta) bool {
	matches, err := sysproc.ProcessMatches(context.Background(), meta.ChildPID, meta.ChildStartTime)
	return err == nil && matches
}

func shimAlive(meta shim.Meta) bool {
	matches, err := sysproc.ProcessMatches(context.Background(), meta.ShimPID, meta.ShimStartTime)
	return err == nil && matches
}

func waitForChildExit(t *testing.T, meta shim.Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
		if err != nil {
			t.Fatalf("check fixture child %d: %v", meta.ChildPID, err)
		}
		if !live {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("fixture child %d still live: %v", meta.ChildPID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestDetachedFixtureCleanup(t *testing.T) {
	for _, name := range []string{"live", "exited_unacked"} {
		t.Run(name, func(t *testing.T) {
			var meta shim.Meta
			if !t.Run("detach", func(t *testing.T) {
				_, drv := newDetachedDriver(t, mockSessionConfig(t))
				var ok bool
				meta, ok = drv.detachedMeta()
				if !ok {
					t.Fatal("missing fixture shim metadata")
				}
				if name == "exited_unacked" {
					if err := drv.Send(t.Context(), "DIE-LATER", SendSteer); err != nil {
						t.Fatal(err)
					}
				}
				if err := drv.Detach(); err != nil {
					t.Fatal(err)
				}
				if name == "exited_unacked" {
					waitForChildExit(t, meta)
				} else if !childAlive(meta) {
					t.Fatal("fixture child exited before teardown")
				}
				live, err := sysproc.ProcessMatches(t.Context(), meta.ShimPID, meta.ShimStartTime)
				if err != nil || !live {
					t.Fatalf("expected unacknowledged shim before teardown: live=%t, err=%v", live, err)
				}
			}) {
				return
			}
			for _, target := range []struct {
				pid    int
				marker string
			}{{meta.ChildPID, meta.ChildStartTime}, {meta.ShimPID, meta.ShimStartTime}} {
				live, err := sysproc.ProcessMatches(t.Context(), target.pid, target.marker)
				if err != nil || live {
					t.Errorf("fixture process %d after teardown: live=%t, err=%v", target.pid, live, err)
				}
			}
		})
	}
}

// TestDetachedLiveActiveAttach covers the hot path of hot-upgrade.md
// §6.2 branch A: the original daemon read some bytes of an active
// turn, detaches without signalling, and the new daemon rewinds the
// turn from its TurnAnchor and continues Send/Steer.
func TestDetachedLiveActiveAttach(t *testing.T) {
	cfg := mockSessionConfig(t)
	ds, drv := newDetachedDriver(t, cfg)
	events := collectEvents(drv)

	drv.SetTurnAnchor("turn-1")
	if err := drv.Send(context.Background(), "hold", SendSteer); err != nil {
		t.Fatalf("send prompt: %v", err)
	}
	events.waitFor(t, SessionTurnStarted, 5*time.Second)
	events.waitFor(t, SessionActivity, 5*time.Second)

	meta, ok := drv.detachedMeta()
	if !ok {
		t.Fatal("no detached meta after start")
	}
	if !childAlive(meta) {
		t.Fatal("child should be alive before detach")
	}
	if err := drv.Detach(); err != nil {
		t.Fatalf("detach: %v", err)
	}
	// Give any erroneous signal path time to show up.
	time.Sleep(200 * time.Millisecond)
	if !childAlive(meta) {
		t.Fatal("detach must never signal the child")
	}
	if got := countLogLine(t, cfg, `"type":"prompt"`); got != 1 {
		t.Fatalf("prompt writes after detach = %d, want 1 (no resend)", got)
	}

	attachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	attachCfg := cfg
	attachCfg.SessionID = drv.SessionID()
	att, err := ds.Attach(attachCtx, attachCfg, meta, "turn-1")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	attDrv := att.(*stdioDriver)
	defer attDrv.Close()
	if attDrv.SessionID() != "sess-mock" {
		t.Fatalf("attached session id = %q", attDrv.SessionID())
	}
	// The replayed turn start carries the originating journal seq so
	// the database can dedup events already delivered before detach.
	replayed := collectEvents(attDrv).waitFor(t, SessionTurnStarted, 5*time.Second)
	if replayed.SourceSeq == 0 {
		t.Fatal("replayed event must carry SourceSeq for dedup")
	}
	if countLogLine(t, cfg, `"type":"prompt"`) != 1 {
		t.Fatal("attach replayed past protocol commands onto the child stdin")
	}
	if err := att.Send(context.Background(), "steer-me", SendSteer); err != nil {
		t.Fatalf("steer after attach: %v", err)
	}
	if got := countLogLine(t, cfg, `"type":"steer"`); got != 1 {
		t.Fatalf("steer writes = %d, want 1", got)
	}
	if got := countLogLine(t, cfg, `"type":"get_state"`); got != 1 {
		t.Fatalf("initialization writes = %d, want 1 (attach must not re-initialize)", got)
	}
	if !childAlive(meta) {
		t.Fatal("child must survive re-attach")
	}
}

// TestDetachedIdleAttachAndSend covers the idle branch: after the turn
// finished, the new daemon adopts the session without any prompt
// replay and can immediately open the next turn.
func TestDetachedIdleAttachAndSend(t *testing.T) {
	cfg := mockSessionConfig(t)
	ds, drv := newDetachedDriver(t, cfg)
	events := collectEvents(drv)

	drv.SetTurnAnchor("turn-idle")
	if err := drv.Send(context.Background(), "SETTLE one", SendSteer); err != nil {
		t.Fatalf("send: %v", err)
	}
	events.waitFor(t, SessionTurnFinished, 5*time.Second)

	meta, _ := drv.detachedMeta()
	if err := drv.Detach(); err != nil {
		t.Fatalf("detach: %v", err)
	}

	attachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	attachCfg := cfg
	attachCfg.SessionID = drv.SessionID()
	att, err := ds.Attach(attachCtx, attachCfg, meta, "")
	if err != nil {
		t.Fatalf("idle attach: %v", err)
	}
	attDrv := att.(*stdioDriver)
	defer attDrv.Close()
	// One collector for the whole attached session: competing collectors
	// would steal events from the shared Events channel. Reuse the
	// existing variable — the pre-detach collector no longer matters.
	events = collectEvents(attDrv)
	// Idle attach replays the journal from seq 1 for internal state
	// only: no historical turn events may be emitted. The finished
	// historical turn stays in the past; only the next turn emerges.
	if kinds := eventKinds(attDrv); contains(kinds, SessionTurnStarted) || contains(kinds, SessionTurnFinished) || contains(kinds, SessionActivity) {
		t.Fatalf("idle attach emitted historical turn events: %v", kinds)
	}
	if countLogLine(t, cfg, `"type":"prompt"`) != 1 {
		t.Fatal("idle attach duplicated the historical prompt")
	}
	if err := att.Send(context.Background(), "SETTLE two", SendSteer); err != nil {
		t.Fatalf("send after idle attach: %v", err)
	}
	started := events.waitFor(t, SessionTurnStarted, 5*time.Second)
	_ = started
	events.waitFor(t, SessionTurnFinished, 5*time.Second)
	startedCount, finishedCount := 0, 0
	for _, ev := range events.all() {
		switch ev.Kind {
		case SessionTurnStarted:
			startedCount++
		case SessionTurnFinished:
			finishedCount++
		}
	}
	if startedCount != 1 || finishedCount != 1 {
		t.Fatalf("turn events after idle attach = started %d finished %d, want only the new turn", startedCount, finishedCount)
	}
	if got := countLogLine(t, cfg, `"type":"prompt"`); got != 2 {
		t.Fatalf("prompt writes = %d, want 2", got)
	}
}

func countKind(kinds []string, want string) int {
	n := 0
	for _, k := range kinds {
		if k == want {
			n++
		}
	}
	return n
}

// TestDetachedExitDuringDowntime covers the branch where the child
// exits while no daemon owns it: the new daemon replays the journal
// and synthesizes the terminal events exactly once.
func TestDetachedExitDuringDowntime(t *testing.T) {
	cfg := mockSessionConfig(t)
	ds, drv := newDetachedDriver(t, cfg)

	drv.SetTurnAnchor("turn-exit")
	if err := drv.Send(context.Background(), "DIE-LATER", SendSteer); err != nil {
		t.Fatalf("send: %v", err)
	}
	meta, _ := drv.detachedMeta()
	if err := drv.Detach(); err != nil {
		t.Fatalf("detach: %v", err)
	}
	waitForChildExit(t, meta)

	attachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	attachCfg := cfg
	attachCfg.SessionID = drv.SessionID()
	att, err := ds.Attach(attachCtx, attachCfg, meta, "turn-exit")
	if err != nil {
		t.Fatalf("attach after downtime exit: %v", err)
	}
	attDrv := att.(*stdioDriver)
	defer attDrv.Close()
	events := collectEvents(attDrv)
	fin := events.waitFor(t, SessionTurnFinished, 10*time.Second)
	if fin.Err == nil {
		t.Fatal("unfinished turn must synthesize a terminal error on exit")
	}
	exited := events.waitFor(t, SessionExited, 10*time.Second)
	if exited.Err == nil || !strings.Contains(exited.Err.Error(), "7") {
		t.Fatalf("exited event = %+v, want exit code 7 cause", exited)
	}
}

// TestDetachedOfflineReadExitReplay covers branch B when the shim
// itself is gone: ReadExit + Replay reconstruct offline, verifying the
// LastSeq and the exit cause, without a live control socket.
func TestDetachedOfflineReadExitReplay(t *testing.T) {
	cfg := mockSessionConfig(t)
	ds, drv := newDetachedDriver(t, cfg)

	drv.SetTurnAnchor("turn-off")
	if err := drv.Send(context.Background(), "EXIT now", SendSteer); err != nil {
		t.Fatalf("send: %v", err)
	}
	meta, _ := drv.detachedMeta()
	if err := drv.Detach(); err != nil {
		t.Fatalf("detach: %v", err)
	}
	waitForChildExit(t, meta)
	// Acknowledge the completed journal and verify the shim is gone
	// before exercising offline adoption.
	if err := shimtest.Stop(meta); err != nil {
		t.Fatalf("stop fixture shim before offline attach: %v", err)
	}

	attachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	attachCfg := cfg
	attachCfg.SessionID = drv.SessionID()
	att, err := ds.Attach(attachCtx, attachCfg, meta, "turn-off")
	if err != nil {
		t.Fatalf("offline attach: %v", err)
	}
	attDrv := att.(*stdioDriver)
	defer attDrv.Close()
	if attDrv.SessionID() != "sess-mock" {
		t.Fatalf("offline session id = %q", attDrv.SessionID())
	}
	events := collectEvents(attDrv)
	if fin := events.waitFor(t, SessionTurnFinished, 5*time.Second); fin.Err == nil {
		t.Fatal("offline unfinished turn must synthesize the exit cause")
	}
	exited := events.waitFor(t, SessionExited, 5*time.Second)
	if exited.Err == nil || !strings.Contains(exited.Err.Error(), "3") {
		t.Fatalf("offline exited event = %+v, want exit code 3 cause", exited)
	}
	// Offline adoption must not resurrect the shim: a later explicit
	// Close is pure local cleanup.
	if err := attDrv.Close(); err != nil {
		t.Fatalf("offline close: %v", err)
	}
}

// feedReplayDriver builds a transport-backed driver for unit tests of
// journal reconstruction without a live process. The gate flushes
// pending replies like a live attach; tests can disable that for
// offline/idle semantics.
func feedReplayDriver(t *testing.T, backend string, proto driverProtocol, watermark uint64) *stdioDriver {
	t.Helper()
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: backend}}, proto)
	d.transport = &detachedTransport{}
	d.initReplayState(1, watermark)
	d.flushOnGate = true
	return d
}

// recordingClient captures stdin writes so tests can assert exactly
// which replies were sent to the child.
type recordingClient struct {
	shimTransport
	mu     sync.Mutex
	writes [][]byte
}

func (c *recordingClient) WriteStdin(_ context.Context, data []byte, _ bool, _ string) error {
	c.mu.Lock()
	c.writes = append(c.writes, append([]byte{}, data...))
	c.mu.Unlock()
	return nil
}

func (c *recordingClient) Close() error { return nil }

func (c *recordingClient) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.writes))
	for _, w := range c.writes {
		out = append(out, string(w))
	}
	return out
}

func stdinFrame(seq uint64, line string) shim.Frame {
	// Real shim journal chunks are raw pipe reads; JSON lines are
	// newline terminated by the writer.
	return shim.Frame{Seq: seq, Stream: "stdin_attempt", Data: []byte(line + "\n")}
}

func outFrame(seq uint64, line string) shim.Frame {
	return shim.Frame{Seq: seq, Stream: "stdout", Data: []byte(line + "\n")}
}

func eventKinds(d *stdioDriver) []string {
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	kinds := make([]string, 0, len(d.queue))
	for _, ev := range d.queue {
		kinds = append(kinds, ev.Kind)
	}
	return kinds
}

// TestDetachedUnitCodexReconstruction: the Codex turn request id,
// session identity, next outbound id and turn completion are all
// rebuilt from raw journal frames.
func TestDetachedUnitCodexReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 6)
	d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"clickvibe-daemon"}}}`),
		outFrame(2, `{"id":1,"result":{"thread":{"id":"th-1"}}}`),
		stdinFrame(3, `{"id":2,"method":"turn/start","params":{"threadId":"th-1","input":[{"type":"text","text":"hi"}]}}`),
		outFrame(4, `{"id":2,"result":{"turn":{"id":"t-9"}}}`),
		outFrame(5, `{"method":"item/completed","params":{"threadId":"th-1","turnId":"t-9","item":{"type":"agentMessage","text":"done"}}}`),
		outFrame(6, `{"method":"turn/completed","params":{"threadId":"th-1","turnId":"t-9","turn":{"status":"completed"}}}`),
	})
	d.mu.Lock()
	session, turnActive, nextID := d.session, d.turn != nil, d.nextID.Load()
	d.mu.Unlock()
	if session != "th-1" {
		t.Fatalf("recovered session = %q, want th-1", session)
	}
	if turnActive {
		t.Fatal("completed turn must be closed after replay")
	}
	if nextID != 3 {
		t.Fatalf("next outbound id = %d, want 3", nextID)
	}
	kinds := eventKinds(d)
	if !contains(kinds, SessionTurnStarted) || !contains(kinds, SessionTurnFinished) {
		t.Fatalf("replayed events %v lack terminal turn markers", kinds)
	}
	d.queueMu.Lock()
	fin := d.queue[len(d.queue)-1]
	d.queueMu.Unlock()
	if fin.SourceSeq == 0 {
		t.Fatal("replayed events must carry SourceSeq")
	}
}

// TestDetachedUnitACPReconstruction: ACP capability, session id, prompt
// reply completion and the exact-key no-double-reply rule for historic
// inbound server requests.
func TestDetachedUnitACPReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "acp", &acpProtocol{}, 100) // gate held back
	client := &recordingClient{}
	d.transport.client = client
	d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		outFrame(2, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`),
		stdinFrame(3, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp"}}`),
		outFrame(4, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"acp-1"}}`),
		// Our own earlier response to server request 7.
		stdinFrame(5, `{"jsonrpc":"2.0","id":7,"result":{"outcome":{"outcome":"cancelled"}}}`),
		stdinFrame(6, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"acp-1","prompt":[{"type":"text","text":"hi"}]}}`),
		outFrame(7, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`),
		// Historic inbound request 7 was already answered: never again.
		outFrame(8, `{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{}}`),
		// Historic inbound request 9 was never answered: defer exactly one reply.
		outFrame(9, `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{}}`),
	})
	p := d.proto.(*acpProtocol)
	d.mu.Lock()
	session, canLoad, turnActive, nextID, deferred, replied := d.session, p.canLoad, d.turn != nil, d.nextID.Load(), len(d.pendingReplies), d.replied["7"]
	d.mu.Unlock()
	if session != "acp-1" || !canLoad || turnActive || nextID != 4 {
		t.Fatalf("reconstruction = session %q canLoad %v turn %v nextID %d", session, canLoad, turnActive, nextID)
	}
	if !replied {
		t.Fatal("previously sent response frame must mark key 7 as answered")
	}
	if deferred != 1 {
		t.Fatalf("pending historic replies = %d, want 1 (request 9 unanswered)", deferred)
	}
	kinds := eventKinds(d)
	if !contains(kinds, SessionTurnFinished) {
		t.Fatalf("ACP prompt reply completion missing: %v", kinds)
	}
	// Crossing the watermark flushes only the unanswered reply exactly once.
	d.endFrame(shim.Frame{Seq: 100})
	d.mu.Lock()
	if len(d.pendingReplies) != 0 {
		t.Fatal("pending replies must flush at the live boundary")
	}
	d.mu.Unlock()
	writes := waitForWrites(t, client, 1)
	if strings.Contains(writes[0], "\"id\":7") {
		t.Fatalf("answered request 7 was replied again: %s", writes[0])
	}
	if !strings.Contains(writes[0], "\"id\":9") {
		t.Fatalf("flushed replies = %v, want exactly the unanswered request 9", writes)
	}
}

// TestDetachedUnitPiReconstruction: Pi rpc command replies correlate
// by id and a "handled" prompt disposition closes the replayed turn.
func TestDetachedUnitPiReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "pi", piProtocol{}, 4)
	d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":"1","type":"get_state"}`),
		outFrame(2, `{"id":"1","type":"state","success":true,"data":{"sessionId":"sess-p"}}`),
		stdinFrame(3, `{"id":"5","type":"prompt","message":"hi"}`),
		outFrame(4, `{"id":"5","type":"prompt_result","success":true,"data":{"disposition":"handled"}}`),
	})
	d.mu.Lock()
	session, turnActive, nextID := d.session, d.turn != nil, d.nextID.Load()
	d.mu.Unlock()
	if session != "sess-p" || turnActive || nextID != 6 {
		t.Fatalf("pi reconstruction = session %q turn %v nextID %d", session, turnActive, nextID)
	}
	if !contains(eventKinds(d), SessionTurnFinished) {
		t.Fatal("handled prompt reply must finish the replayed turn")
	}
}

// TestDetachedUnitClaudeReconstruction: pending user UUIDs, aborts and
// the result state machine rebuild from stdin attempts plus stdout.
func TestDetachedUnitClaudeReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "claude", &claudeProtocol{}, 6)
	d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"type":"user","session_id":"cl-1","uuid":"u-1","message":{"role":"user","content":"hi"}}`),
		outFrame(2, `{"type":"stream_event","session_id":"cl-1","event":{"type":"content_block_start"}}`),
		stdinFrame(3, `{"type":"control_request","request_id":"9","request":{"subtype":"interrupt"}}`),
		outFrame(4, `{"type":"result","session_id":"cl-1","result":"ok","user_message_uuid":"u-1","queued_turn_count":0,"is_error":false}`),
	})
	d.mu.Lock()
	session, turnActive, pending := d.session, d.turn != nil, append([]string{}, d.proto.(*claudeProtocol).pending...)
	d.mu.Unlock()
	if session != "cl-1" || turnActive || len(pending) != 0 {
		t.Fatalf("claude reconstruction = session %q turn %v pending %v", session, turnActive, pending)
	}
	if !contains(eventKinds(d), SessionTurnFinished) {
		t.Fatal("acked user message must finish the replayed turn")
	}
	// A steer written before an interrupt reconstructs abortPending.
	d.feedReplay([]shim.Frame{
		stdinFrame(5, `{"type":"user","session_id":"cl-1","uuid":"u-2","message":{"role":"user","content":"again"}}`),
	})
	d.mu.Lock()
	turnOpen := d.turn != nil
	d.mu.Unlock()
	if !turnOpen {
		t.Fatal("second user message must reopen the active turn")
	}
	d.feedReplay([]shim.Frame{
		stdinFrame(6, `{"type":"control_request","request_id":"10","request":{"subtype":"interrupt"}}`),
	})
	d.mu.Lock()
	aborted := d.turn != nil && d.turn.abortPending
	d.mu.Unlock()
	if !aborted {
		t.Fatal("historical interrupt must restore abortPending")
	}
}

func TestDetachedUnitClaudeStructuredVerdictReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "claude", &claudeProtocol{}, 3)
	d.config.claudeOutputSchema = `{"type":"object"}`
	const verdict = `{"decision":"WAIT","baseline":"head","summary":"## 验收\n\n仍缺试点记录。"}`
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"type":"user","session_id":"cl-1","uuid":"u-1","message":{"role":"user","content":"review"}}`),
		outFrame(2, `{"type":"assistant","session_id":"cl-1","message":{"content":[{"type":"text","text":"我先核对验收材料。"}]}}`),
		outFrame(3, `{"type":"result","session_id":"cl-1","result":"报告见上方。","user_message_uuid":"u-1","structured_output":`+verdict+`}`),
	}); err != nil {
		t.Fatal(err)
	}
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	var terminals int
	for _, event := range d.queue {
		if event.Kind != SessionTurnFinished {
			continue
		}
		terminals++
		if event.Err != nil || event.Aborted || event.Text != verdict || event.SourceSeq != 3 {
			t.Fatalf("unexpected replayed Claude verdict: %+v", event)
		}
	}
	if terminals != 1 {
		t.Fatalf("got %d terminal events, want one", terminals)
	}
}

func TestDetachedUnitClaudeModelLimitResultClassification(t *testing.T) {
	cases := []struct {
		name      string
		result    string
		wantTyped bool
	}{
		{
			name:      "replayed rate limit envelope",
			result:    `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`,
			wantTyped: true,
		},
		{
			name:   "replayed 1308 quota",
			result: `Request rejected (429) · [1308][您的账户已达到 5 小时的使用上限]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := feedReplayDriver(t, "claude", &claudeProtocol{}, 3)
			if err := d.feedReplay([]shim.Frame{
				stdinFrame(1, `{"type":"user","session_id":"cl-1","uuid":"u-1","message":{"role":"user","content":"review"}}`),
				outFrame(3, `{"type":"result","session_id":"cl-1","result":`+claudeQuoteJSON(tc.result)+`,"user_message_uuid":"u-1","queued_turn_count":0,"is_error":true}`),
			}); err != nil {
				t.Fatal(err)
			}
			d.queueMu.Lock()
			defer d.queueMu.Unlock()
			var finished *SessionEvent
			for i := range d.queue {
				if d.queue[i].Kind == SessionTurnFinished {
					finished = &d.queue[i]
				}
			}
			if finished == nil || finished.SourceSeq != 3 {
				t.Fatalf("replayed Claude terminal = %+v, want SourceSeq 3", finished)
			}
			var signal interface {
				error
				ReviewerRetryNotBefore() time.Time
			}
			typed := errors.As(finished.Err, &signal)
			if typed != tc.wantTyped {
				t.Fatalf("replayed typed error = %v (typed=%t), want typed=%t", finished.Err, typed, tc.wantTyped)
			}
			if !tc.wantTyped {
				return
			}
			if finished.Err.Error() != claudeRateLimitCause {
				t.Fatalf("replayed typed error = %q, want fixed %q", finished.Err, claudeRateLimitCause)
			}
			if !signal.ReviewerRetryNotBefore().IsZero() {
				t.Fatalf("replayed retry hint = %v, want zero without timing", signal.ReviewerRetryNotBefore())
			}
		})
	}
}

// waitRelayClosed asserts the local event relay was unwound: the events
// channel closes without delivering further events.
func waitRelayClosed(t *testing.T, d *stdioDriver) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case _, ok := <-d.events:
			if !ok {
				return
			}
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("event relay was not stopped after a failed attach")
}

// TestDetachedUnitLiveOutboundNoNativeReconstruction: a live stdin_attempt
// frame echoes a write this controller itself made; its reply-attempt key
// is still recorded for late replies, but the native state (Claude pending
// UUIDs, open turns, abort flags) must not be reconstructed a second time.
func TestDetachedUnitLiveOutboundNoNativeReconstruction(t *testing.T) {
	d := feedReplayDriver(t, "claude", &claudeProtocol{}, 0) // watermark 0: purely live
	d.proto.(*claudeProtocol).sessionID = "cl-live"
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"type":"user","session_id":"cl-live","uuid":"u-live","message":{"role":"user","content":"hi"}}`),
		stdinFrame(2, `{"type":"control_request","request_id":"7","request":{"subtype":"interrupt"}}`),
	}); err != nil {
		t.Fatalf("live frame: %v", err)
	}
	d.mu.Lock()
	pending, turnOpen, ctrlCmd := append([]string{}, d.proto.(*claudeProtocol).pending...), d.turn != nil, d.sentRequests["ctrl:7"]
	d.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("live outbound frame duplicated Claude pending state: %v", pending)
	}
	if !turnOpen {
		t.Fatal("live prompt echo must keep the already open turn (idempotent reconstruction)")
	}
	if ctrlCmd == "" {
		t.Fatal("live control frame must keep the historical request map for late replies")
	}
}

// TestDetachedUnitHistoricFailureFinishesTurn: a historical failed Codex
// turn/start (JSON-RPC error) and Pi prompt (success=false) causally finish
// the reconstructed turn with the original protocol error.
func TestDetachedUnitHistoricFailureFinishesTurn(t *testing.T) {
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 6)
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":1,"method":"initialize","params":{}}`),
		outFrame(2, `{"id":1,"result":{"thread":{"id":"th-1"}}}`),
		stdinFrame(3, `{"id":2,"method":"turn/start","params":{"threadId":"th-1","input":[]}}`),
		outFrame(4, `{"id":2,"error":{"code":-32000,"message":"model overloaded"}}`),
	}); err != nil {
		t.Fatalf("codex replay: %v", err)
	}
	d.mu.Lock()
	turnOpen := d.turn != nil
	d.mu.Unlock()
	if turnOpen {
		t.Fatal("failed codex turn/start must finish the replayed turn")
	}
	var fin *SessionEvent
	d.queueMu.Lock()
	for i := range d.queue {
		if d.queue[i].Kind == SessionTurnFinished {
			fin = &d.queue[i]
		}
	}
	d.queueMu.Unlock()
	if fin == nil || fin.Err == nil || !strings.Contains(fin.Err.Error(), "model overloaded") {
		t.Fatalf("codex failed turn terminal = %+v, want original protocol error", fin)
	}

	p := feedReplayDriver(t, "pi", piProtocol{}, 4)
	if err := p.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":"1","type":"get_state"}`),
		outFrame(2, `{"id":"1","type":"state","success":true,"data":{"sessionId":"sess-p"}}`),
		stdinFrame(3, `{"id":"5","type":"prompt","message":"hi"}`),
		outFrame(4, `{"id":"5","type":"prompt_result","success":false,"error":"prompt rejected"}`),
	}); err != nil {
		t.Fatalf("pi replay: %v", err)
	}
	p.mu.Lock()
	turnOpen = p.turn != nil
	p.mu.Unlock()
	if turnOpen {
		t.Fatal("failed pi prompt must finish the replayed turn")
	}
	p.queueMu.Lock()
	for i := range p.queue {
		if p.queue[i].Kind == SessionTurnFinished {
			fin = &p.queue[i]
		}
	}
	p.queueMu.Unlock()
	if fin == nil || fin.Err == nil || !strings.Contains(fin.Err.Error(), "prompt rejected") {
		t.Fatalf("pi failed prompt terminal = %+v, want original protocol error", fin)
	}
}

// TestDetachedUnitAbandonAttachLocalOnly: a failed attach is unwound
// locally — the relay stops without emitting a synthetic terminal, pending
// canned replies never flush after the detach, and nothing reaches the
// child stdin.
func TestDetachedUnitAbandonAttachLocalOnly(t *testing.T) {
	d := feedReplayDriver(t, "acp", &acpProtocol{}, 10)
	d.flushOnGate = true
	client := &recordingClient{}
	d.transport.client = client
	d.beginSession()
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		outFrame(2, `{"jsonrpc":"2.0","id":1,"result":{"agentCapabilities":{"loadSession":true}}}`),
		// Two reorderings park the same unanswered request twice.
		outFrame(3, `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{}}`),
		outFrame(4, `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{}}`),
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	d.mu.Lock()
	parked := len(d.pendingReplies)
	d.mu.Unlock()
	if parked != 2 {
		t.Fatalf("parked pending replies = %d, want 2 before dedup", parked)
	}
	if err := d.abandonAttach(errors.New("attach aborted")); err == nil {
		t.Fatal("abandonAttach must surface its cause")
	}
	if !d.detachedFlag.Load() {
		t.Fatal("abandoned attach must be marked detached")
	}
	// A gate firing after the abandonment must not flush any reply.
	d.endFrame(shim.Frame{Seq: 10})
	time.Sleep(100 * time.Millisecond)
	if writes := client.recorded(); len(writes) != 0 {
		t.Fatalf("abandoned attach wrote to the child stdin: %v", writes)
	}
	d.mu.Lock()
	pending := len(d.pendingReplies)
	d.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending replies = %d after gate, want 0 (flush skipped detached)", pending)
	}
	// No synthetic terminal may appear; the relay just stops.
	waitRelayClosed(t, d)
	d.queueMu.Lock()
	for _, ev := range d.queue {
		if ev.Kind == SessionTurnFinished || ev.Kind == SessionExited {
			t.Fatalf("abandoned attach emitted synthetic %s", ev.Kind)
		}
	}
	d.queueMu.Unlock()
}

// TestDetachedUnitStdinLargePromptAcrossChunks: a JSON-escaped
// multi-megabyte prompt line crossing several 8 MiB shim stdin chunks is
// reconstructed exactly; the legacy 1 MiB stdout limit must not truncate it.
func TestDetachedUnitStdinLargePromptAcrossChunks(t *testing.T) {
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 100)
	line := `{"id":2,"method":"turn/start","params":{"threadId":"th-1","input":[{"type":"text","text":"` +
		strings.Repeat("x", 9<<20) + `"}]}}`
	var frames []shim.Frame
	frames = append(frames, stdinFrame(1, `{"id":1,"method":"initialize","params":{}}`))
	for seq := 0; len(line) > 0; seq++ {
		size := 8 << 20 // shim.MaxStdinChunkSize
		if size > len(line) {
			size = len(line)
		}
		chunk := line[:size]
		line = line[size:]
		if len(line) == 0 {
			chunk += "\n"
		}
		frames = append(frames, shim.Frame{Seq: uint64(2 + seq), Stream: "stdin_attempt", Data: []byte(chunk)})
	}
	frames = append(frames, outFrame(4, `{"id":2,"result":{"turn":{"id":"t-big"}}}`))
	if err := d.feedReplay(frames); err != nil {
		t.Fatalf("large stdin replay: %v", err)
	}
	d.mu.Lock()
	turnOpen, turnID := d.turn != nil, d.turn.id
	d.mu.Unlock()
	if !turnOpen || turnID != "t-big" {
		t.Fatalf("chunked large stdin reconstruction = turn %v id %q", turnOpen, turnID)
	}
}

// TestDetachedNativeAllBackendsReattachAbort drives the real native
// protocol adapters for every backend against the TestSessionDriverHelper
// executable shell fixture: each session sends "first" behind a shim,
// detaches without signalling, reattaches the same active child from its
// turn anchor, and aborts the rewound turn.
func TestDetachedNativeAllBackendsReattachAbort(t *testing.T) {
	for _, backend := range []string{"codex", "pi", "claude", "acp"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			writeScript(t, root, backend, `#!/bin/sh
exec "$CV_DRIVER_FIXTURE" -test.run '^TestSessionDriverHelper$'
`)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CV_DRIVER_FIXTURE", exe)
			t.Setenv("CV_DRIVER_BACKEND", backend)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			if backend == "acp" {
				t.Setenv("CLICKVIBE_ACP_BRIDGE", filepath.Join(root, backend))
			}
			runtimeDir := t.TempDir()
			shimtest.RegisterRuntime(t, runtimeDir)
			ds := NewDetachedSessions(CLI{}, runtimeDir, exe)
			cfg := SessionConfig{Role: config.Role{Backend: backend}, WorkDir: root, SessionDir: root}
			drv := ds.New(ShimIdentity{TaskID: "task-native", ActorID: "actor-native", Role: "worker", RunID: "run-native"}).(*stdioDriver)
			t.Cleanup(func() { _ = drv.Close() })
			if err := drv.Start(context.Background(), cfg); err != nil {
				t.Fatalf("start detached %s session: %v", backend, err)
			}
			events := collectEvents(drv)

			drv.SetTurnAnchor("turn-1")
			if err := drv.Send(context.Background(), "first", SendSteer); err != nil {
				t.Fatalf("send first: %v", err)
			}
			events.waitFor(t, SessionTurnStarted, 5*time.Second)

			meta, ok := drv.detachedMeta()
			if !ok {
				t.Fatal("no detached meta after start")
			}
			if !childAlive(meta) {
				t.Fatal("child must be alive before detach")
			}
			if err := drv.Detach(); err != nil {
				t.Fatalf("detach: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			if !childAlive(meta) {
				t.Fatal("detach must never signal the child")
			}

			attachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			attachCfg := cfg
			attachCfg.SessionID = drv.SessionID()
			att, err := ds.Attach(attachCtx, attachCfg, meta, "turn-1")
			if err != nil {
				t.Fatalf("reattach active %s turn: %v", backend, err)
			}
			attDrv := att.(*stdioDriver)
			// The registered runtime cleanup stops the shim and verifies
			// process exit after the reattached driver releases its transport.
			t.Cleanup(func() {
				if err := attDrv.Detach(); err != nil {
					t.Errorf("detach reattached %s driver during fixture cleanup: %v", backend, err)
				}
			})
			attEvents := collectEvents(attDrv)
			replayed := attEvents.waitFor(t, SessionTurnStarted, 5*time.Second)
			if replayed.SourceSeq == 0 {
				t.Fatal("rewound turn start must carry SourceSeq")
			}
			if err := att.Abort(attachCtx); err != nil {
				t.Fatalf("abort after reattach: %v", err)
			}
			fin := attEvents.waitFor(t, SessionTurnFinished, 5*time.Second)
			if !fin.Aborted || fin.Err != nil {
				t.Fatalf("rewound %s turn did not abort cleanly: %+v", backend, fin)
			}
			// Give an erroneous duplicate terminal a chance to show up.
			time.Sleep(200 * time.Millisecond)
			finCount := 0
			for _, ev := range attEvents.all() {
				if ev.Kind == SessionTurnFinished {
					finCount++
				}
			}
			if finCount != 1 {
				t.Fatalf("turn finished events after abort = %d, want 1", finCount)
			}
			if !childAlive(meta) {
				t.Fatal("abort after reattach must not kill the child")
			}
		})
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// TestDetachedUnitACPReplyAfterGate: a reply to a request the previous
// daemon sent (ACP session/prompt) may arrive after the watermark; the
// stored mapping is processed regardless of replaying, consumed exactly
// once, and the terminal is handled natively without re-sending.
func TestDetachedUnitACPReplyAfterGate(t *testing.T) {
	d := feedReplayDriver(t, "acp", &acpProtocol{}, 4)
	client := &recordingClient{}
	d.transport.client = client
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		outFrame(2, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`),
		stdinFrame(3, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp"}}`),
		outFrame(4, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"acp-g"}}`), // inclusive watermark gate
		stdinFrame(5, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"acp-g","prompt":[]}}`),
		outFrame(6, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`),
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	d.mu.Lock()
	turnOpen, mapped := d.turn != nil, len(d.sentRequests)
	d.mu.Unlock()
	if turnOpen {
		t.Fatal("post-gate prompt reply must finish the turn natively")
	}
	if mapped != 0 {
		t.Fatalf("request mapping = %d entries, want 0 (consumed exactly once)", mapped)
	}
	if !contains(eventKinds(d), SessionTurnFinished) {
		t.Fatal("post-gate prompt reply must emit the turn terminal")
	}
	if writes := client.recorded(); len(writes) != 0 {
		t.Fatalf("post-gate reply handling wrote to the child stdin: %v", writes)
	}
	// A duplicate delivery of the same reply is never re-processed.
	if err := d.feedReplay([]shim.Frame{
		outFrame(7, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`),
	}); err != nil {
		t.Fatalf("duplicate replay: %v", err)
	}
	if n := countKind(eventKinds(d), SessionTurnFinished); n != 1 {
		t.Fatalf("turn finished events = %d, want 1 (exactly once)", n)
	}
}

// TestDetachedUnitServerReplyReorder: historical inbound server requests
// may precede their responses in the journal; the gate emits *only*
// unanswered replies after the complete snapshot.
func TestDetachedUnitServerReplyReorder(t *testing.T) {
	d := feedReplayDriver(t, "acp", &acpProtocol{}, 10)
	client := &recordingClient{}
	d.transport.client = client
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		outFrame(2, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`),
		stdinFrame(3, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp"}}`),
		outFrame(4, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"acp-r"}}`),
		outFrame(5, `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{}}`),
		outFrame(6, `{"jsonrpc":"2.0","id":11,"method":"session/request_permission","params":{}}`),
		// Responses journaled after their requests (raw stdin attempts).
		stdinFrame(7, `{"jsonrpc":"2.0","id":9,"result":{"outcome":{"outcome":"cancelled"}}}`),
		stdinFrame(8, `{"jsonrpc":"2.0","id":11,"result":{"outcome":{"outcome":"cancelled"}}}`),
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	d.endFrame(shim.Frame{Seq: 10})
	time.Sleep(150 * time.Millisecond) // writeReply is asynchronous
	if writes := client.recorded(); len(writes) != 0 {
		t.Fatalf("answered server requests were replied again: %v", writes)
	}
	d.mu.Lock()
	pending := len(d.pendingReplies)
	d.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending replies = %d, want 0 after snapshot recheck", pending)
	}
}

// TestDetachedUnitPiUnrelatedIDDoesNotAnswerServerRequest: a Pi command
// frame sharing a numeric id with a pending inbound server request must
// not mark that request answered.
func TestDetachedUnitPiUnrelatedIDDoesNotAnswerServerRequest(t *testing.T) {
	d := feedReplayDriver(t, "pi", piProtocol{}, 100)
	client := &recordingClient{}
	d.transport.client = client
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":"1","type":"get_state"}`),
		outFrame(2, `{"id":"1","type":"state","success":true,"data":{"sessionId":"sess-p"}}`),
		outFrame(3, `{"id":"9","method":"tool_approval","params":{}}`),
		stdinFrame(4, `{"id":"9","type":"steer"}`), // unrelated same-id command
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	d.mu.Lock()
	replied := d.replied["9"]
	d.mu.Unlock()
	if replied {
		t.Fatal("unrelated Pi command id must not mark the server request answered")
	}
	d.endFrame(shim.Frame{Seq: 100})
	writes := waitForWrites(t, client, 1)
	if !strings.Contains(writes[0], `"id":"9"`) {
		t.Fatalf("flushed replies = %v, want exactly the unanswered request 9", writes)
	}
}

// waitForWrites polls a recording client until the asynchronously
// flushed replies materialize (writeReply runs on its own goroutine).
func waitForWrites(t *testing.T, client *recordingClient, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if w := client.recorded(); len(w) >= n {
			return w
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("recorded stdin writes = %d, want >= %d", len(client.recorded()), n)
	return nil
}

// TestDetachedUnitFrameLineSourceIndex: several activity lines plus the
// terminal sharing one raw frame get distinct, stable SourceIndex values
// (lineOrdinal*4 + category), in raw order.
func TestDetachedUnitFrameLineSourceIndex(t *testing.T) {
	frames := func() []shim.Frame {
		return []shim.Frame{
			stdinFrame(1, `{"id":"1","type":"prompt","message":"hi"}`),
			{Seq: 2, Stream: "stdout", Data: []byte(strings.Join([]string{
				`{"type":"tool_execution_start","toolName":"Bash","args":{"command":"echo hi"}}`,
				`{"type":"tool_execution_end","toolName":"Bash"}`,
				`{"type":"agent_settled"}`,
			}, "\n") + "\n")},
		}
	}
	d := feedReplayDriver(t, "pi", piProtocol{}, 50)
	if err := d.feedReplay(frames()); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var got []SessionEvent
	d.queueMu.Lock()
	got = append(got, d.queue...)
	d.queueMu.Unlock()
	var indices []uint32
	for _, ev := range got {
		if ev.Kind == SessionTurnStarted {
			continue // rides the stdin prompt frame, not the raw output frame
		}
		if ev.SourceSeq != 2 {
			t.Fatalf("event %+v must carry the raw frame seq 2", ev)
		}
		indices = append(indices, ev.SourceIndex)
	}
	want := []uint32{0, 4, 8, 10} // activity, activity, activity, finished (category 2)
	if len(indices) != len(want) {
		t.Fatalf("events = %d, want %d (%v)", len(indices), len(want), indices)
	}
	for i := range want {
		if indices[i] != want[i] {
			t.Fatalf("SourceIndex[%d] = %d, want %d (all: %v)", i, indices[i], want[i], indices)
		}
	}
	// Replaying the identical journal assigns identical indices.
	d2 := feedReplayDriver(t, "pi", piProtocol{}, 50)
	if err := d2.feedReplay(frames()); err != nil {
		t.Fatalf("replay 2: %v", err)
	}
	d2.queueMu.Lock()
	again := append([]SessionEvent{}, d2.queue...)
	d2.queueMu.Unlock()
	if len(again) != len(got) {
		t.Fatalf("replay event count = %d, want %d", len(again), len(got))
	}
	for i := range got {
		if again[i].SourceIndex != got[i].SourceIndex || again[i].SourceSeq != got[i].SourceSeq {
			t.Fatalf("replay event %d = (%d,%d), want (%d,%d)", i,
				again[i].SourceSeq, again[i].SourceIndex, got[i].SourceSeq, got[i].SourceIndex)
		}
	}
}

// TestDetachedUnitStderrLineOriginalTime proves the frame and line handling
// carries the trusted journal timestamp into cooldown evidence: lines sharing
// one frame cool from that frame's original time, a line fragmented across
// two frames carries the completing frame's time, and an EOF flush of an
// unterminated line reports the last contributing frame's time — so adopted
// cooldowns never restart from consumption time.
func TestDetachedUnitStderrLineOriginalTime(t *testing.T) {
	state := t.TempDir()
	turns := NewPiTurns(1)
	d := newStdioDriver(CLI{StateDir: state, PiTurns: turns}, SessionConfig{Role: config.Role{Backend: "pi"}}, piProtocol{})
	d.transport = &detachedTransport{}
	d.initReplayState(1, 10)
	base := time.Now().Add(-5 * time.Minute) // original evidence times stay live under the TTL
	shared := shim.Frame{Seq: 1, TS: base, Stream: "stderr", Data: []byte(
		"clickvibe-pi-cooldown: zai-coding-cn/glm-a HTTP 429 provider rate limit\n" +
			"clickvibe-pi-cooldown: deepseek/deepseek-b HTTP 429 provider rate limit\n")}
	if err := d.onShimFrame(shared); err != nil {
		t.Fatal(err)
	}
	part := shim.Frame{Seq: 2, TS: base.Add(time.Minute), Stream: "stderr", Data: []byte("clickvibe-pi-cooldown: zai-coding-cn/glm-c HTTP 429 prov")}
	if err := d.onShimFrame(part); err != nil {
		t.Fatal(err)
	}
	completing := shim.Frame{Seq: 3, TS: base.Add(2 * time.Minute), Stream: "stderr", Data: []byte("ider rate limit\n")}
	if err := d.onShimFrame(completing); err != nil {
		t.Fatal(err)
	}
	trailing := shim.Frame{Seq: 4, TS: base.Add(3 * time.Minute), Stream: "stderr", Data: []byte("clickvibe-pi-cooldown: deepseek/deepseek-d HTTP 429 provider rate limit")}
	if err := d.onShimFrame(trailing); err != nil {
		t.Fatal(err)
	}
	d.flushCarries()
	want := map[string]time.Time{
		"zai-coding-cn/glm-a": shared.TS,
		"deepseek/deepseek-b": shared.TS,
		"zai-coding-cn/glm-c": completing.TS,
		"deepseek/deepseek-d": trailing.TS,
	}
	for ref, frameTS := range want {
		got := turns.piCooldown(state).entries[ref]
		if got.Until != frameTS.Add(piCooldownTTL).UnixMilli() {
			t.Fatalf("%s cooled until %v, want its original frame time plus the TTL", ref, got.Until)
		}
	}
}

// TestDetachedUnitIdleNoHistoricalEmission: an idle attach replays the
// full journal for state, but emits no historical turn events and sends
// nothing to the child.
func TestDetachedUnitIdleNoHistoricalEmission(t *testing.T) {
	d := feedReplayDriver(t, "pi", piProtocol{}, 4)
	d.flushOnGate = false
	d.emitFloor = 5 // idle floor: watermark + 1
	client := &recordingClient{}
	d.transport.client = client
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":"1","type":"get_state"}`),
		outFrame(2, `{"id":"1","type":"state","success":true,"data":{"sessionId":"sess-p"}}`),
		stdinFrame(3, `{"id":"5","type":"prompt","message":"hi"}`),
		outFrame(4, `{"id":"5","type":"prompt_result","success":true,"data":{"disposition":"handled"}}`),
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	kinds := eventKinds(d)
	if len(kinds) != 0 {
		t.Fatalf("idle attach emitted historical events: %v", kinds)
	}
	if writes := client.recorded(); len(writes) != 0 {
		t.Fatalf("idle attach sent historical control frames: %v", writes)
	}
	d.mu.Lock()
	session, turnOpen := d.session, d.turn != nil
	d.mu.Unlock()
	if session != "sess-p" || turnOpen {
		t.Fatalf("idle reconstruction = session %q turn %v", session, turnOpen)
	}
}

func TestDetachedLargeNDJSON(t *testing.T) {
	testDetachedNDJSON(t, 1111392, "\n")
}

func testDetachedNDJSON(t *testing.T, size int, delimiter string) {
	t.Helper()
	const prefix = `{"id":1,"result":"`
	const suffix = `"}`
	payload := strings.Repeat("x", size-len(prefix)-len(suffix))
	line := prefix + payload + suffix
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 100)
	reply := make(chan driverFrame, 1)
	d.waiting["1"] = reply
	frames := detachedOutputFrames("stdout", []byte(line))
	for i := range len(delimiter) {
		frames = append(frames, shim.Frame{Seq: uint64(len(frames) + 1), Stream: "stdout", Data: []byte(delimiter[i : i+1])})
	}
	if err := d.feedReplay(frames); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-reply:
		var got string
		if err := json.Unmarshal(frame.Result, &got); err != nil || got != payload {
			t.Fatalf("decoded result length = %d, want %d (decode error: %v)", len(got), len(payload), err)
		}
	default:
		t.Fatal("no reply delivered")
	}
}

func detachedOutputFrames(stream string, data []byte) []shim.Frame {
	// Match the shim's output pipe read buffer.
	const chunkSize = 64 << 10
	var frames []shim.Frame
	for len(data) > 0 {
		size := min(len(data), chunkSize)
		frames = append(frames, shim.Frame{Seq: uint64(len(frames) + 1), Stream: stream, Data: data[:size]})
		data = data[size:]
	}
	return frames
}

func TestDetachedOutputLineBoundary(t *testing.T) {
	t.Run("stdout CRLF", func(t *testing.T) {
		testDetachedNDJSON(t, 32<<20, "\r\n")
	})
	t.Run("stderr EOF", func(t *testing.T) {
		payload := bytes.Repeat([]byte("x"), 32<<20)
		d := feedReplayDriver(t, "codex", &codexProtocol{}, 1000)
		if err := d.feedReplay(detachedOutputFrames("stderr", payload)); err != nil {
			t.Fatal(err)
		}
		if d.startupError != "" {
			t.Fatal("unterminated stderr delivered before EOF")
		}
		d.flushCarries()
		if d.startupError != string(payload) {
			t.Fatalf("stderr delivered %d bytes, want %d", len(d.startupError), len(payload))
		}
	})
}

func TestDetachedOutputTrailingCR(t *testing.T) {
	const limit = 32 << 20
	for _, mode := range []string{"EOF", "split CRLF"} {
		t.Run(mode, func(t *testing.T) {
			d := feedReplayDriver(t, "codex", &codexProtocol{}, 0)
			frames := detachedOutputFrames("stderr", bytes.Repeat([]byte("x"), limit))
			frames = append(frames, shim.Frame{Seq: uint64(len(frames) + 1), Stream: "stderr", Data: []byte{'\r'}})
			if err := d.feedReplay(frames); err != nil {
				t.Fatal(err)
			}
			if d.startupError != "" || d.srcIdx.Load() != 0 {
				t.Fatal("CR-terminated carry was delivered before LF or EOF")
			}
			var wantIndex uint32
			if mode == "EOF" {
				d.flushCarries()
			} else {
				if err := d.feedReplay([]shim.Frame{{Seq: uint64(len(frames) + 1), Stream: "stderr", Data: []byte{'\n'}}}); err != nil {
					t.Fatal(err)
				}
				wantIndex = 1
			}
			if got := len(d.startupError); got != limit {
				t.Errorf("delivered %d stderr bytes, want %d payload bytes", got, limit)
			}
			if got := d.srcIdx.Load(); got != wantIndex {
				t.Errorf("source index = %d, want %d", got, wantIndex)
			}
		})
	}
}

type outputOverflowClient struct {
	shimTransport
	frames []shim.Frame
}

func (c outputOverflowClient) Subscribe(_ context.Context, _ uint64, consume func(shim.Frame) error) (shim.Exit, error) {
	for _, frame := range c.frames {
		if err := consume(frame); err != nil {
			return shim.Exit{}, fmt.Errorf("shim: subscribe consumer at seq %d: %w", frame.Seq, err)
		}
	}
	return shim.Exit{}, nil
}

func TestPiDetachedOutputOverflow(t *testing.T) {
	const diagnostic = "ordinary stderr diagnostic"
	const payloadMarker = "secret-payload-marker"
	payload := bytes.Repeat([]byte("x"), (32<<20)+1)
	copy(payload, payloadMarker)
	frames := append([]shim.Frame{{Stream: "stderr", Data: []byte(diagnostic + "\n")}},
		detachedOutputFrames("stdout", payload)...)
	for i := range frames {
		frames[i].Seq = uint64(i + 1)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	d := feedReplayDriver(t, "pi", piProtocol{}, 0)
	d.turn = &driverTurn{done: make(chan struct{})}
	d.transport.client = outputOverflowClient{frames: frames}
	go d.deliverEvents()
	defer d.stopRelay()
	go d.pumpFrames(ctx)

	sawStderr := false
	_, err := waitSingleTurn(ctx, d, Hooks{Trace: func(entry runlog.Entry) error {
		if entry.Type == "stderr" && entry.Action == diagnostic {
			sawStderr = true
		}
		return nil
	}}, false)
	if !sawStderr {
		t.Fatal("ordinary stderr was not observed before overflow")
	}
	raw := d.takeSubErr()
	if raw == nil || !errors.Is(err, raw) {
		t.Fatalf("detached terminal error %v lost the reader cause %v", err, raw)
	}
	message := err.Error()
	if !strings.Contains(message, "pi session: shim: subscribe consumer at seq 514: read agent stream: stdout line reached 33554433 bytes without a newline (limit 33554432)") ||
		strings.Contains(message, payloadMarker) || strings.ContainsAny(message, "\r\n") || len(message) > 160 {
		t.Fatalf("unexpected detached terminal cause: %q", message)
	}
}

func TestDetachedUnitOversizedLineCausal(t *testing.T) {
	for _, tc := range []struct {
		name, stream, delimiter string
	}{
		{"unterminated stdout", "stdout", ""},
		{"crossing stdout", "stdout", "\n"},
		{"crossing stderr", "stderr", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const limit = 32 << 20
			const chunkSize = 64 << 10
			const secret = "secret-payload-marker"
			d := feedReplayDriver(t, "codex", &codexProtocol{}, 1000)
			data := bytes.Repeat([]byte("x"), chunkSize)
			copy(data, secret)
			for seq := uint64(1); seq <= limit/chunkSize; seq++ {
				if err := d.feedReplay([]shim.Frame{{Seq: seq, Stream: tc.stream, Data: data}}); err != nil {
					t.Fatal(err)
				}
			}
			err := d.feedReplay([]shim.Frame{{Seq: limit/chunkSize + 1, Stream: tc.stream, Data: []byte("x" + tc.delimiter)}})
			if err == nil {
				t.Fatal("oversized line accepted")
			}
			message := err.Error()
			if !strings.Contains(message, "read agent stream: "+tc.stream+" line reached 33554433 bytes") ||
				!strings.Contains(message, "limit 33554432") || strings.Contains(message, secret) ||
				strings.ContainsAny(message, "\r\n") || len(message) > 128 {
				t.Fatalf("unexpected overflow diagnostic (length %d)", len(message))
			}
			d.flushCarries()
			if d.srcIdx.Load() != 0 || d.startupError != "" {
				t.Fatal("oversized line was delivered")
			}
		})
	}
}

// TestDetachedUnitOfflineLastSeqAndMismatch: offline replay validates
// journal/exit.json equality and fails on a session identity mismatch.
func TestDetachedUnitOfflineLastSeqAndMismatch(t *testing.T) {
	writeJournal := func(t *testing.T, lastSeq uint64) shim.Meta {
		t.Helper()
		dir := t.TempDir()
		frames := []shim.Frame{
			{Seq: 1, Stream: "stdin_attempt", Data: []byte(`{"id":"1","type":"get_state"}` + "\n")},
			{Seq: 2, Stream: "stdout", Data: []byte(`{"id":"1","type":"state","success":true,"data":{"sessionId":"sess-p"}}` + "\n")},
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, f := range frames {
			if err := enc.Encode(f); err != nil {
				t.Fatalf("encode frame: %v", err)
			}
		}
		if err := os.WriteFile(dir+"/raw.ndjson", buf.Bytes(), 0600); err != nil {
			t.Fatalf("write journal: %v", err)
		}
		exit := shim.Exit{ExitCode: 0, LastSeq: lastSeq, FinishedAt: time.Now().UTC()}
		data, _ := json.Marshal(exit)
		if err := os.WriteFile(dir+"/exit.json", data, 0600); err != nil {
			t.Fatalf("write exit: %v", err)
		}
		return shim.Meta{ShimID: "off", Dir: dir}
	}
	build := func(sessionID string) (*detachedSessions, *stdioDriver) {
		s := &detachedSessions{}
		d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "pi"}, SessionID: sessionID}, piProtocol{})
		d.transport = &detachedTransport{}
		return s, d
	}
	// Journal shorter than exit.json last_seq: frames are lost.
	s, d := build("")
	if _, err := s.attachOffline(context.Background(), d, writeJournal(t, 3), shim.Exit{ExitCode: 0, LastSeq: 3}, "", 0); err == nil || !strings.Contains(err.Error(), "last_seq") {
		t.Fatalf("offline replay mismatch error = %v, want last_seq inequality", err)
	}
	// Recovered session identity conflicts with the requested one.
	s, d = build("sess-other")
	if _, err := s.attachOffline(context.Background(), d, writeJournal(t, 2), shim.Exit{ExitCode: 0, LastSeq: 2}, "", 0); err == nil || !strings.Contains(err.Error(), "session") {
		t.Fatalf("offline replay mismatch error = %v, want session identity error", err)
	}
	// The failed offline attach must stop the started relay locally.
	waitRelayClosed(t, d)
	// Matching identity reconstructs cleanly offline.
	s, d = build("sess-p")
	if _, err := s.attachOffline(context.Background(), d, writeJournal(t, 2), shim.Exit{ExitCode: 0, LastSeq: 2}, "", 0); err != nil {
		t.Fatalf("offline replay: %v", err)
	}
	if d.SessionID() != "sess-p" {
		t.Fatalf("offline session = %q, want sess-p", d.SessionID())
	}
}

// TestDetachedUnitStdinCarryAcrossChunks: a big client NDJSON line
// journaled across two stdin_attempt chunks is parsed as the exact
// logical line, before any corresponding stdout frame.
func TestDetachedUnitStdinCarryAcrossChunks(t *testing.T) {
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 100)
	line := `{"id":2,"method":"turn/start","params":{"threadId":"th-1","input":[{"type":"text","text":"` +
		strings.Repeat("x", 4096) + `"}]}}`
	half := len(line) / 2
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":1,"method":"initialize","params":{}}`),
		{Seq: 2, Stream: "stdin_attempt", Data: []byte(line[:half])},
		{Seq: 3, Stream: "stdin_attempt", Data: []byte(line[half:] + "\n")},
		outFrame(4, `{"id":2,"result":{"turn":{"id":"t-1"}}}`),
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	d.mu.Lock()
	turnOpen, turnID, nextID := d.turn != nil, d.turn.id, d.nextID.Load()
	d.mu.Unlock()
	if !turnOpen || turnID != "t-1" || nextID != 3 {
		t.Fatalf("split stdin reconstruction = turn %v id %q nextID %d", turnOpen, turnID, nextID)
	}
}

// TestDetachedInitializeHotDetach: a hot-detach cancellation during the
// protocol handshake detaches locally (no Close, no panic on a nil shim
// transport) and surfaces ErrHotDetach without writing to the child.
func TestDetachedInitializeHotDetach(t *testing.T) {
	d := feedReplayDriver(t, "pi", piProtocol{}, 0)
	client := &recordingClient{}
	d.transport.client = client
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(ErrHotDetach)
	if err := d.initialize(ctx); !errors.Is(err, ErrHotDetach) {
		t.Fatalf("initialize with hot-detach cause = %v, want ErrHotDetach", err)
	}
	if !d.detachedFlag.Load() {
		t.Fatal("hot-detach during initialize must mark the driver detached")
	}
	if writes := client.recorded(); len(writes) != 0 {
		t.Fatalf("hot-detach initialize wrote to the child stdin: %v", writes)
	}
}

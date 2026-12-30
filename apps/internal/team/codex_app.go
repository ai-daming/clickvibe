package team

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// The Codex App Server path (#740): a mappable Codex launch runs through
// `codex app-server --stdio` instead of one-shot `exec`, so user input that
// arrives while the model turn is running can be steered into the active
// turn rather than waiting for the next round. The mapping is exact: only
// the Runner sandbox shape is accepted, everything else keeps the original
// exec path, and a protocol failure confirmed before any turn was started
// falls back to exec exactly once — an already-started turn is never re-run.

// errCodexAppProtocol marks a protocol failure confirmed before any turn
// was sent: the run may fall back to the original exec path once.
var errCodexAppProtocol = errors.New("codex app server unavailable")

// codexAppLaunch is the mappable configuration: the app-server argv with
// every temporary MCP option preserved, and the optional model.
type codexAppLaunch struct {
	appArgv []string
	model   string
}

// mapCodexAppArgs accepts exactly the Runner-managed Codex exec shape:
// explicit `--sandbox runner`, optional `--skip-git-repo-check`, optional
// `-m/--model` value, trailing `-`, and only the auto-inserted
// `-c mcp_servers.clickvibe.*` options between codex and exec. Anything
// else — workspace-write, read-only, extra flags — stays unmapped.
func mapCodexAppArgs(args []string) (*codexAppLaunch, bool) {
	if !isCodexCLI(args) {
		return nil, false
	}
	launch := &codexAppLaunch{appArgv: []string{args[0]}}
	i := 1
	for i+1 < len(args) && args[i] == "-c" && strings.HasPrefix(args[i+1], "mcp_servers.clickvibe.") {
		launch.appArgv = append(launch.appArgv, args[i], args[i+1])
		i += 2
	}
	if i >= len(args) || args[i] != "exec" {
		return nil, false
	}
	sandbox, exec := false, false
	for ; i < len(args); i++ {
		switch args[i] {
		case "exec":
			if exec {
				return nil, false
			}
			exec = true
		case "--sandbox":
			if sandbox || i+1 >= len(args) || args[i+1] != "runner" {
				return nil, false
			}
			sandbox = true
			i++
		case "--skip-git-repo-check":
		case "-m", "--model":
			if launch.model != "" || i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") || args[i+1] == "" {
				return nil, false
			}
			launch.model = args[i+1]
			i++
		case "-":
			if !exec || !sandbox || i+1 != len(args) {
				return nil, false
			}
			launch.appArgv = append(launch.appArgv, "app-server", "--stdio")
			return launch, true
		default:
			return nil, false
		}
	}
	return nil, false
}

// runCodexApp runs one mapped launch over the App Server protocol. The raw
// stdout and stderr stay attributed to the launch capture; the parser taps
// the non-blocking stdout side, and the final text is what the member
// actually received as agent messages. runIsolatedModelDuplex stringifies
// the send error, so the pre-turn protocol marker is re-attached here after
// the duplex call has joined: only a failure confirmed before turn/start
// was written, and not caused by our own cancellation, may fall back.
func (s *toolSession) runCodexApp(ctx context.Context, launch *codexAppLaunch, rawArgv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(int)) (string, string, error) {
	app := newCodexApp()
	if s.native != nil && s.native.file != "" {
		app.resume = s.native.id
	}
	parser := app.parser(stdoutW, s.prog.touch)
	var driveErr error
	send := func(ctx context.Context, w io.Writer) error {
		driveErr = app.drive(ctx, w, s, dir, input, launch.model)
		return driveErr
	}
	_, duplexErr := runModelIsolatedMode(ctx, launch.appArgv, rawArgv, dir, "", env, endpoint, parser, capture, notify, nil, send, s.readOnlyDir)
	err := duplexErr
	if err == nil {
		err = driveErr
	}
	if driveErr != nil && !app.started && s.ctx.Err() == nil {
		var rejected *codexThreadResumeError
		if errors.As(driveErr, &rejected) {
			if memberSessionStateError(rejected.message) {
				return app.text(), "", rejected
			}
			return app.text(), "", classifyCommandFailure(rawArgv, rawArgv, rejected, nil, "")
		}
		return app.text(), "", fmt.Errorf("%w: %s", errCodexAppProtocol, oneLine(redactSecrets(err.Error())))
	}
	if err != nil {
		return app.text(), app.thread, err
	}
	return app.text(), app.thread, nil
}

// codexAppFrame is the single decode shape for every App Server line: a
// response (id set, no method), a server request (id+method: refused) or a
// notification (method only).
type codexAppFrame struct {
	ID     *int64 `json:"id"`
	Method string `json:"method"`
	Result struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
		TurnID string `json:"turnId"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
	Params struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Item     struct {
			ID       string `json:"id"`
			ClientID string `json:"clientId"`
			Type     string `json:"type"`
			Text     string `json:"text"`
		} `json:"item"`
		Turn struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
	} `json:"params"`
}

// steerPending is the in-flight turn/steer owned by the send goroutine.
// The batch is confirmed only when both the accepted steer response
// (result.turnId matching) and the echo userMessage item/completed with
// the same clientId have arrived — in either order.
type steerPending struct {
	batch       uint64
	req         int64
	clientID    string
	acked, seen bool
}

// codexApp carries the protocol state. All decision state (thread, turn,
// pending steer, collected text) is owned by the single send goroutine
// running drive; the parser only pushes bounded frames into a channel, so
// no locking is needed. text() is read after the duplex call joined.
type codexApp struct {
	events  chan codexAppFrame
	bad     chan error
	started bool
	thread  string
	resume  string
	turn    string
	texts   []string
}

func newCodexApp() *codexApp {
	return &codexApp{
		events: make(chan codexAppFrame, 64),
		bad:    make(chan error, 1),
	}
}

// fail signals a fatal protocol condition to the send goroutine without
// ever blocking the parser.
func (a *codexApp) fail(err error) {
	select {
	case a.bad <- err:
	default:
	}
}

// appendText and text are only safe from the send goroutine and after it
// has joined.
func (a *codexApp) appendText(t string) { a.texts = append(a.texts, t) }

func (a *codexApp) text() string { return strings.Join(a.texts, "\n") }

// parser builds the non-blocking stdout tap. It forwards the raw bytes,
// keeps line framing across arbitrary write splits, and routes the frames
// the protocol needs. Everything else — heartbeats, unknown notifications —
// is skipped without progress, and a frame above 8MiB, invalid JSON or an
// unsupported server request fails the run.
func (a *codexApp) parser(next io.Writer, touch func()) *codexAppParser {
	return &codexAppParser{app: a, next: next, touch: touch}
}

const codexAppMaxFrame = 8 << 20

type codexAppParser struct {
	app   *codexApp
	next  io.Writer
	touch func()
	buf   []byte
}

func (p *codexAppParser) Write(b []byte) (int, error) {
	if p.next != nil {
		_, _ = p.next.Write(b)
	}
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			if len(p.buf) > codexAppMaxFrame {
				p.buf = p.buf[:0]
				p.app.fail(errors.New("codex app frame exceeds 8MiB"))
			}
			break
		}
		line := p.buf[:i]
		p.buf = p.buf[i+1:]
		p.dispatch(line)
	}
	return len(b), nil
}

func (p *codexAppParser) dispatch(line []byte) {
	if len(line) > codexAppMaxFrame {
		p.app.fail(errors.New("codex app frame exceeds 8MiB"))
		return
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var fr codexAppFrame
	if err := json.Unmarshal(line, &fr); err != nil {
		p.app.fail(errors.New("codex app sent an invalid frame"))
		return
	}
	switch {
	case fr.ID != nil && fr.Method != "":
		// A server-initiated request (e.g. an approval prompt) is never
		// answered with expanded permission; the run fails loudly instead.
		p.app.fail(fmt.Errorf("codex app requested %q; refused", fr.Method))
	case fr.ID != nil:
		p.deliver(fr)
	case fr.Method == "item/completed" || fr.Method == "turn/completed":
		p.deliver(fr)
	case fr.Method == "item/started" || fr.Method == "item/agentMessage/delta":
		p.touch()
	}
}

// deliver pushes one routable frame into the bounded queue. The parser
// never blocks: overflow is fatal instead of dropped.
func (p *codexAppParser) deliver(fr codexAppFrame) {
	select {
	case p.app.events <- fr:
	default:
		p.app.fail(errors.New("codex app event queue overflow"))
	}
}

// drive owns the thread and turn for this launch. The reader only
// frames notifications. Returning closes stdin and drains the child.
func (a *codexApp) drive(ctx context.Context, w io.Writer, s *toolSession, dir, input, model string) error {
	enc := json.NewEncoder(w)
	send := func(id int64, method string, params any) error {
		return enc.Encode(map[string]any{"id": id, "method": method, "params": params})
	}
	text := func(body string) any {
		return []map[string]string{{"type": "text", "text": body}}
	}
	if err := send(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "clickvibe", "version": "0.1"}}); err != nil {
		return err
	}
	var ready <-chan struct{}
	var pending *steerPending
	defer func() {
		if pending != nil {
			s.releaseInput(pending.batch)
		}
	}()
	await, next := int64(1), int64(4)
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("Codex stream ended before turn completion: %w", ctx.Err())
		case err := <-a.bad:
			return err
		case <-ready:
			batch, body := s.takeNativeInput()
			if batch == 0 {
				continue
			}
			ready = nil
			pending = &steerPending{batch: batch, req: next, clientID: fmt.Sprintf("cv-%d", next)}
			if err := send(next, "turn/steer", map[string]any{"threadId": a.thread, "expectedTurnId": a.turn, "input": text(body), "clientUserMessageId": pending.clientID}); err != nil {
				return err
			}
			next++
		case fr := <-a.events:
			if fr.ID != nil {
				id := *fr.ID
				if pending != nil && id == pending.req {
					if fr.Error != nil || fr.Result.TurnID != a.turn {
						s.releaseInput(pending.batch)
						pending = nil
						continue
					}
					pending.acked = true
				} else if id == await && await <= 3 {
					if fr.Error != nil {
						msg := oneLine(redactSecrets(fr.Error.Message))
						if !a.started {
							if id == 2 && a.resume != "" && (fr.Error.Code != -32601 || memberSessionStateError(fr.Error.Message)) {
								return &codexThreadResumeError{message: msg}
							}
							return fmt.Errorf("%w: %s", errCodexAppProtocol, msg)
						}
						return fmt.Errorf("Codex turn/start: %s", msg)
					}
					await++
					switch id {
					case 1:
						if err := enc.Encode(map[string]any{"method": "initialized"}); err != nil {
							return err
						}
						params := map[string]any{"cwd": dir, "sandbox": "danger-full-access", "approvalPolicy": "never"}
						if model != "" {
							params["model"] = model
						}
						method := "thread/start"
						if a.resume != "" {
							method = "thread/resume"
							params["threadId"] = a.resume
						}
						if err := send(2, method, params); err != nil {
							return err
						}
					case 2:
						a.thread = fr.Result.Thread.ID
						if a.thread == "" {
							return fmt.Errorf("%w: missing thread id", errCodexAppProtocol)
						}
						if a.resume != "" && a.resume != a.thread {
							return &codexThreadResumeError{message: "invalid session file: thread/resume returned a different id"}
						}
						a.started = true
						if err := send(3, "turn/start", map[string]any{"threadId": a.thread, "input": text(input)}); err != nil {
							return err
						}
					case 3:
						a.turn = fr.Result.Turn.ID
						if a.turn == "" {
							return errors.New("Codex turn/start: missing turn id")
						}
						ready = s.inputReady()
					}
				}
			} else {
				p := fr.Params
				if a.turn == "" || p.ThreadID != a.thread {
					continue
				}
				if fr.Method == "turn/completed" && p.Turn.ID == a.turn {
					if p.Turn.Error != nil {
						return fmt.Errorf("Codex turn failed: %s", oneLine(redactSecrets(p.Turn.Error.Message)))
					}
					if p.Turn.Status != "completed" {
						return fmt.Errorf("Codex turn ended: %s", oneLine(redactSecrets(p.Turn.Status)))
					}
					return nil
				}
				if fr.Method != "item/completed" || p.TurnID != a.turn {
					continue
				}
				switch p.Item.Type {
				case "agentMessage":
					if p.Item.Text != "" {
						a.appendText(p.Item.Text)
					}
				case "userMessage":
					if pending != nil && p.Item.ClientID == pending.clientID {
						pending.seen = true
					}
				}
			}
			if pending != nil && pending.acked && pending.seen {
				s.confirmInput(pending.batch)
				pending = nil
				ready = s.inputReady()
			}
		}
	}
}

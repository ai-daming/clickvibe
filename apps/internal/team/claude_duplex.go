package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// Claude Code duplex stream-json (#739): when the real `claude -p` CLI can
// accept `--input-format stream-json`, the session feeds steering batches as
// user events on stdin while the existing one-shot extractor parses stdout.
// The real CLI emits, per user line: a replay echo (isReplay), the assistant
// turn, and a result whose user_message_uuids cover what it saw. A result
// that arrives while later input is already written does not end delivery:
// on closing stdin the CLI drains the written batches and emits their own
// results, so the sender half-closes on the first terminal outcome and the
// parser keeps attributing everything that follows until process exit.

// claudeDuplexArgv reports whether the raw argv can safely carry duplex
// stream-json input: the one-shot stream upgrade applies, no explicit
// format or replay option conflicts, and argv[0] resolves to the official
// Claude Code CLI rather than a stdin-consuming wrapper script.
func claudeDuplexArgv(raw []string) bool {
	if _, ok := claudeStreamArgv(raw); !ok {
		return false
	}
	for _, a := range raw[1:] {
		if a == "--" {
			return false
		}
		switch {
		case a == "--input-format" || strings.HasPrefix(a, "--input-format="):
			return false
		case a == "--output-format" || strings.HasPrefix(a, "--output-format="):
			return false
		case a == "--replay-user-messages":
			return false
		}
	}
	return nativeClaudeBinary(raw[0])
}

// claudeDuplexInputArgv inserts the duplex options into argv already
// upgraded by claudeStreamArgv.
func claudeDuplexInputArgv(args []string) []string {
	out := make([]string, 0, len(args)+3)
	out = append(out, args[0], "--input-format", "stream-json", "--replay-user-messages")
	out = append(out, args[1:]...)
	return out
}

// nativeClaudeBinary verifies the executable is the official Claude Code
// CLI by resolving to one of the two real CLI production layouts: the npm
// package directory or the native install version directory. Any unknown
// wrapper — however it announces itself — stays on the one-shot path.
func nativeClaudeBinary(exe string) bool {
	p, err := exec.LookPath(exe)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	slash := filepath.ToSlash(strings.ToLower(p))
	return strings.Contains(slash, "/@anthropic-ai/claude-code/") ||
		strings.Contains(slash, "/.local/share/claude/versions/")
}

// claudeDuplexEvent is the lightweight per-line shape the duplex parser
// needs. The message content is deliberately not parsed: a replay echo is
// treated as a string fact about transport, not as model output.
type claudeDuplexEvent struct {
	Type             string   `json:"type"`
	UUID             string   `json:"uuid"`
	IsReplay         bool     `json:"isReplay"`
	UserMessageUUID  string   `json:"user_message_uuid"`
	UserMessageUUIDs []string `json:"user_message_uuids"`
}

// claudeDuplex feeds the session's initial input plus mailbox batches to the
// CLI stdin and attributes every stdout event back to the batch it answers.
// Confirmations run through the #735 mailbox so a covered batch is received-
// logged and the round's decision can claim it; an uncovered batch is
// released, never retried inside the same run.
type claudeDuplex struct {
	s            *toolSession
	initial      string
	mu           sync.Mutex
	wake         chan struct{} // cap 1: state changed, the sender re-evaluates
	pendingID    uint64
	pendingUUID  string
	replayed     bool // a replay echo of pendingUUID arrived this round
	confirmed    bool // an assistant turn or result covered the pending batch
	terminal     bool // no further input may be written: the sender exits
	gotResult    bool // a result event arrived after the last assistant turn
	malformed    bool // stdout carried an unparseable or empty-type line
	sawEvent     bool
	resultError  string              // first structured error text, before display truncation
	resultSource claudeFailureSource // event kind for that error text
}

func newClaudeDuplex(s *toolSession, input string, ex *claudeStreamExtractor) *claudeDuplex {
	d := &claudeDuplex{s: s, initial: input, wake: make(chan struct{}, 1)}
	if ex != nil {
		ex.setOnLine(d.onLine)
	}
	return d
}

// send writes the initial input and then streams mailbox batches, one at a
// time, each under a fresh uuid. After the first terminal outcome the sender
// returns nil (half-close): the CLI drains anything already written and
// reports it in later results, which onLine keeps attributing until process
// exit.
func (d *claudeDuplex) send(ctx context.Context, w io.Writer) error {
	enc := json.NewEncoder(w)
	first := map[string]any{"type": "user", "uuid": uuid.NewString(),
		"message": map[string]string{"role": "user", "content": d.initial}}
	if err := enc.Encode(first); err != nil {
		return err
	}
	for {
		d.mu.Lock()
		confirmed, id := d.confirmed, d.pendingID
		if confirmed {
			d.pendingID, d.pendingUUID, d.replayed, d.confirmed = 0, "", false, false
		}
		terminal := d.terminal
		d.mu.Unlock()
		if confirmed {
			d.s.confirmInput(id)
		}
		if terminal {
			return nil
		}
		var ready <-chan struct{}
		if id == 0 || confirmed {
			ready = d.s.inputReady()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.wake:
			continue
		case <-ready:
		}
		next, body := d.s.takeNativeInput()
		if next == 0 {
			continue
		}
		uid := uuid.NewString()
		d.mu.Lock()
		terminal = d.terminal
		if !terminal {
			d.pendingID, d.pendingUUID, d.replayed, d.confirmed = next, uid, false, false
		}
		d.mu.Unlock()
		if terminal {
			d.s.releaseInput(next)
			return nil
		}
		line := map[string]any{"type": "user", "uuid": uid,
			"message": map[string]string{"role": "user", "content": body}}
		if err := enc.Encode(line); err != nil {
			d.mu.Lock()
			d.pendingID, d.pendingUUID, d.replayed, d.confirmed = 0, "", false, false
			d.mu.Unlock()
			d.s.releaseInput(next)
			return err
		}
	}
}

// onLine parses one stdout line: bounded to the struct lock, never blocking
// the stdout reader, never calling confirmInput or releaseInput directly —
// confirmations are handed to the sender via a non-blocking wake.
func (d *claudeDuplex) onLine(line []byte) {
	var ev claudeDuplexEvent
	if err := json.Unmarshal(line, &ev); err != nil || ev.Type == "" {
		d.mu.Lock()
		d.sawEvent = true
		d.malformed = true
		d.terminal = true
		d.mu.Unlock()
		d.wakeLocked()
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sawEvent = true
	switch ev.Type {
	case "assistant":
		d.s.prog.touch()
		d.gotResult = false
		if d.pendingID == 0 || d.confirmed {
			return
		}
		link := ev.UserMessageUUID
		switch {
		case link != "" && link == d.pendingUUID:
			d.confirmed = true
		case slices.Contains(ev.UserMessageUUIDs, d.pendingUUID):
			d.confirmed = true
		case link == "" && len(ev.UserMessageUUIDs) == 0 && d.replayed:
			// Tool rounds may omit the link fields on the assistant turn that
			// follows the matched replay; the attribution still holds.
			d.confirmed = true
		default:
			return
		}
		d.wakeLocked()
	case "user":
		if ev.IsReplay {
			// A replay marks transport progress only, never delivery.
			if ev.UUID != "" && d.pendingID != 0 && !d.confirmed && ev.UUID == d.pendingUUID {
				d.replayed = true
			}
			return
		}
		d.s.prog.touch() // non-replay user lines are tool_result payloads
	case "error":
		// A top-level error event (#695) ends delivery like an error result
		// and its error.message joins the same diagnostic path.
		d.s.prog.touch()
		d.terminal = true
		if e, ok := claudeFailureFromLine(line); ok && d.resultError == "" {
			d.resultError, d.resultSource = e.Text, e.Source
		}
		d.wakeLocked()
	case "result":
		d.s.prog.touch()
		d.gotResult = true
		if e, ok := claudeFailureFromLine(line); ok {
			// An error result never confirms an in-flight batch; the first
			// error text wins over any later one.
			d.terminal = true
			if d.resultError == "" {
				d.resultError, d.resultSource = e.Text, e.Source
			}
			d.wakeLocked()
			return
		}
		if d.pendingID != 0 && !d.confirmed &&
			(ev.UserMessageUUID == d.pendingUUID || slices.Contains(ev.UserMessageUUIDs, d.pendingUUID)) {
			d.confirmed = true
		}
		// An old result that explicitly links other user messages while the
		// pending batch is still unconfirmed does not end delivery: the batch
		// is already written, the CLI must still emit its assistant and
		// result, so keep listening instead of half-closing under it.
		if d.pendingID != 0 && !d.confirmed &&
			(len(ev.UserMessageUUIDs) > 0 || ev.UserMessageUUID != "") {
			d.wakeLocked()
			return
		}
		d.terminal = true
		d.wakeLocked()
	}
}

// finish runs after the CLI exited. An in-flight batch the results never
// covered is handed back — confirmed ones through the mailbox, uncovered
// ones released to the inbox front, never resent into the same run — and
// the round is classified: no stream events, a malformed line, an error
// result, a missing final result, or an old success that never covered the
// batch each fail the run with a short diagnostic.
func (d *claudeDuplex) finish() error {
	d.mu.Lock()
	pending, confirmed := d.pendingID, d.confirmed
	saw, malformed, gotResult, errText := d.sawEvent, d.malformed, d.gotResult, d.resultError
	d.pendingID, d.pendingUUID, d.replayed, d.confirmed = 0, "", false, false
	d.mu.Unlock()
	switch {
	case pending != 0 && confirmed:
		d.s.confirmInput(pending)
	case pending != 0:
		d.s.releaseInput(pending)
	}
	switch {
	case !saw:
		return errors.New("claude duplex: no stream-json events on stdout")
	case malformed:
		return errors.New("claude duplex: malformed stdout line")
	case errText != "":
		return fmt.Errorf("claude duplex: upstream error: %s",
			claudeBoundTail(claudeDisplayText(errText), 400))
	case !gotResult:
		return errors.New("claude duplex: stream ended without a result event")
	case pending != 0 && !confirmed:
		return errors.New("claude duplex: results never covered the pending batch")
	}
	return nil
}

func (d *claudeDuplex) wakeLocked() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// complete runs after the CLI exited and joins the process failure with the
// stream classification: a clean exit keeps only the stream verdict, a
// broken stream without an error result keeps the process cause, and an
// error result after a failed process classifies the joined reason so the
// API cause stays reachable for failover (#739).
func (d *claudeDuplex) complete(argv []string, processErr error) error {
	streamErr := d.finish()
	d.mu.Lock()
	rawErr, source := d.resultError, d.resultSource
	d.mu.Unlock()
	if streamErr == nil {
		return processErr
	}
	ev := claudeFailureEvidence{Source: source, Text: rawErr}
	hasEv := strings.TrimSpace(rawErr) != ""
	if processErr == nil {
		if hasEv {
			return classifyCommandFailureWithEvidence(argv, argv, errors.New("claude duplex: upstream error"), nil, ev, true, "")
		}
		return classifyCommandFailure(argv, argv, streamErr, nil, "")
	}
	if hasEv {
		// Classify the combined cause with the raw evidence, before the
		// display-bounded stream verdict can lose provider facts.
		return classifyCommandFailureWithEvidence(argv, argv, processErr, nil, ev, true, "")
	}
	combined := fmt.Errorf("%w: %v", processErr, streamErr)
	return combined
}

func nonEmptyStrings(list []string) []string {
	var out []string
	for _, v := range list {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

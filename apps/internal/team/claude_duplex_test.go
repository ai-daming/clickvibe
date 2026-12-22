package team

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// claudeLines is a bounded stdin capture; Write never blocks the sender.
type claudeLines chan []byte

func (c claudeLines) Write(p []byte) (int, error) { c <- bytes.Clone(p); return len(p), nil }

// startDuplex builds a real session-backed duplex and runs send on it. Any
// steering bodies are queued for the member before the sender starts.
func startDuplex(t *testing.T, initial string, steers ...string) (*toolSession, *claudeDuplex, *memSink, claudeLines, chan error) {
	t.Helper()
	tm, sink, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	for _, body := range steers {
		tm.queueMessage(t.Context(), "lead", m.id, body)
	}
	d := newClaudeDuplex(s, initial, newClaudeStreamExtractor())
	lines := make(claudeLines, 64)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	errc := make(chan error, 1)
	go func() { defer cancel(); errc <- d.send(ctx, lines) }()
	return s, d, sink, lines, errc
}

func readLine(t *testing.T, lines claudeLines) map[string]any {
	t.Helper()
	select {
	case b := <-lines:
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("stdin line is not JSON: %v\n%s", err, b)
		}
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for a stdin line")
		return nil
	}
}

func waitSend(t *testing.T, errc chan error) {
	t.Helper()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("send returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("send did not finish")
	}
}

func feedEvent(t *testing.T, d *claudeDuplex, v map[string]any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	d.onLine(b)
}

func userLine(uuid, content string) map[string]any {
	return map[string]any{"type": "user", "uuid": uuid, "isReplay": true,
		"message": map[string]any{"role": "user", "content": content}}
}

// The old result must not shadow a later failure, and the initial input is
// delivered exactly once as a stream-json user line.
func TestClaudeDuplexSendInitialAndHalfClose(t *testing.T) {
	_, d, sink, lines, errc := startDuplex(t, "hello world")
	first := readLine(t, lines)
	if first["type"] != "user" {
		t.Fatalf("initial event type = %v, want user", first["type"])
	}
	msg, _ := first["message"].(map[string]any)
	if msg == nil || msg["role"] != "user" || msg["content"] != "hello world" {
		t.Fatalf("initial message = %v, want role/content echo of input", first["message"])
	}
	uid, _ := first["uuid"].(string)
	if uid == "" {
		t.Fatalf("initial event carries no uuid")
	}
	feedEvent(t, d, userLine(uid, "hello world"))
	feedEvent(t, d, map[string]any{"type": "assistant"})
	feedEvent(t, d, map[string]any{"type": "result", "subtype": "success", "is_error": false, "user_message_uuids": []string{uid}})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 0 {
		t.Fatalf("initial input confirmed mailbox receipts %v, want none", got)
	}
	// A later error result after the half-close must not be masked by the
	// earlier success.
	feedEvent(t, d, map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []string{"boom", "limit"}})
	if err := d.finish(); err == nil || !strings.Contains(err.Error(), "boom; limit") {
		t.Fatalf("finish err = %v, want error result with joined errors", err)
	}
}

// An old result that covers only another user message does not half-close:
// the pending batch B stays in flight until its own assistant confirms it.
func TestClaudeDuplexOldResultKeepsBatchInFlight(t *testing.T) {
	s, d, sink, lines, errc := startDuplex(t, "first", "steer: new requirement")
	readLine(t, lines) // consume the initial line
	second := readLine(t, lines)
	if msg, _ := second["message"].(map[string]any); msg == nil || msg["content"] != "lead — steer: new requirement" {
		t.Fatalf("batch message = %v", second["message"])
	}
	b, _ := second["uuid"].(string)
	if b == "" {
		t.Fatalf("batch line carries no uuid")
	}
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuids": []string{"old-a"}})
	select {
	case <-errc:
		t.Fatalf("old result half-closed before batch B was confirmed")
	case <-time.After(50 * time.Millisecond):
	}
	feedEvent(t, d, map[string]any{"type": "assistant", "user_message_uuid": b})
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuids": []string{"old-a", b}})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 1 || got[0].To != "lead" || got[0].Text != "steer: new requirement" {
		t.Fatalf("received receipts %v, want exactly one of lead — steer: new requirement", got)
	}
	if err := d.finish(); err != nil {
		t.Fatalf("finish err = %v, want nil", err)
	}
	if id, _ := s.takeNativeInput(); id != 0 {
		t.Fatalf("mailbox kept residual batch id %d after confirmation", id)
	}
}

// A matched replay plus a tool-round assistant without link fields confirms
// the batch; late and duplicate echoes never re-confirm.
func TestClaudeDuplexBatchConfirmViaReplayAndAssistant(t *testing.T) {
	_, d, sink, lines, errc := startDuplex(t, "first", "steer: new requirement")
	readLine(t, lines) // consume the initial line
	second := readLine(t, lines)
	b, _ := second["uuid"].(string)
	if b == "" {
		t.Fatalf("batch line carries no uuid")
	}
	feedEvent(t, d, userLine(b, "steer: new requirement"))
	feedEvent(t, d, userLine(b, "steer: new requirement"))
	feedEvent(t, d, map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "Read"}}}})
	feedEvent(t, d, userLine(b, "steer: new requirement"))
	feedEvent(t, d, map[string]any{"type": "assistant"})
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuids": []string{"old", b}})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 1 || got[0].To != "lead" || got[0].Text != "steer: new requirement" {
		t.Fatalf("received receipts %v, want exactly one of lead — steer: new requirement despite duplicates", got)
	}
	if err := d.finish(); err != nil {
		t.Fatalf("finish err = %v, want nil on covered success", err)
	}
}

// An explicit assistant link confirms without any replay echo; a following
// batch is confirmed by its own covering success result.
func TestClaudeDuplexConfirmWithoutEcho(t *testing.T) {
	s, d, sink, lines, errc := startDuplex(t, "first", "second batch")
	readLine(t, lines) // consume the initial line
	second := readLine(t, lines)
	b1, _ := second["uuid"].(string)
	if b1 == "" {
		t.Fatalf("first batch line carries no uuid")
	}
	if err := s.team.queueMessage(t.Context(), "lead", s.me.id, "third batch"); err != nil {
		t.Fatal(err)
	}
	feedEvent(t, d, map[string]any{"type": "assistant", "user_message_uuid": b1})
	third := readLine(t, lines)
	if msg, _ := third["message"].(map[string]any); msg == nil || msg["content"] != "lead — third batch" {
		t.Fatalf("second batch message = %v", third["message"])
	}
	b2, _ := third["uuid"].(string)
	if b2 == "" || b2 == b1 {
		t.Fatalf("second batch uuid = %q, want a fresh uuid", b2)
	}
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuids": []string{b2}})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 2 || got[0].Text != "second batch" || got[1].Text != "third batch" {
		t.Fatalf("received receipts %v, want two including lead — third batch", got)
	}
	if err := d.finish(); err != nil {
		t.Fatalf("finish err = %v, want nil", err)
	}
}

// An error result never confirms an in-flight batch: the batch is released
// back without being lost, and the failure keeps a short diagnostic.
func TestClaudeDuplexErrorResultReleasesPending(t *testing.T) {
	s, d, sink, lines, errc := startDuplex(t, "first", "steer: new requirement")
	readLine(t, lines) // consume the initial line
	second := readLine(t, lines)
	if _, ok := second["uuid"].(string); !ok {
		t.Fatalf("batch line carries no uuid")
	}
	feedEvent(t, d, map[string]any{"type": "result", "subtype": "error_max_retries", "is_error": true, "errors": []string{"overloaded"}})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 0 {
		t.Fatalf("error result confirmed %v", got)
	}
	if err := d.finish(); err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("finish err = %v, want diagnostic with structured error text", err)
	}
	// The released batch is not lost: it can be claimed again by the
	// next session after the old one finished its input.
	s.finishInput(true)
	next := newSession(t.Context(), s.team, s.me, false)
	id, body := next.takeNativeInput()
	if id == 0 || !strings.Contains(body, "lead — steer: new requirement") {
		t.Fatalf("takeNativeInput = (%d, %q), want the released batch back", id, body)
	}
}

// Finish classifies a broken stream: no events, a missing result, or an
// unparseable line.
func TestClaudeDuplexFinishBrokenStream(t *testing.T) {
	tm, _, _ := journalTeam(t)
	s := newSession(t.Context(), tm, tm.members["api"], false)
	d := newClaudeDuplex(s, "x", newClaudeStreamExtractor())
	if err := d.finish(); err == nil || !strings.Contains(err.Error(), "no stream-json") {
		t.Fatalf("finish with no events = %v", err)
	}
	d2 := newClaudeDuplex(s, "x", newClaudeStreamExtractor())
	feedEvent(t, d2, map[string]any{"type": "assistant"})
	if err := d2.finish(); err == nil || !strings.Contains(err.Error(), "result") {
		t.Fatalf("finish without result event = %v", err)
	}
	d3 := newClaudeDuplex(s, "x", newClaudeStreamExtractor())
	d3.onLine([]byte("not json"))
	if err := d3.finish(); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("finish after malformed line = %v", err)
	}
}

func TestClaudeDuplexExtractorOnLine(t *testing.T) {
	ex := newClaudeStreamExtractor()
	var got []string
	ex.setOnLine(func(line []byte) { got = append(got, string(line)) })
	ex.Write([]byte(`{"type":"assistant"}` + "\ntrailing"))
	if len(got) != 1 || got[0] != `{"type":"assistant"}` {
		t.Fatalf("onLine saw %v before flush", got)
	}
	_ = ex.Text() // flushes the trailing partial line
	if len(got) != 2 || got[1] != "trailing" {
		t.Fatalf("onLine saw %v after Text()", got)
	}
	if !ex.sawStreamEvent || ex.hasResult {
		t.Fatalf("one-shot event classification lost with onLine set")
	}
}

func TestClaudeDuplexArgvSelection(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-code")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(pkgDir, "cli.js")
	if err := os.WriteFile(target, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	realCLI := filepath.Join(dir, "claude")
	if err := os.Symlink(target, realCLI); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// An unknown wrapper also named claude stays on the one-shot path.
	scriptDir := t.TempDir()
	script := filepath.Join(scriptDir, "claude")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	cases := []struct {
		name string
		argv []string
		want bool
	}{
		{"plain print", []string{"claude", "-p"}, true},
		{"print long form", []string{"claude", "--print", "--model", "x"}, true},
		{"explicit input format", []string{"claude", "-p", "--input-format", "stream-json"}, false},
		{"explicit output format", []string{"claude", "-p", "--output-format", "text"}, false},
		{"replay already present", []string{"claude", "-p", "--replay-user-messages"}, false},
		{"double dash separator", []string{"claude", "-p", "--", "prompt"}, false},
		{"not print mode", []string{"claude", "--resume", "x"}, false},
		{"unknown wrapper script", []string{script, "-p"}, false},
	}
	for _, tc := range cases {
		if got := claudeDuplexArgv(tc.argv); got != tc.want {
			t.Errorf("%s: claudeDuplexArgv = %v, want %v", tc.name, got, tc.want)
		}
	}
	// The one-shot stream decision still covers the unknown wrapper.
	if _, ok := claudeStreamArgv([]string{script, "-p"}); !ok {
		t.Fatalf("claudeStreamArgv stopped enabling the wrapper script")
	}
}

func TestClaudeDuplexInputArgvInsertion(t *testing.T) {
	base, _ := claudeStreamArgv([]string{"claude", "-p", "--model", "m"})
	got := claudeDuplexInputArgv(base)
	want := []string{"claude", "--input-format", "stream-json", "--replay-user-messages", "--output-format", "stream-json", "--verbose", "-p", "--model", "m"}
	if len(got) != len(want) {
		t.Fatalf("inserted argv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("inserted argv = %v, want %v", got, want)
		}
	}
}

// A success result followed by a real API error result must keep the API
// reason: complete joins it with the process exit error and the classifier
// keys the failover on the typed cause text.
func TestClaudeDuplexFailureAfterSuccess(t *testing.T) {
	_, d, _, lines, errc := startDuplex(t, "hello")
	first := readLine(t, lines)
	uid, _ := first["uuid"].(string)
	if uid == "" {
		t.Fatalf("initial event carries no uuid")
	}
	feedEvent(t, d, userLine(uid, "hello"))
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuids": []string{uid}})
	waitSend(t, errc)
	// A later error result after the half-close must not be masked.
	feedEvent(t, d, map[string]any{"type": "result", "is_error": true, "result": "API Error: 429 rate limit"})
	err := d.complete([]string{"claude", "-p"}, errors.New("exit status 1"))
	if err == nil || !strings.Contains(err.Error(), "429 rate limit") || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("complete err = %v, want joined API reason and exit status", err)
	}
	mf, ok := modelFailureOf(err)
	if !ok || !mf.ShouldFailover() {
		t.Fatalf("modelFailureOf(%v) = (%v, %v), want a failover model failure", err, mf, ok)
	}
}

// Claude 2.1.222 emits singular user_message_uuid fields: an old success
// result naming only the initial message does not half-close the pending
// batch, the matched replay lets a bare assistant turn confirm it, and the
// final success still names only the initial uuid.
func TestClaudeDuplexSingularUUIDFields222(t *testing.T) {
	s, d, sink, lines, errc := startDuplex(t, "first", "steer: new requirement")
	readLine(t, lines) // consume the initial line
	second := readLine(t, lines)
	b, _ := second["uuid"].(string)
	if b == "" {
		t.Fatalf("batch line carries no uuid")
	}
	// An old result linking only the initial uuid via the singular field.
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuid": "initial-uuid"})
	select {
	case <-errc:
		t.Fatalf("singular old result half-closed before batch B was confirmed")
	case <-time.After(50 * time.Millisecond):
	}
	feedEvent(t, d, userLine(b, "steer: new requirement"))
	feedEvent(t, d, map[string]any{"type": "assistant"})
	feedEvent(t, d, map[string]any{"type": "result", "is_error": false, "user_message_uuid": "initial-uuid"})
	waitSend(t, errc)
	if got := eventsOfKind(t, sink, "received"); len(got) != 1 || got[0].To != "lead" || got[0].Text != "steer: new requirement" {
		t.Fatalf("received receipts %v, want exactly one of lead — steer: new requirement", got)
	}
	if err := d.finish(); err != nil {
		t.Fatalf("finish err = %v, want nil", err)
	}
	if id, _ := s.takeNativeInput(); id != 0 {
		t.Fatalf("mailbox kept residual batch id %d after confirmation", id)
	}
}

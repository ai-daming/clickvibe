package team

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type steerJournal struct {
	fragments map[string][]byte
	idents    map[string]LaunchIdent
}

func (j *steerJournal) SpoolBegin(LaunchIdent) error                            { return nil }
func (j *steerJournal) SpoolNative(LaunchIdent, []string, string, []byte, ...launchSwitch) error { return nil }
func (j *steerJournal) Record(LaunchRecord)                                     {}
func (j *steerJournal) SpoolDir(LaunchIdent) string                             { return "" }
func (j *steerJournal) SpoolFragment(ident LaunchIdent, path string, p []byte) error {
	if j.fragments == nil {
		j.fragments = map[string][]byte{}
	}
	if j.idents == nil {
		j.idents = map[string]LaunchIdent{}
	}
	j.fragments[path] = append(j.fragments[path], p...)
	j.idents[path] = ident
	return nil
}

func steerRPC(t *testing.T, sess *toolSession, body string) string {
	t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
	w := httptest.NewRecorder()
	sess.handler().ServeHTTP(w, r)
	return w.Body.String()
}

func TestPiSteeringClaimAndConfirm(t *testing.T) {
	sink := &memSink{}
	me := &member{id: "dev", role: "worker", argv: []string{"pi", "-p", "run"}}
	tm := &team{sink: sink, members: map[string]*member{"dev": me}, inbox: map[string][]msg{}, wake: make(chan struct{}, 1)}
	sess := newSession(context.Background(), tm, me, false)
	j := &steerJournal{}
	ident := LaunchIdent{Session: "s", Member: "dev", Launch: 1}
	sess.launch = &launchSpan{ident: ident, input: "original prompt", capture: newLaunchCapture(j, ident)}
	rpc := func(body string) string { return steerRPC(t, sess, body) }
	// Steering is never a listed model tool.
	if out := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); strings.Contains(out, "steer") {
		t.Fatal(out)
	}
	tm.inbox[me.id] = []msg{{From: "user", Text: "also fix the typo"}}
	if out := rpc(`{"jsonrpc":"2.0","id":2,"method":"clickvibe/steer/take"}`); !strings.Contains(out, `"id":"1"`) || !strings.Contains(out, "also fix the typo") {
		t.Fatal(out)
	}
	// One outstanding batch: a second claim yields nothing.
	if out := rpc(`{"jsonrpc":"2.0","id":3,"method":"clickvibe/steer/take"}`); !strings.Contains(out, `"id":""`) {
		t.Fatal(out)
	}
	// A foreign id confirms nothing.
	rpc(`{"jsonrpc":"2.0","id":4,"method":"clickvibe/steer/confirm","params":{"id":"9"}}`)
	if len(j.fragments) != 0 || sess.launch.input != "original prompt" {
		t.Fatal("foreign confirm recorded input")
	}
	if out := rpc(`{"jsonrpc":"2.0","id":5,"method":"clickvibe/steer/confirm","params":{"id":"1"}}`); strings.Contains(out, "error") {
		t.Fatal(out)
	}
	// The launch's own input stays exactly as it was; steering evidence is
	// an independent spool fragment only.
	if got := sess.launch.input; got != "original prompt" {
		t.Fatalf("launch input %q", got)
	}
	frag := string(j.fragments["bodies/pi-input-1.txt"])
	if frag != "user — also fix the typo" {
		t.Fatalf("fragment body %q", frag)
	}
	if got := j.idents["bodies/pi-input-1.txt"]; got != (LaunchIdent{Session: "s", Member: "dev", Launch: 1}) {
		t.Fatal("fragment spooled under a foreign ident", got)
	}
	for path := range j.fragments {
		if path != "bodies/pi-input-1.txt" {
			t.Fatal("unexpected spool path", path)
		}
	}
	// A replayed confirmation is a no-op: no duplicate evidence.
	rpc(`{"jsonrpc":"2.0","id":7,"method":"clickvibe/steer/confirm","params":{"id":"1"}}`)
	if got := string(j.fragments["bodies/pi-input-1.txt"]); got != frag {
		t.Fatal("replayed confirm left duplicate evidence", got)
	}
	tm.mu.Lock()
	pending := len(me.mbActive.pending)
	tm.mu.Unlock()
	if pending != 0 {
		t.Fatal("confirmed batch stayed pending")
	}
	// After the run closes, steering is inert and a claim is never taken.
	sess.mu.Lock()
	sess.closed = true
	sess.mu.Unlock()
	tm.inbox[me.id] = []msg{{From: "user", Text: "late direction"}}
	if out := rpc(`{"jsonrpc":"2.0","id":6,"method":"clickvibe/steer/take"}`); !strings.Contains(out, `"id":""`) {
		t.Fatal(out)
	}
	tm.mu.Lock()
	kept := len(tm.inbox[me.id])
	tm.mu.Unlock()
	if kept != 1 {
		t.Fatal("closed session consumed input", kept)
	}
}

// TestPiSteeringIgnoresStaleWake covers the self-wake path: a pure system
// notification is never claimed by a native steering take, but once a new
// direct message arrives the stale note rides along in delivery order.
func TestPiSteeringIgnoresStaleWake(t *testing.T) {
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	// Actively drain the inbox so an old claim signal remains outstanding.
	if err := tm.queueMessage(t.Context(), "lead", m.id, "first"); err != nil {
		t.Fatal(err)
	}
	if body := s.claimNow(); body != "lead — first" {
		t.Fatalf("claimNow %q", body)
	}
	// A system-only notification must not be claimed, and must stay pending.
	tm.note(m.id, "fyi")
	if id, body := s.steerTake(); id != "" || body != "" {
		t.Fatalf("steerTake consumed system note: %q %q", id, body)
	}
	tm.mu.Lock()
	kept := len(tm.inbox[m.id])
	tm.mu.Unlock()
	if kept != 1 {
		t.Fatalf("system note not kept in inbox: %d", kept)
	}
	// A new direct message delivers both, in arrival order, in one batch.
	if err := tm.queueMessage(t.Context(), "user", m.id, "next"); err != nil {
		t.Fatal(err)
	}
	id, body := s.steerTake()
	if id == "" {
		t.Fatal("direct message not claimed")
	}
	if body != "system — fyi\nuser — next" {
		t.Fatalf("delivery order broken: %q", body)
	}
	s.steerConfirm(id)
}

func TestNonPiHasNoSteeringEntry(t *testing.T) {
	sink := &memSink{}
	// The main model identity is pi, but the actual launch argv decides:
	// only the real Pi process gets the steering entry.
	me := &member{id: "dev", role: "worker", argv: []string{"pi", "-p", "run"}}
	tm := &team{sink: sink, members: map[string]*member{"dev": me}, inbox: map[string][]msg{}, wake: make(chan struct{}, 1)}
	sess := newSession(context.Background(), tm, me, false)
	ep, err := sess.handler().Start(t.TempDir(), []string{"codex", "exec", "-"})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	tm.inbox[me.id] = []msg{{From: "user", Text: "hi"}}
	res, err := http.Post(ep.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"clickvibe/steer/take"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(res.Body); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if res.StatusCode != 200 || !strings.Contains(out, "-32601") || strings.Contains(out, "hi") {
		t.Fatal(res.StatusCode, out)
	}
	tm.mu.Lock()
	kept := len(tm.inbox[me.id])
	tm.mu.Unlock()
	if kept != 1 {
		t.Fatal("non-pi steering touched the inbox", kept)
	}
}

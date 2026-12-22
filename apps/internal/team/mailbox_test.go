package team

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func TestMailboxHandoffRacingClaim(t *testing.T) {
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	if err := tm.queueMessage(t.Context(), "lead", "api", "patch-new"); err != nil {
		t.Fatal(err)
	}
	var id uint64
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(2)
	go func() { defer wg.Done(); <-start; id, _ = s.takeInput() }()
	go func() {
		defer wg.Done()
		<-start
		s.call("done", "cv_done", json.RawMessage(`{"summary":"checked before patch"}`))
	}()
	close(start)
	wg.Wait()
	if id != 0 {
		s.releaseInput(id)
	}
	if in := tm.drain(m.id); len(in) != 1 || in[0].Text != "patch-new" {
		t.Fatalf("lost or duplicated update when prior done raced unconfirmed native claim %d: %+v", id, in)
	}
}

func TestMailboxReadRacingClaim(t *testing.T) {
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	for _, v := range []string{"first-update", "second-update", "second-update"} {
		if err := tm.queueMessage(t.Context(), "lead", m.id, v); err != nil {
			t.Fatal(err)
		}
	}
	var native, tool string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, native = s.takeInput() }()
	go func() { defer wg.Done(); tool = s.call("in", "cv_inbox", nil).Content[0]["text"] }()
	wg.Wait()
	all := native + tool
	if strings.Count(all, "first-update") != 1 || strings.Count(all, "second-update") != 2 || strings.Index(all, "first-update") > strings.Index(all, "second-update") || len(tm.drain(m.id)) != 0 {
		t.Fatalf("unordered or duplicated %q, %q", native, tool)
	}
}

// A confirmed batch stays confirmed while a later batch waits, and a new
// message that lands mid-round goes back behind it in order instead of
// jumping ahead or being dropped.
func TestMailboxPendingBehindConfirmedOrder(t *testing.T) {
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	for _, v := range []string{"a-first", "b-second"} {
		if err := tm.queueMessage(t.Context(), "lead", m.id, v); err != nil {
			t.Fatal(err)
		}
	}
	id, body := s.takeInput()
	if id == 0 || !strings.Contains(body, "a-first") || !strings.Contains(body, "b-second") {
		t.Fatalf("claim lost order: id=%d %q", id, body)
	}
	// New message arrives after the claim; the unconfirmed batch must keep
	// the front of the queue on release, with the newcomer behind it.
	if err := tm.queueMessage(t.Context(), "lead", m.id, "c-late"); err != nil {
		t.Fatal(err)
	}
	s.confirmInput(id)
	s.sealInput()
	s.finishInput(false)
	// A sealed round takes no more batches.
	if nid, nbody := s.takeInput(); nid != 0 || nbody != "" {
		t.Fatalf("sealed round took again: id=%d %q", nid, nbody)
	}
	// A new session delivers the late message next, after the confirmed batch.
	s2 := newSession(t.Context(), tm, m, false)
	id2, body2 := s2.takeInput()
	if id2 == 0 || body2 != "lead — c-late" {
		t.Fatalf("late message not delivered next round: id=%d %q", id2, body2)
	}
	s2.confirmInput(id2)
	// A failed round returns confirmed-but-uncovered reads in order.
	s2.finishInput(true)
	in := tm.drain(m.id)
	if len(in) != 1 || in[0].Text != "c-late" {
		t.Fatalf("failed round must return confirmed reads in order: %+v", in)
	}
}

// System-only arrivals do not force a wake ping; a receipt from a stale
// batch id (already released) cannot swallow a newer message.
func TestMailboxStaleReceiptKeepsNewMail(t *testing.T) {
	tm, _, _ := journalTeam(t)
	m := tm.members["api"]
	s := newSession(t.Context(), tm, m, false)
	tm.note(m.id, "status")
	select {
	case <-s.inputReady():
		t.Fatal("ordinary system note woke native input")
	default:
	}
	tm.drain(m.id)
	if err := tm.queueMessage(t.Context(), "lead", m.id, "stale-batch"); err != nil {
		t.Fatal(err)
	}
	id, _ := s.takeInput()
	if id == 0 {
		t.Fatal("expected a claim")
	}
	s.releaseInput(id) // batch goes back, sealed for this session
	// New mail lands after release; a stale confirm with the old id must be a no-op.
	if err := tm.queueMessage(t.Context(), "lead", m.id, "new-mail"); err != nil {
		t.Fatal(err)
	}
	s.confirmInput(id)
	in := tm.drain(m.id)
	if len(in) != 2 || in[0].Text != "stale-batch" || in[1].Text != "new-mail" {
		t.Fatalf("stale receipt disturbed queue: %+v", in)
	}
	if nid, nbody := s.takeInput(); nid != 0 {
		t.Fatalf("sealed session accepted batch %d", nid)
	} else if nbody != "" {
		t.Fatalf("sealed session took again: %q", nbody)
	}
}

package connector

// Deterministic concurrency regression for the attention snapshot/rollback
// round identity (issue #647 F1): every attention window that holds a
// rollback snapshot across a provider request — the Lead-ask round and the
// server action card — must hold the delivery lock for the whole span, so a
// second window on the same topic can never commit or roll back a round in
// between. An unconditional snapshot restore that runs over an interleaved
// window otherwise resurrects a round the other path already rolled back,
// and the next genuinely fresh stall then stays silent instead of mentioning.

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func attnGate(t *testing.T, f *attnFake, key string) chan struct{} {
	t.Helper()
	gate := make(chan struct{})
	f.mu.Lock()
	f.gateUUID = replyUUID(key)
	f.gate = gate
	f.mu.Unlock()
	return gate
}

func attnSetFail(t *testing.T, f *attnFake, fail bool) {
	t.Helper()
	f.mu.Lock()
	f.postFail = fail
	f.mu.Unlock()
}

func attnGateToken(t *testing.T, f *attnFake) chan struct{} {
	t.Helper()
	gate := make(chan struct{})
	f.mu.Lock()
	f.gateToken = true
	f.gate = gate
	f.mu.Unlock()
	return gate
}

// While the mention-bearing ask chunk sits inside its send window, the
// committed question round's rollback snapshot spans the request: the
// delivery lock must be held so no card window can interleave. A total
// definite failure still rolls the round back, a redelivery of the same
// question may then remind exactly once, and its replay stays silent.
func TestAskSnapshotWindowHoldsDeliveryLock(t *testing.T) {
	f := newAttnFake(t)
	gate := attnGateToken(t, f)
	h, desk := newAttnHub(t, f, t.TempDir(), nil)
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)

	q := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q1"}
	desk.addItem("demo", q)
	comment := protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.notifyIssue(q, comment)
	}()
	if e := <-f.entered; e != "token" {
		t.Fatalf("the mention send must be held at its provider call, got %q", e)
	}
	if h.delivery.TryLock() {
		h.delivery.Unlock()
		// Release the held request and let the notification finish before
		// failing, so the fake server's cleanup never waits on a live gate.
		f.mu.Lock()
		f.tokenFails = 2
		close(gate)
		f.mu.Unlock()
		<-done
		t.Fatal("the delivery lock must stay held while the ask round's snapshot spans its send")
	}
	// Total definite failure: both token fetches rejected at the endpoint, so
	// neither the mention chunk nor its plain fallback left the process.
	f.mu.Lock()
	f.tokenFails = 2
	close(gate)
	f.mu.Unlock()
	<-done
	if s := attnState(t, h, "om_root", "d1"); s != "" {
		t.Fatalf("a total definite failure must roll the question round back, got %q", s)
	}

	// The rolled-back round may still remind once — a redelivery mentions
	// exactly once and is then consumed.
	h.notifyIssue(q, comment)
	if rep := attnWaitReply(t, f); strings.Count(rep, `<at user_id="`+attnTestProp+`"></at>`) != 1 {
		t.Fatalf("the redelivered question must remind exactly once: %s", rep)
	}
	h.notifyIssue(q, comment)
	if rep := attnWaitReply(t, f); strings.Contains(rep, "<at") {
		t.Fatalf("the replay of a consumed question must never re-mention: %s", rep)
	}
}

// The server action card commits a round and holds its rollback snapshot
// across sendCard; that window holds the delivery lock, so the process
// path's own card window can never commit or roll back a round on the same
// topic in between. A definite non-send rolls the round back, a fresh later
// stall reminds again, and a replay never re-mentions.
func TestActionCardWindowHoldsDeliveryLock(t *testing.T) {
	f := newAttnFake(t)
	gate := attnGate(t, f, "evtA/actions")
	h, desk := newAttnHub(t, f, t.TempDir(), nil)
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)

	base := time.Now()
	hold := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"}
	desk.addItem("demo", hold)
	announce := func(key string) {
		it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"}
		attnSetDeskItem(t, desk, it)
		h.notifyIssue(it, protocol.Comment{Role: "server", Text: "状态：needs_input", RequestID: key, At: base})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		announce("evtA")
	}()
	if rep := attnWaitReply(t, f); strings.Contains(rep, "<at") {
		t.Fatalf("the status text reply stays plain: %s", rep)
	}
	<-f.entered // the action card is held inside its snapshot window
	if h.delivery.TryLock() {
		h.delivery.Unlock()
		attnSetFail(t, f, true)
		close(gate)
		<-done
		t.Fatal("the delivery lock must stay held while the card round's snapshot spans its send")
	}
	// An HTTP-level rejection is outcome-unknown by contract: the provider
	// may have delivered the mention-bearing card, so the round stays
	// consumed and the replay must never re-mention.
	attnSetFail(t, f, true)
	close(gate)
	<-done
	if s := attnState(t, h, "om_root", "d1"); s != "needs_input:evtA" {
		t.Fatalf("an unknown card outcome must keep the round, got %q", s)
	}

	// A genuinely fresh later stall of the same kind stays within the open
	// continuous round and never re-mentions.
	attnSetFail(t, f, false)
	announce("evtB")
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); strings.Contains(raw, "<at") {
		t.Fatalf("the continuous round must never re-mention: %s", raw)
	}
	announce("evtB")
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); strings.Contains(raw, "<at") {
		t.Fatalf("the replay of a delivered round must never re-mention: %s", raw)
	}
}

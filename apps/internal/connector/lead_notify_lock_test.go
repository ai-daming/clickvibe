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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func attnGate(t *testing.T, f *attnFake, key string) chan struct{} {
	t.Helper()
	gate := make(chan struct{})
	f.mu.Lock()
	f.gates[replyUUID(key)] = gate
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
	f.gates["token"] = gate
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
	h, desk := newAttnHub(t, f, t.TempDir(), []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h, "om_root")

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
	if rep := attnWaitReply(t, f); strings.Count(rep, `<at user_id="`+attnTestApp+`"></at>`) != 1 {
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
	h, desk := newAttnHub(t, f, t.TempDir(), []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h, "om_root")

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

func attnGateDesk(t *testing.T, desk *mockDesk) chan struct{} {
	t.Helper()
	gate := make(chan struct{})
	desk.mu.Lock()
	desk.itemGate = gate
	desk.mu.Unlock()
	return gate
}

func attnOpenDeskGate(t *testing.T, desk *mockDesk) {
	t.Helper()
	desk.mu.Lock()
	if desk.itemGate != nil {
		close(desk.itemGate)
		desk.itemGate = nil
	}
	desk.mu.Unlock()
}

// attnWaitClaim waits until the durable outbound claim for key exists: the
// announcing goroutine has committed its intent and is inside or just past
// its provider send, before its post-send attention observation.
func attnWaitClaim(t *testing.T, h *feishuHub, key string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		h.eng.mu.Lock()
		_, ok := h.eng.st.st.Events[fsDedupOut+key]
		h.eng.mu.Unlock()
		if ok {
			return
		}
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the outbound claim")
}

// attnPollStableMarker asserts the topic's attention marker never becomes
// want while the caller waits: a concurrent writer holding the delivery
// lock with an in-flight snapshot must be protected, so the marker can only
// change once that window closed. cleanup releases the test's provider
// gates so the background goroutines can finish before the failure exits.
func attnPollStableMarker(t *testing.T, h *feishuHub, root, issue, forbidden string, cleanup func()) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if s := attnState(t, h, root, issue); s == forbidden {
			if cleanup != nil {
				cleanup()
			}
			t.Fatalf("attention state mutated to %q while another window holds the delivery lock with an in-flight snapshot", s)
		}
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
}

// While a server action card sits inside its snapshot window holding the
// delivery lock, a Lead ask must not commit its round — not even across its
// live-question desk read. The ask is parked exactly between notifyIssue's
// initial section and its commit; the commit may only happen after it takes
// the delivery lock, i.e. after the card window closed. An earlier revision
// acquired the delivery lock only after the commit, letting the ask mutate
// under the open window and corrupting the round identity.
func TestAskCannotCommitWhileSnapshotWindowHoldsDelivery(t *testing.T) {
	f := newAttnFake(t)
	gate := attnGate(t, f, "evtA/actions")
	h, desk := newAttnHub(t, f, t.TempDir(), []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h, "om_root")

	hold := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"}
	desk.addItem("demo", hold)
	// Park the ask inside its desk read: notifyIssue's initial section
	// already ran, so only the delivery lock can still be ahead of the
	// ask's commit.
	attnGateDesk(t, desk)
	q := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q1"}
	attnSetDeskItem(t, desk, q)
	askDone := make(chan struct{})
	go func() {
		defer close(askDone)
		h.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	}()

	cardDone := make(chan struct{})
	go func() {
		defer close(cardDone)
		h.notifyIssue(hold, protocol.Comment{Role: "server", Text: "状态：needs_input", RequestID: "evtA", At: time.Now()})
	}()
	if rep := attnWaitReply(t, f); strings.Contains(rep, "<at") {
		t.Fatalf("the status text stays plain: %s", rep)
	}
	<-f.entered // the action card sits inside its snapshot window
	if h.delivery.TryLock() {
		h.delivery.Unlock()
		close(gate)
		attnOpenDeskGate(t, desk)
		<-cardDone
		<-askDone
		t.Fatal("the card window must hold the delivery lock across its snapshot")
	}

	// The card window holds delivery; release the parked desk read. The ask
	// must stay blocked ahead of its commit: its marker may not appear.
	attnOpenDeskGate(t, desk)
	attnPollStableMarker(t, h, "om_root", "d1", "question:q1", func() {
		attnOpenDeskGate(t, desk)
		close(gate)
	})

	// Release the window; the ask then proceeds and mentions exactly once —
	// the ask was ordered after the window, not consumed by it.
	close(gate)
	<-cardDone
	<-askDone
	if rep := attnWaitReply(t, f); strings.Count(rep, `<at user_id="`+attnTestApp+`"></at>`) != 1 {
		t.Fatalf("the ask must remind exactly once after the window closes: %s", rep)
	}
	if s := attnState(t, h, "om_root", "d1"); s != "question:q1" {
		t.Fatalf("the ask round must be committed: %q", s)
	}
	// The replay of the same ask stays silent.
	h.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	if rep := attnWaitReply(t, f); strings.Contains(rep, "<at") {
		t.Fatalf("the replay of a consumed ask must never re-mention: %s", rep)
	}
}

// The terminal done announcement keeps its provider I/O outside the delivery
// lock (#624), but its attention observation is a writer: while a card
// window holds the delivery lock with an in-flight snapshot, the done
// observation must wait instead of retiring the round underneath the open
// window — a later snapshot restore would otherwise resurrect a round the
// observation already retired.
func TestDoneObservationWaitsForSnapshotWindow(t *testing.T) {
	f := newAttnFake(t)
	gate := attnGate(t, f, "evtA/actions")
	h, desk := newAttnHub(t, f, t.TempDir(), []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h, "om_root")

	hold := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"}
	desk.addItem("demo", hold)
	// The done announcement first passes notifyIssue's initial section while
	// the delivery lock is free, then parks inside its completion send: its
	// post-send observation is the writer under test.
	replyGate := attnGate(t, f, "server/om_root/evtDone/0")
	doneItem := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "closed", PR: protocol.PR{Merged: true}}
	attnSetDeskItem(t, desk, doneItem)
	doneDone := make(chan struct{})
	go func() {
		defer close(doneDone)
		h.notifyIssue(doneItem, protocol.Comment{Role: "server", Text: "已完成", RequestID: "evtDone", At: time.Now().Add(time.Second)})
	}()
	attnWaitClaim(t, h, "server/om_root/evtDone/0")

	cardDone := make(chan struct{})
	go func() {
		defer close(cardDone)
		h.notifyIssue(hold, protocol.Comment{Role: "server", Text: "状态：needs_input", RequestID: "evtA", At: time.Now()})
	}()
	// Wait for the action card (not any other gated request) to sit inside
	// its snapshot window.
	cardUUID := replyUUID("evtA/actions")
	for e := range f.entered {
		if e == "post:"+cardUUID {
			break
		}
	}
	if h.delivery.TryLock() {
		h.delivery.Unlock()
		close(replyGate)
		close(gate)
		<-cardDone
		<-doneDone
		t.Fatal("the card window must hold the delivery lock across its snapshot")
	}

	// Let the completion reply through while the card window is still open:
	// the observation that follows it must wait for the delivery lock, not
	// retire the round underneath the open snapshot window.
	close(replyGate)
	attnPollStableMarker(t, h, "om_root", "d1", "", func() {
		attnSetFail(t, f, true)
		close(gate)
	})
	// Release the window; the serialized observation then retires the round.
	attnSetFail(t, f, true)
	close(gate)
	<-cardDone
	<-doneDone
	if s := attnState(t, h, "om_root", "d1"); s != "" {
		t.Fatalf("the fresh done observation must retire the round after the window: %q", s)
	}
}
